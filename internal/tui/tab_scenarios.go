package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// The scenarios API's shapes (see internal/scenarios), declared here like
// the rest of the wire format.

type scenarioInfo struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Params      []scenarioParam `json:"params"`
	Steps       []scenarioStep  `json:"steps"`
}

type scenarioParam struct {
	Name         string           `json:"name"`
	Label        string           `json:"label"`
	Default      string           `json:"default"`
	Required     bool             `json:"required"`
	Choices      []scenarioChoice `json:"choices"`
	HasQuery     bool             `json:"hasQuery"`
	ChoicesError string           `json:"choicesError"`
}

type scenarioChoice struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type scenarioStep struct {
	Index int    `json:"index"`
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

type scenarioRun struct {
	ID          string               `json:"id"`
	Scenario    string               `json:"scenario"`
	Params      map[string]string    `json:"params"`
	DryRun      bool                 `json:"dryRun"`
	Status      string               `json:"status"`
	Error       string               `json:"error"`
	StartedAt   time.Time            `json:"startedAt"`
	FinishedAt  time.Time            `json:"finishedAt"`
	Steps       []scenarioStepResult `json:"steps"`
	Invocations []scenarioInvocation `json:"invocations"`
}

type scenarioStepResult struct {
	Index      int             `json:"index"`
	Kind       string          `json:"kind"`
	Title      string          `json:"title"`
	Status     string          `json:"status"`
	Summary    string          `json:"summary"`
	Error      string          `json:"error"`
	DurationMS int64           `json:"durationMs"`
	Output     json.RawMessage `json:"output"`
}

type scenarioInvocation struct {
	ID       string `json:"id"`
	Function string `json:"function"`
	Source   string `json:"source"`
	Status   string `json:"status"`
	Step     int    `json:"step"`
}

func (c *client) scenarios() ([]scenarioInfo, error) {
	var out []scenarioInfo
	err := c.call(http.MethodGet, "/scenarios", nil, &out, pollTimeout)
	return out, err
}

// scenario returns one scenario with its query choices run.
func (c *client) scenario(name string) (scenarioInfo, error) {
	var out scenarioInfo
	err := c.call(http.MethodGet, "/scenarios/"+url.PathEscape(name), nil, &out, pollTimeout)
	return out, err
}

func (c *client) scenarioRuns(scenario string, limit int) ([]scenarioRun, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if scenario != "" {
		q.Set("scenario", scenario)
	}
	var out []scenarioRun
	err := c.call(http.MethodGet, "/scenarios/runs?"+q.Encode(), nil, &out, pollTimeout)
	return out, err
}

func (c *client) scenarioRun(id string) (scenarioRun, error) {
	var out scenarioRun
	err := c.call(http.MethodGet, "/scenarios/runs/"+url.PathEscape(id), nil, &out, pollTimeout)
	return out, err
}

func (c *client) startScenario(name string, params map[string]string, dryRun bool) (scenarioRun, error) {
	body := struct {
		Params map[string]string `json:"params"`
		DryRun bool              `json:"dryRun"`
	}{params, dryRun}
	var out scenarioRun
	err := c.call(http.MethodPost, "/scenarios/"+url.PathEscape(name)+"/run", body, &out, pollTimeout)
	return out, err
}

func (c *client) cancelScenarioRun(id string) error {
	return c.call(http.MethodPost, "/scenarios/runs/"+url.PathEscape(id)+"/cancel", nil, nil, pollTimeout)
}

// applyMsg is work that finished off the UI loop and now changes the model
// (opens a dialog or a detail view with what it fetched).
type applyMsg func(m *Model) tea.Cmd

// scenarioRow is a scenario and its newest run.
type scenarioRow struct {
	info scenarioInfo
	last *scenarioRun
}

// scenariosTab lists localaws.json's scenarios and runs them.
type scenariosTab struct{}

func (scenariosTab) name() string { return "Scenarios" }
func (scenariosTab) empty() string {
	return "No scenarios: add them to localaws.json's scenarios section (see the README)."
}

func (scenariosTab) columns() []column {
	return []column{
		{title: "Scenario", width: 18, flex: 2},
		{title: "Title", width: 20, flex: 3, tone: mutedTone},
		{title: "Steps", width: 5, right: true},
		{title: "Last run", width: 12, flex: 1, tone: scenarioTone},
		{title: "When", width: 10},
	}
}

func (scenariosTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		list, err := c.scenarios()
		if err != nil {
			return nil, err
		}
		runs, err := c.scenarioRuns("", 100)
		if err != nil {
			return nil, err
		}
		newest := map[string]*scenarioRun{}
		for i := range runs { // newest first
			if newest[runs[i].Scenario] == nil {
				newest[runs[i].Scenario] = &runs[i]
			}
		}
		rows := make([]row, len(list))
		for i, s := range list {
			last, when := "", ""
			if r := newest[s.Name]; r != nil {
				last, when = runLabel(*r), clock(r.StartedAt)
			}
			rows[i] = row{id: s.Name, item: scenarioRow{info: s, last: newest[s.Name]}, cells: []string{s.Name, s.Title, fmt.Sprint(len(s.Steps)), last, when}}
		}
		return rows, nil
	}
}

