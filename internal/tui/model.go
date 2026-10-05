package tui

import (
	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Model is the whole TUI. It is used through a pointer: Update changes it
// in place and returns it.
type Model struct {
	client *client
	tabs   []*tabState
	active int

	width, height int
	bodyHeight    int

	status        *serverStatus
	statusErr     error
	statusGen     int
	statusLoading bool

	detail    *detail
	detailSeq int
	modal     modal

	filtering   bool
	filterInput textinput.Model

	showHelp bool
	help     help.Model

	flash    string
	flashErr bool
	flashSeq int
}

func newModel(c *client) *Model {
	filter := textinput.New()
	filter.Prompt = "/"
	filter.PromptStyle = styleAccent
	filter.Cursor.SetMode(cursor.CursorStatic)
	m := &Model{
		client:      c,
		tabs:        tabs(),
		width:       100,
		height:      30,
		filterInput: filter,
		help:        helpModel(),
	}
	m.layout()
	return m
}

func (m *Model) current() *tabState { return m.tabs[m.active] }

// Init starts polling.
func (m *Model) Init() tea.Cmd { return tea.Batch(m.poll(), tick()) }

// Update handles one message.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()

	case tickMsg:
		return m, tea.Batch(m.poll(), tick())

	case statusMsg:
		if msg.gen != m.statusGen {
			return m, nil
		}
		m.statusLoading = false
		m.statusErr = msg.err
		if msg.err == nil {
			m.status = msg.status
			for _, t := range m.tabs {
				if s, ok := t.view.(statusTab); ok {
					t.grid.setRows(s.fromStatus(m.status))
				}
			}
		}

	case rowsMsg:
		t := msg.tab
		if msg.gen != t.gen {
			return m, nil
		}
		t.loading = false
		t.err = msg.err
		if msg.err == nil {
			t.grid.setRows(msg.rows)
		}

	case detailMsg:
		d := m.detail
		if d == nil || msg.seq != d.seq {
			return m, nil
		}
		d.loading = false
		d.err = msg.err
		if msg.err == nil {
			d.setBody(msg.body)
		}

	case resultMsg:
		return m, m.finish(msg)

	case applyMsg:
		return m, msg(m)

	case flashExpiredMsg:
		if int(msg) == m.flashSeq {
			m.flash = ""
		}

	case tea.KeyMsg:
		return m, m.handleKey(msg)
	}
	return m, nil
}

// finish reports an action's result and shows what it produced.
func (m *Model) finish(msg resultMsg) tea.Cmd {
	var cmds []tea.Cmd
	switch {
	case msg.err != nil:
		cmds = append(cmds, m.say(msg.err.Error(), true))
	default:
		cmds = append(cmds, m.say(msg.text, msg.failed))
	}
	cmds = append(cmds, m.refresh())
	if msg.jump != "" {
		cmds = append(cmds, m.jumpToInvocation(msg.jump, msg.jumpFunction))
	}
	if msg.showTitle != "" {
		cmds = append(cmds, m.openDetail(&detail{title: msg.showTitle, body: msg.showBody}))
	}
	if msg.then != nil && msg.err == nil {
		cmds = append(cmds, msg.then(m))
	}
	return tea.Batch(cmds...)
}

// layout sizes the table, detail view and dialog to the terminal.
func (m *Model) layout() {
	m.help.Width = m.width
	// Header, tab bar, rule, caption and status line around the body.
	const chrome = 5
	m.bodyHeight = max(m.height-chrome-lipgloss.Height(m.helpView()), 2)
	for _, t := range m.tabs {
		t.grid.setHeight(m.bodyHeight - 1)
	}
	if m.detail != nil {
		m.detail.resize(m.width, m.bodyHeight)
	}
	if m.modal != nil {
		m.modal.resize(m.width, m.bodyHeight)
	}
}

func (m *Model) switchTab(i int) tea.Cmd {
	m.active = (i + len(m.tabs)) % len(m.tabs)
	m.detail = nil
	m.layout()
	return m.loadTab(m.current())
}

func (m *Model) handleKey(k tea.KeyMsg) tea.Cmd {
	if k.Type == tea.KeyCtrlC {
		return tea.Quit
	}
	if d := m.modal; d != nil {
		done, cmd := d.update(m, k)
		if done && m.modal == d {
			m.modal = nil
		}
		return cmd
	}
	if m.filtering {
		return m.filterKey(k)
	}
	if m.detail != nil {
		return m.detailKey(k)
	}
	return m.listKey(k)
}

