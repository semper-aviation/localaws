package tui

import (
	"slices"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// keys are the bindings every tab shares. Tabs add their own (see action);
// a tab's key wins over a shared one, which is how Outbox and HubSpot use k.
var keys = struct {
	quit, help, refresh, reset, filter, open, back key.Binding
	digits, nextTab, prevTab                       key.Binding
	up, down, top, bottom                          key.Binding
	pageUp, pageDown, halfUp, halfDown             key.Binding
}{
	quit:     key.NewBinding(key.WithKeys("q"), key.WithHelp("q", "quit")),
	help:     key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "keys")),
	refresh:  key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
	reset:    key.NewBinding(key.WithKeys("X"), key.WithHelp("X", "reset state")),
	filter:   key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
	open:     key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "open")),
	back:     key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
	digits:   key.NewBinding(key.WithKeys("1", "2", "3", "4", "5", "6", "7", "8", "9", "0"), key.WithHelp("1-9,0", "tab")),
	nextTab:  key.NewBinding(key.WithKeys("tab", "right"), key.WithHelp("tab/→", "next tab")),
	prevTab:  key.NewBinding(key.WithKeys("shift+tab", "left"), key.WithHelp("shift+tab/←", "previous tab")),
	up:       key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
	down:     key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
	top:      key.NewBinding(key.WithKeys("g", "home"), key.WithHelp("g", "top")),
	bottom:   key.NewBinding(key.WithKeys("G", "end"), key.WithHelp("G", "bottom")),
	pageUp:   key.NewBinding(key.WithKeys("pgup"), key.WithHelp("pgup", "page up")),
	pageDown: key.NewBinding(key.WithKeys("pgdown", " "), key.WithHelp("pgdn", "page down")),
	halfUp:   key.NewBinding(key.WithKeys("ctrl+u"), key.WithHelp("ctrl+u", "½ page up")),
	halfDown: key.NewBinding(key.WithKeys("ctrl+d"), key.WithHelp("ctrl+d", "½ page down")),
}

// digit is the tab a 1–9 key picks; 0 is the tenth.
func digit(k tea.KeyMsg) (int, bool) {
	if k.Type == tea.KeyRunes && len(k.Runes) == 1 && k.Runes[0] >= '1' && k.Runes[0] <= '9' {
		return int(k.Runes[0] - '1'), true
	}
	if k.Type == tea.KeyRunes && len(k.Runes) == 1 && k.Runes[0] == '0' {
		return 9, true
	}
	return 0, false
}

// action is one of a tab's own keys.
type action struct {
	key key.Binding
	// onItem keys act on the selected row. They also work in the detail
	// view, on the item shown there.
	onItem bool
	run    func(m *Model, r row) tea.Cmd
}

// helpView is the bottom line: a hint, or with ? every key that works now.
func (m *Model) helpView() string {
	if !m.showHelp {
		return m.help.ShortHelpView([]key.Binding{keys.help, keys.quit})
	}
	var own []key.Binding
	ownEnter, ownK := false, false
	if m.detail != nil {
		for _, a := range m.detail.keys {
			own = append(own, a.key)
		}
	}
	for _, a := range m.current().view.keys() {
		if m.detail == nil || (a.onItem && m.detail.row.item != nil) {
			own = append(own, a.key)
			ownEnter = ownEnter || slices.Contains(a.key.Keys(), "enter")
			ownK = ownK || slices.Contains(a.key.Keys(), "k")
		}
	}
	tabs := []key.Binding{keys.digits, keys.nextTab, keys.prevTab, keys.refresh, keys.reset, keys.help, keys.quit}
	if m.detail != nil {
		scroll := []key.Binding{keys.up, keys.down, keys.pageUp, keys.pageDown, keys.top, keys.bottom, keys.back}
		return m.help.FullHelpView([][]key.Binding{own, scroll, tabs})
	}
	up := keys.up
	if ownK {
		up = key.NewBinding(key.WithKeys("up"), key.WithHelp("↑", "up"))
	}
	move := []key.Binding{up, keys.down, keys.top, keys.bottom, keys.pageUp, keys.pageDown}
	if !ownEnter {
		move = append(move, keys.open)
	}
	move = append(move, keys.filter)
	return m.help.FullHelpView([][]key.Binding{own, move, tabs})
}