func runLabel(r scenarioRun) string {
	if r.DryRun {
		return r.Status + " (dry)"
	}
	return r.Status
}

// scenarioTone colours a run's or a step's status.
func scenarioTone(cell string) lipgloss.Style {
	switch {
	case strings.HasPrefix(cell, "succeeded"), strings.HasPrefix(cell, "ok"):
		return styleOK
	case strings.HasPrefix(cell, "failed"):
		return styleErr
	case strings.HasPrefix(cell, "running"), strings.HasPrefix(cell, "pending"):
		return styleWarn
	case strings.HasPrefix(cell, "skipped"), strings.HasPrefix(cell, "canceled"):
		return styleMuted
	}
	return stylePlain
}

// open shows the scenario and its newest run, live.
func (scenariosTab) open(r row) *detail {
	info := r.item.(scenarioRow).info
	return &detail{title: "scenario " + info.Name, row: r, load: func(c *client) (string, error) {
		runs, err := c.scenarioRuns(info.Name, 1)
		if err != nil {
			return "", err
		}
		var run *scenarioRun
		if len(runs) > 0 {
			full, err := c.scenarioRun(runs[0].ID)
			if err != nil {
				return "", err
			}
			run = &full
		}
		return scenarioBody(info, run), nil
	}}
}

func scenarioBody(info scenarioInfo, run *scenarioRun) string {
	var d doc
	d.fields("Scenario", info.Name, "Title", info.Title)
	if info.Description != "" {
		d.section("Description", info.Description)
	}
	if len(info.Params) > 0 {
		var lines []string
		for _, p := range info.Params {
			line := styleBold.Render(p.Name)
			if p.Label != "" {
				line += " " + p.Label
			}
			if p.Required {
				line += styleWarn.Render(" required")
			}
			if p.Default != "" {
				line += styleMuted.Render(" default " + p.Default)
			}
			if p.HasQuery {
				line += styleMuted.Render(" (choices from a query)")
			}
			lines = append(lines, line)
		}
		d.section("Parameters", strings.Join(lines, "\n"))
	}
	var steps []string
	for _, s := range info.Steps {
		steps = append(steps, fmt.Sprintf("%d  %s", s.Index, s.Title))
	}
	d.section("Steps", strings.Join(steps, "\n"))
	if run == nil {
		d.section("Last run", styleMuted.Render("never run: x runs it, D runs its SQL and rolls it back"))
	} else {
		writeRun(&d, *run, "Last run")
	}
	return d.String()
}

// writeRun adds a run's status, each step's result, and the invocations
// made meanwhile.
func writeRun(d *doc, run scenarioRun, title string) {
	took := ""
	if !run.FinishedAt.IsZero() {
		took = duration(run.FinishedAt.Sub(run.StartedAt).Milliseconds())
	}
	var params []string
	for k, v := range run.Params {
		params = append(params, k+"="+v)
	}
	sort.Strings(params)
	status := run.Status
	if run.DryRun {
		status += " (dry run)"
	}
	failure := ""
	if run.Error != "" {
		failure = styleErr.Render(run.Error)
	}
	d.section(title, fieldLines("Run", run.ID, "Status", scenarioTone(status).Render(status), "Params", strings.Join(params, " "),
		"Started", stamp(run.StartedAt), "Took", took, "Error", failure))
	var lines []string
	for _, s := range run.Steps {
		line := fmt.Sprintf("%d  %s  %s", s.Index, scenarioTone(s.Status).Render(fmt.Sprintf("%-7s", s.Status)), s.Title)
		if s.Summary != "" {
			line += styleMuted.Render(" — " + s.Summary)
		}
		if s.Status == "ok" || s.Status == "failed" {
			line += styleMuted.Render(" (" + duration(s.DurationMS) + ")")
		}
		lines = append(lines, line)
		if s.Error != "" {
			lines = append(lines, paint(styleErr, indent(s.Error)))
		}
		if out := strings.TrimSpace(string(s.Output)); out != "" && out != "null" {
			lines = append(lines, paint(styleMuted, indent(prettyJSON(out))))
		}
	}
	d.section("Steps run", strings.Join(lines, "\n"))
	if len(run.Invocations) > 0 {
		var invs []string
		for _, inv := range run.Invocations {
			by := "     "
			if inv.Step >= 0 {
				by = fmt.Sprintf("step %d", inv.Step)
			}
			invs = append(invs, fmt.Sprintf("%s  %s  %s  %s  %s", short(inv.ID), by, invocationTone(inv.Status).Render(fmt.Sprintf("%-7s", inv.Status)), inv.Function, styleMuted.Render(inv.Source)))
		}
		d.section("Invocations (v opens one)", strings.Join(invs, "\n"))
	}
}

