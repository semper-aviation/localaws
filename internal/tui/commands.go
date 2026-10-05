package tui

import (
	"time"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
)

const (
	pollInterval = time.Second
	flashFor     = 5 * time.Second
)

// Messages. Every HTTP call runs in a tea.Cmd and reports back with one of
// these, so Update never waits on the server.
type (
	tickMsg   struct{}
	statusMsg struct {
		gen    int
		status *serverStatus
		err    error
	}
	rowsMsg struct {
		tab  *tabState
		gen  int
		rows []row
		err  error
	}
	detailMsg struct {
		seq  int
		body string
		err  error
	}
	// resultMsg reports a finished action for the status line, and may
	// open what the action produced.
	resultMsg struct {
		text   string
		failed bool
		err    error
		// jump opens this invocation (of jumpFunction) in the Invocations tab.
		jump, jumpFunction string
		// showTitle and showBody open a detail view (a webhook's answer).
		showTitle, showBody string
		// then runs on the UI loop after a success: the next step of a
		// flow that needed the server's answer first (a picker of results).
		then func(m *Model) tea.Cmd
	}
	flashExpiredMsg int
)

func tick() tea.Cmd {
	return tea.Tick(pollInterval, func(time.Time) tea.Msg { return tickMsg{} })
}

// poll refreshes the status, the active tab's rows and the open detail,
// skipping whatever is still in flight from the last poll.
func (m *Model) poll() tea.Cmd {
	var status tea.Cmd
	if !m.statusLoading {
		status = m.fetchStatus()
	}
	return tea.Batch(status, m.loadTab(m.current()), m.reloadDetail())
}

// refresh reloads now, dropping answers to requests made before.
func (m *Model) refresh() tea.Cmd {
	t := m.current()
	t.gen++
	t.loading = false
	return tea.Batch(m.fetchStatus(), m.loadTab(t), m.reloadDetail())
}

func (m *Model) fetchStatus() tea.Cmd {
	m.statusGen++
	m.statusLoading = true
	gen, c := m.statusGen, m.client
	return func() tea.Msg {
		st, err := c.status()
		return statusMsg{gen: gen, status: st, err: err}
	}
}

func (m *Model) loadTab(t *tabState) tea.Cmd {
	f, ok := t.view.(fetchedTab)
	if !ok || t.loading {
		return nil
	}
	fetch := f.fetch(m.status)
	t.loading = true
	gen, c := t.gen, m.client
	return func() tea.Msg {
		rows, err := fetch(c)
		return rowsMsg{tab: t, gen: gen, rows: rows, err: err}
	}
}

// filtersChanged reloads the active tab after one of its own filters
// changed, from the top.
func (m *Model) filtersChanged() tea.Cmd {
	t := m.current()
	t.gen++
	t.loading = false
	t.grid.cursor = 0
	return m.loadTab(t)
}

func (m *Model) openDetail(d *detail) tea.Cmd {
	m.detailSeq++
	d.seq = m.detailSeq
	d.vp = viewport.New(m.width, m.bodyHeight)
	m.detail = d
	// The key help differs in the detail view, and with it the body height.
	m.layout()
	if d.load == nil {
		d.setBody(d.body)
		return nil
	}
	return m.reloadDetail()
}

func (m *Model) reloadDetail() tea.Cmd {
	d := m.detail
	if d == nil || d.load == nil || d.loading {
		return nil
	}
	d.loading = true
	seq, load, c := d.seq, d.load, m.client
	return func() tea.Msg {
		body, err := load(c)
		return detailMsg{seq: seq, body: body, err: err}
	}
}

// call runs work off the UI loop, showing pending in the status line until
// work reports back.
func (m *Model) call(pending string, work func(*client) resultMsg) tea.Cmd {
	m.flashSeq++
	m.flash, m.flashErr = pending, false
	c := m.client
	return func() tea.Msg {
		if err := c.checkOwner(); err != nil {
			return resultMsg{err: err}
		}
		return work(c)
	}
}

// say shows a transient line in the status bar.
func (m *Model) say(text string, isErr bool) tea.Cmd {
	m.flashSeq++
	m.flash, m.flashErr = text, isErr
	seq := m.flashSeq
	return tea.Tick(flashFor, func(time.Time) tea.Msg { return flashExpiredMsg(seq) })
}

// ask opens a yes/no question; yes runs on y.
func (m *Model) ask(prompt string, yes func(m *Model) tea.Cmd) tea.Cmd {
	m.openModal(&confirm{prompt: prompt, yes: yes})
	return nil
}

func (m *Model) openModal(dialog modal) {
	m.modal = dialog
	dialog.resize(m.width, m.bodyHeight)
}

// jumpToInvocation shows an invocation an action started: the Invocations
// tab with its row selected once the list has it, and its detail open.
func (m *Model) jumpToInvocation(id, function string) tea.Cmd {
	t := m.tabs[0]
	if inv := t.view.(*invocationsTab); inv.function != "" && inv.function != function {
		inv.function = ""
	}
	// A filter the new row might not match would hide where we jumped to.
	t.grid.setFilter("")
	if m.filtering {
		m.filtering = false
		m.filterInput.Blur()
	}
	t.gen++
	t.loading = false
	t.grid.pending = id
	return tea.Batch(m.switchTab(0), m.openDetail(invocationDetail(invocation{ID: id, Function: function})))
}
