package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// invocationsTab lists recent invocations, of every function or of one.
type invocationsTab struct {
	function string   // "" for every function
	cycle    []string // the functions f steps through
}

func (t *invocationsTab) name() string  { return "Invocations" }
func (t *invocationsTab) empty() string { return "No invocations yet." }

func (t *invocationsTab) columns() []column {
	return []column{
		{title: "Time", width: 12},
		{title: "Function", width: 20, flex: 3},
		{title: "Source", width: 12, flex: 2, tone: mutedTone},
		{title: "Status", width: 14, flex: 1, tone: invocationTone},
		{title: "Duration", width: 9, right: true},
	}
}

func (t *invocationsTab) caption(*serverStatus) string {
	if t.function == "" {
		return "all functions"
	}
	return "function " + t.function
}

func (t *invocationsTab) fetch(*serverStatus) func(*client) ([]row, error) {
	function := t.function
	return func(c *client) ([]row, error) {
		list, err := c.invocations(function, 200)
		if err != nil {
			return nil, err
		}
		rows := make([]row, len(list))
		for i, inv := range list {
			status := inv.Status
			if inv.ErrorType != "" {
				status += " · " + inv.ErrorType
			}
			rows[i] = row{id: inv.ID, item: inv, cells: []string{clock(inv.Enqueued), inv.Function, inv.Source, status, took(inv)}}
		}
		return rows, nil
	}
}

func took(inv invocation) string {
	if inv.Status == "queued" {
		return ""
	}
	return duration(inv.DurationMS)
}

func (t *invocationsTab) open(r row) *detail { return invocationDetail(r.item.(invocation)) }

// invocationDetail fetches the invocation by ID, so it also works for one
// that is not in the list yet.
func invocationDetail(inv invocation) *detail {
	return &detail{
		title: inv.Function + "  " + inv.ID,
		row:   row{id: inv.ID, item: inv},
		load: func(c *client) (string, error) {
			full, err := c.invocation(inv.ID)
			if err != nil {
				return "", err
			}
			return renderInvocation(full), nil
		},
	}
}

func renderInvocation(inv invocation) string {
	var d doc
	d.fields(
		"Request ID", inv.ID,
		"Function", inv.Function,
		"Source", inv.Source,
		"Status", invocationTone(inv.Status).Render(inv.Status),
		"Enqueued", stamp(inv.Enqueued),
		"Started", stamp(inv.Started),
		"Duration", took(inv),
	)
	if inv.ErrorType != "" || inv.ErrorMessage != "" {
		d.section("Error", paint(styleErr, strings.TrimPrefix(inv.ErrorType+": "+inv.ErrorMessage, ": ")))
	}
	d.section("Logs", strings.Join(inv.Logs, "\n"))
	d.section("Event", prettyJSON(inv.Request))
	d.section("Response", prettyJSON(inv.Response))
	return d.String()
}

func (t *invocationsTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "replay")), onItem: true, run: t.replay},
		{key: key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "next function")), run: t.nextFunction},
	}
}

func (t *invocationsTab) replay(m *Model, r row) tea.Cmd {
	inv := r.item.(invocation)
	return m.call("replaying "+short(inv.ID)+"…", func(c *client) resultMsg {
		res, err := c.replay(inv.ID)
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{
			text:   fmt.Sprintf("replayed %s as %s%s", short(inv.ID), res.RequestID, outcome(res.Failed)),
			failed: res.Failed,
			jump:   res.RequestID, jumpFunction: inv.Function,
		}
	})
}

// nextFunction steps the filter through the functions in the unfiltered
// list (every function when it is empty), then back to all of them.
func (t *invocationsTab) nextFunction(m *Model, _ row) tea.Cmd {
	if t.function == "" {
		t.cycle = nil
		for _, r := range m.current().grid.all {
			if fn := r.item.(invocation).Function; !slices.Contains(t.cycle, fn) {
				t.cycle = append(t.cycle, fn)
			}
		}
		if len(t.cycle) == 0 && m.status != nil {
			for _, f := range m.status.Functions {
				t.cycle = append(t.cycle, f.Name)
			}
		}
		slices.Sort(t.cycle)
	}
	next := ""
	if i := slices.Index(t.cycle, t.function); i+1 < len(t.cycle) {
		next = t.cycle[i+1]
	}
	t.function = next
	return m.filtersChanged()
}

func outcome(failed bool) string {
	if failed {
		return " (failed)"
	}
	return " (ok)"
}
