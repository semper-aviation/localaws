package tui

import (
	"fmt"
	"slices"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// replayModes are the modes m steps through.
var replayModes = []string{"auto", "replay", "record", "passthrough"}

// replayTab lists the partner APIs localaws records and plays back.
type replayTab struct{}

func (replayTab) name() string { return "Replay" }
func (replayTab) empty() string {
	return "No replay services: none of their URLs is set in the env files."
}

func (replayTab) columns() []column {
	return []column{
		{title: "Variable", width: 20, flex: 2},
		{title: "Mode", width: 11, tone: modeTone},
		{title: "Recordings", width: 10, right: true},
		{title: "Upstream", width: 16, flex: 3, tone: mutedTone},
	}
}

// modeTone marks the modes that reach the real partner API.
func modeTone(mode string) lipgloss.Style {
	switch mode {
	case "replay":
		return styleOK
	case "record", "passthrough":
		return styleWarn
	}
	return stylePlain
}

func (replayTab) fromStatus(st *serverStatus) []row {
	rows := make([]row, len(st.Replay))
	for i, s := range st.Replay {
		rows[i] = row{id: s.Var, item: s, cells: []string{s.Var, s.Mode, fmt.Sprint(s.Recordings), s.Upstream}}
	}
	return rows
}

func (replayTab) open(r row) *detail {
	s := r.item.(replayService)
	matchBody := "no: requests match on method and path only"
	if s.MatchBody {
		matchBody = "yes"
	}
	var d doc
	d.fields("Variable", s.Var, "Upstream", s.Upstream, "Mode", modeTone(s.Mode).Render(s.Mode), "Match body", matchBody, "Recordings", fmt.Sprint(s.Recordings))
	d.section("Modes", fieldLines(
		"auto", "play back a recording; call upstream and record when there is none",
		"replay", "play back only; a request with no recording fails",
		"record", "always call upstream and record the answer",
		"passthrough", "call upstream without recording",
	))
	return &detail{title: s.Var, row: r, body: d.String()}
}

func (replayTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("m"), key.WithHelp("m", "next mode")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			s := r.item.(replayService)
			mode := replayModes[(slices.Index(replayModes, s.Mode)+1)%len(replayModes)]
			return m.call("setting "+s.Var+" to "+mode+"…", func(c *client) resultMsg {
				if err := c.setReplayMode(s.Var, mode); err != nil {
					return resultMsg{err: err}
				}
				return resultMsg{text: s.Var + " → " + mode}
			})
		}},
		{key: key.NewBinding(key.WithKeys("C"), key.WithHelp("C", "clear recordings")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			s := r.item.(replayService)
			return m.ask(fmt.Sprintf("Delete the %s of %s?", plural(s.Recordings, "recording"), s.Var), func(m *Model) tea.Cmd {
				return m.call("clearing "+s.Var+"…", func(c *client) resultMsg {
					if err := c.clearReplay(s.Var); err != nil {
						return resultMsg{err: err}
					}
					return resultMsg{text: "cleared the recordings of " + s.Var}
				})
			})
		}},
	}
}
