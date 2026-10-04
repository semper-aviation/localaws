package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// schedulesTab lists the EventBridge rules: schedules and event patterns.
type schedulesTab struct{}

func (schedulesTab) name() string  { return "Schedules" }
func (schedulesTab) empty() string { return "No rules." }

func (schedulesTab) columns() []column {
	return []column{
		{title: "Rule", width: 20, flex: 2},
		{title: "Schedule", width: 16, flex: 1},
		{title: "Enabled", width: 7, tone: yesNoTone},
		{title: "Next run", width: 12},
		{title: "Targets", width: 16, flex: 3, tone: mutedTone},
	}
}

func (schedulesTab) fromStatus(st *serverStatus) []row {
	rows := make([]row, len(st.Rules))
	for i, r := range st.Rules {
		schedule, enabled, next := r.Schedule, "no", ""
		if schedule == "" {
			schedule = "event pattern"
		}
		if r.Enabled {
			enabled = "yes"
			next = clock(r.NextRun)
		}
		rows[i] = row{id: r.Name, item: r, cells: []string{r.Name, schedule, enabled, next, strings.Join(r.Targets, ", ")}}
	}
	return rows
}

func (schedulesTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("enter", "x"), key.WithHelp("enter/x", "run now")), onItem: true, run: runRule},
	}
}

// runRule fires a schedule's function now and opens the invocation.
func runRule(m *Model, r row) tea.Cmd {
	rule := r.item.(ruleInfo)
	if rule.Schedule == "" {
		return m.say(rule.Name+" is an event-pattern rule; only schedules run on demand", true)
	}
	function := ""
	for _, target := range rule.Targets {
		if name, ok := strings.CutPrefix(target, "function "); ok {
			function = name
			break
		}
	}
	if function == "" {
		return m.say(rule.Name+" does not target a function", true)
	}
	return m.call("running "+function+"…", func(c *client) resultMsg {
		ids, err := c.runSchedule(function)
		if err != nil {
			return resultMsg{err: err}
		}
		res := resultMsg{text: fmt.Sprintf("ran %s: %s", function, plural(len(ids), "invocation"))}
		if len(ids) > 0 {
			res.jump, res.jumpFunction = ids[0], function
		}
		return res
	})
}