func indent(text string) string {
	return "   " + strings.ReplaceAll(text, "\n", "\n   ")
}

func (scenariosTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "run")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			return askScenario(m, r, false)
		}},
		{key: key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "dry run")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			return askScenario(m, r, true)
		}},
		{key: key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "cancel run")), onItem: true, run: cancelScenario},
		{key: key.NewBinding(key.WithKeys("v"), key.WithHelp("v", "view invocation")), onItem: true, run: pickScenarioInvocation},
	}
}

// askScenario asks for the parameters (running any choices queries first),
// or just for a yes without any.
func askScenario(m *Model, r row, dryRun bool) tea.Cmd {
	info := r.item.(scenarioRow).info
	if len(info.Params) == 0 {
		prompt := "Run " + info.Name + "?"
		if dryRun {
			prompt = "Dry-run " + info.Name + "? Its SQL is rolled back and the other steps are skipped."
		}
		return m.ask(prompt, func(m *Model) tea.Cmd { return startScenario(m, r, nil, dryRun) })
	}
	queried := false
	for _, p := range info.Params {
		queried = queried || p.HasQuery
	}
	if !queried {
		m.openModal(newParamForm(r, info, dryRun))
		return nil
	}
	c := m.client
	return tea.Batch(m.say("loading the choices for "+info.Name+"…", false), func() tea.Msg {
		full, err := c.scenario(info.Name)
		if err != nil {
			return resultMsg{err: err}
		}
		return applyMsg(func(m *Model) tea.Cmd {
			m.flash = ""
			m.openModal(newParamForm(r, full, dryRun))
			return nil
		})
	})
}

// startScenario starts a run and opens it, following it live.
func startScenario(m *Model, r row, params map[string]string, dryRun bool) tea.Cmd {
	info := r.item.(scenarioRow).info
	c := m.client
	return tea.Batch(m.say("starting "+info.Name+"…", false), func() tea.Msg {
		if err := c.checkOwner(); err != nil {
			return resultMsg{err: err}
		}
		run, err := c.startScenario(info.Name, params, dryRun)
		if err != nil {
			return resultMsg{err: err}
		}
		return applyMsg(func(m *Model) tea.Cmd {
			d := &detail{title: "run of " + info.Name, row: r, load: func(c *client) (string, error) {
				latest, err := c.scenarioRun(run.ID)
				if err != nil {
					return "", err
				}
				var d doc
				writeRun(&d, latest, "Run of "+info.Name)
				return d.String(), nil
			}}
			return tea.Batch(m.say("started "+info.Name+" ("+short(run.ID)+")", false), m.openDetail(d))
		})
	})
}

// newestRun fetches a scenario's newest run with its invocations.
func newestRun(c *client, name string) (*scenarioRun, error) {
	runs, err := c.scenarioRuns(name, 1)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	run, err := c.scenarioRun(runs[0].ID)
	return &run, err
}

func cancelScenario(m *Model, r row) tea.Cmd {
	name := r.item.(scenarioRow).info.Name
	return m.call("canceling "+name+"…", func(c *client) resultMsg {
		run, err := newestRun(c, name)
		switch {
		case err != nil:
			return resultMsg{err: err}
		case run == nil || run.Status != "running":
			return resultMsg{text: name + " is not running", failed: true}
		}
		if err := c.cancelScenarioRun(run.ID); err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: "canceled " + name + " (" + short(run.ID) + ")"}
	})
}

// pickScenarioInvocation offers the invocations of the newest run, and opens
// the chosen one in the Invocations tab.
func pickScenarioInvocation(m *Model, r row) tea.Cmd {
	name := r.item.(scenarioRow).info.Name
	c := m.client
	return func() tea.Msg {
		run, err := newestRun(c, name)
		if err != nil {
			return resultMsg{err: err}
		}
		if run == nil || len(run.Invocations) == 0 {
			return resultMsg{text: "no invocations from " + name + "'s last run", failed: true}
		}
		return applyMsg(func(m *Model) tea.Cmd {
			options := make([]string, len(run.Invocations))
			for i, inv := range run.Invocations {
				options[i] = fmt.Sprintf("%s  %-7s %s", short(inv.ID), inv.Status, inv.Function)
			}
			m.openModal(&picker{title: "Open which invocation?", options: options, choose: func(m *Model, option string) tea.Cmd {
				for i, o := range options {
					if o == option {
						return m.jumpToInvocation(run.Invocations[i].ID, run.Invocations[i].Function)
					}
				}
				return nil
			}})
			return nil
		})
	}
}