func (m *Model) listKey(k tea.KeyMsg) tea.Cmd {
	t := m.current()
	for _, a := range t.view.keys() {
		if key.Matches(k, a.key) {
			r, ok := t.grid.selected()
			if a.onItem && !ok {
				return m.say("nothing selected", true)
			}
			return a.run(m, r)
		}
	}
	if cmd, ok := m.globalKey(k); ok {
		return cmd
	}
	g := &t.grid
	switch {
	case key.Matches(k, keys.open):
		r, ok := g.selected()
		o, opens := t.view.(openTab)
		if ok && opens {
			if d := o.open(r); d != nil {
				return m.openDetail(d)
			}
		}
	case key.Matches(k, keys.filter):
		m.filtering = true
		m.filterInput.SetValue(g.filter)
		m.filterInput.CursorEnd()
		m.filterInput.Focus()
	case key.Matches(k, keys.back):
		g.setFilter("")
	case key.Matches(k, keys.up):
		g.move(-1)
	case key.Matches(k, keys.down):
		g.move(1)
	case key.Matches(k, keys.top):
		g.top()
	case key.Matches(k, keys.bottom):
		g.bottom()
	case key.Matches(k, keys.pageUp):
		g.move(-g.height)
	case key.Matches(k, keys.pageDown):
		g.move(g.height)
	case key.Matches(k, keys.halfUp):
		g.move(-g.height / 2)
	case key.Matches(k, keys.halfDown):
		g.move(g.height / 2)
	}
	return nil
}

func (m *Model) detailKey(k tea.KeyMsg) tea.Cmd {
	d := m.detail
	if key.Matches(k, keys.back) {
		m.detail = nil
		m.layout()
		return nil
	}
	for _, a := range d.keys {
		if key.Matches(k, a.key) {
			return a.run(m, d.row)
		}
	}
	if d.row.item != nil && !key.Matches(k, keys.open) {
		for _, a := range m.current().view.keys() {
			if a.onItem && key.Matches(k, a.key) {
				return a.run(m, d.row)
			}
		}
	}
	if cmd, ok := m.globalKey(k); ok {
		return cmd
	}
	vp := &d.vp
	switch {
	case key.Matches(k, keys.up):
		vp.LineUp(1)
	case key.Matches(k, keys.down):
		vp.LineDown(1)
	case key.Matches(k, keys.top):
		vp.GotoTop()
	case key.Matches(k, keys.bottom):
		vp.GotoBottom()
	case key.Matches(k, keys.pageUp):
		vp.ViewUp()
	case key.Matches(k, keys.pageDown):
		vp.ViewDown()
	case key.Matches(k, keys.halfUp):
		vp.HalfViewUp()
	case key.Matches(k, keys.halfDown):
		vp.HalfViewDown()
	}
	return nil
}

// globalKey handles the keys that work in the list and the detail view.
func (m *Model) globalKey(k tea.KeyMsg) (tea.Cmd, bool) {
	if i, ok := digit(k); ok {
		if i < len(m.tabs) {
			return m.switchTab(i), true
		}
		return nil, true
	}
	switch {
	case key.Matches(k, keys.quit):
		return tea.Quit, true
	case key.Matches(k, keys.help):
		m.showHelp = !m.showHelp
		m.layout()
		return nil, true
	case key.Matches(k, keys.refresh):
		return m.refresh(), true
	case key.Matches(k, keys.reset):
		return m.chooseReset(), true
	case key.Matches(k, keys.nextTab):
		return m.switchTab(m.active + 1), true
	case key.Matches(k, keys.prevTab):
		return m.switchTab(m.active - 1), true
	}
	return nil, false
}

func (m *Model) filterKey(k tea.KeyMsg) tea.Cmd {
	g := &m.current().grid
	switch k.Type {
	case tea.KeyEnter:
		m.filtering = false
		m.filterInput.Blur()
		return nil
	case tea.KeyEsc:
		m.filtering = false
		m.filterInput.Blur()
		g.setFilter("")
		return nil
	}
	var cmd tea.Cmd
	m.filterInput, cmd = m.filterInput.Update(k)
	g.setFilter(m.filterInput.Value())
	return cmd
}

// chooseReset asks which stored component to empty, then confirms.
func (m *Model) chooseReset() tea.Cmd {
	if m.status == nil {
		return m.say("not connected to localaws yet", true)
	}
	options := append([]string{"all"}, m.status.Components...)
	m.openModal(&picker{
		title:   "Reset which component?",
		options: options,
		choose: func(m *Model, component string) tea.Cmd {
			return m.ask("Reset "+component+"? Its stored state is deleted.", func(m *Model) tea.Cmd {
				return m.call("resetting "+component+"…", func(c *client) resultMsg {
					if err := c.reset(component); err != nil {
						return resultMsg{err: err}
					}
					return resultMsg{text: "reset " + component}
				})
			})
		},
	})
	return nil
}
