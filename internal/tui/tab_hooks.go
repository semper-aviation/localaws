package tui

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// hooksTab lists the catch-all hooks (Zapier and friends) and what each
// answers.
type hooksTab struct{}

func (hooksTab) name() string { return "Hooks" }
func (hooksTab) empty() string {
	return "No hooks yet: one appears once it is called or given an answer."
}

func (hooksTab) columns() []column {
	return []column{
		{title: "Hook", width: 16, flex: 2},
		{title: "Answers", width: 8, tone: httpTone},
		{title: "Body", width: 16, flex: 4, tone: mutedTone},
	}
}

func (hooksTab) fromStatus(st *serverStatus) []row {
	rows := make([]row, len(st.Hooks))
	for i, h := range st.Hooks {
		rows[i] = row{id: h.Name, item: h, cells: []string{h.Name, fmt.Sprint(h.Status), orDash(string(h.Body))}}
	}
	return rows
}

func (hooksTab) open(r row) *detail {
	h := r.item.(hookInfo)
	code := fmt.Sprint(h.Status)
	var d doc
	d.fields("Hook", h.Name, "Answers", httpTone(code).Render(code))
	d.section("Body", prettyJSON(string(h.Body)))
	return &detail{title: h.Name, row: r, body: d.String()}
}

func (hooksTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "set status")), onItem: true, run: setHookStatus},
	}
}

// setHookStatus changes the status code a hook answers with; an empty
// answer restores the default 200.
func setHookStatus(m *Model, r row) tea.Cmd {
	h := r.item.(hookInfo)
	current := ""
	if h.Status != 200 {
		current = fmt.Sprint(h.Status)
	}
	m.openModal(newForm("What should "+h.Name+" answer?", "save", func(m *Model, f *form) (tea.Cmd, error) {
		status := 0
		if text := f.value(0); text != "" {
			n, err := strconv.Atoi(text)
			if err != nil || n < 100 || n > 599 {
				return nil, errors.New("a status is a number from 100 to 599, or empty for the default")
			}
			status = n
		}
		return m.call("updating "+h.Name+"…", func(c *client) resultMsg {
			// The endpoint replaces the body too; keep it unless restoring
			// the default.
			body := h.Body
			if status == 0 {
				body = nil
			}
			if err := c.setHookResponse(h.Name, status, body); err != nil {
				return resultMsg{err: err}
			}
			if status == 0 {
				return resultMsg{text: h.Name + " answers 200 again"}
			}
			return resultMsg{text: fmt.Sprintf("%s now answers %d", h.Name, status)}
		}), nil
	}).field("Status code", current, "200 (the default)"))
	return nil
}