// paramForm asks for a scenario's parameters. A parameter with choices
// steps through them with ↑/↓, and still takes any value typed.
type paramForm struct {
	row     row
	info    scenarioInfo
	dryRun  bool
	inputs  []textinput.Model
	choices [][]scenarioChoice
	picked  []int // the choice shown for each input, -1 for none
	focus   int
	err     string
	width   int
}

func newParamForm(r row, info scenarioInfo, dryRun bool) *paramForm {
	f := &paramForm{row: r, info: info, dryRun: dryRun}
	for _, p := range info.Params {
		in := textinput.New()
		in.Prompt = "› "
		in.PromptStyle = styleAccent
		in.PlaceholderStyle = styleMuted
		in.Cursor.SetMode(cursor.CursorStatic)
		if len(p.Choices) > 0 {
			in.Placeholder = "↑/↓ for the " + plural(len(p.Choices), "choice")
		}
		in.SetValue(p.Default)
		picked := -1
		for i, c := range p.Choices {
			if c.Value == p.Default {
				picked = i
			}
		}
		f.inputs = append(f.inputs, in)
		f.choices = append(f.choices, p.Choices)
		f.picked = append(f.picked, picked)
	}
	f.focusOn(0)
	return f
}

func (f *paramForm) focusOn(i int) {
	f.focus = i
	for j := range f.inputs {
		if j == i {
			f.inputs[j].Focus()
		} else {
			f.inputs[j].Blur()
		}
	}
}

func (f *paramForm) update(m *Model, k tea.KeyMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "esc":
		return true, nil
	case "enter", "ctrl+s":
		params := map[string]string{}
		for i, p := range f.info.Params {
			v := strings.TrimSpace(f.inputs[i].Value())
			if v == "" && p.Required {
				f.err = p.Name + " is required"
				f.focusOn(i)
				return false, nil
			}
			if v != "" {
				params[p.Name] = v
			}
		}
		return true, startScenario(m, f.row, params, f.dryRun)
	case "tab":
		f.focusOn((f.focus + 1) % len(f.inputs))
		return false, nil
	case "shift+tab":
		f.focusOn((f.focus + len(f.inputs) - 1) % len(f.inputs))
		return false, nil
	case "up", "down":
		if choices := f.choices[f.focus]; len(choices) > 0 {
			step := 1
			if k.String() == "up" {
				step = len(choices) - 1
			}
			next := 0
			if f.picked[f.focus] >= 0 {
				next = (f.picked[f.focus] + step) % len(choices)
			}
			f.picked[f.focus] = next
			f.inputs[f.focus].SetValue(choices[next].Value)
			f.inputs[f.focus].CursorEnd()
		}
		return false, nil
	}
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(k)
	f.picked[f.focus] = -1
	for i, c := range f.choices[f.focus] {
		if c.Value == f.inputs[f.focus].Value() {
			f.picked[f.focus] = i
		}
	}
	return false, cmd
}

func (f *paramForm) resize(width, _ int) {
	f.width = width
	for i := range f.inputs {
		f.inputs[i].Width = boxWidth(width) - 7
	}
}

func (f *paramForm) view() string {
	title := "Run " + f.info.Name
	if f.dryRun {
		title = "Dry-run " + f.info.Name + styleMuted.Render(" (SQL rolled back, other steps skipped)")
	}
	lines := []string{styleBold.Render(title)}
	for i, p := range f.info.Params {
		label := p.Name
		if p.Label != "" {
			label += " · " + p.Label
		}
		if p.Required {
			label += " *"
		}
		style := styleMuted
		if i == f.focus {
			style = styleAccent
		}
		lines = append(lines, "", style.Render(label), f.inputs[i].View())
		if n := f.picked[i]; n >= 0 {
			c := f.choices[i][n]
			lines = append(lines, styleMuted.Render(fmt.Sprintf("  choice %d of %d %s", n+1, len(f.choices[i]), c.Label)))
		}
		if p.ChoicesError != "" {
			lines = append(lines, styleErr.Render("  choices query failed: "+p.ChoicesError))
		}
	}
	if f.err != "" {
		lines = append(lines, "", styleErr.Render(f.err))
	}
	lines = append(lines, "", keyHint("enter", "run", "↑/↓", "choices", "tab", "next field", "esc", "cancel"))
	return styleBox.Width(boxWidth(f.width)).Render(strings.Join(lines, "\n"))
}
