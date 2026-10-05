package tui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// eventsTab lists, for each provider localaws.json's webhooks section
// configures, the external events localaws can simulate (a refund, a
// Persona decision, an SMS that fails), from /api/events. Each opens a form
// whose choices come from what the fakes hold; sending shows each webhook's
// answer and selects the invocation it started in the Invocations tab.
type eventsTab struct{}

// The wire shapes of /api/events (internal/webhooks/events.go).
type (
	eventProvider struct {
		Provider string        `json:"provider"`
		Target   string        `json:"target"`
		Error    string        `json:"error"`
		Actions  []eventAction `json:"actions"`
	}
	eventAction struct {
		Name   string       `json:"name"`
		Label  string       `json:"label"`
		Help   string       `json:"help"`
		Fields []eventField `json:"fields"`
	}
	eventField struct {
		Name      string        `json:"name"`
		Label     string        `json:"label"`
		Value     string        `json:"value"`
		Help      string        `json:"help"`
		Options   []eventOption `json:"options"`
		Strict    bool          `json:"strict"`
		Multiline bool          `json:"multiline"`
	}
	eventOption struct {
		Value string `json:"value"`
		Label string `json:"label"`
	}
	eventResult struct {
		Function   string `json:"function"`
		Target     string `json:"target"`
		Invocation string `json:"invocation"`
		Status     int    `json:"status"`
		Response   string `json:"response"`
		Event      string `json:"event"`
	}
	eventOutcome struct {
		Summary string          `json:"summary"`
		Results []eventResult   `json:"results"`
		Object  json.RawMessage `json:"object"`
	}
	// eventEntry is one row: a provider's action.
	eventEntry struct {
		provider eventProvider
		action   eventAction
	}
)

func (c *client) events() ([]eventProvider, error) {
	var out []eventProvider
	err := c.call(http.MethodGet, "/events", nil, &out, pollTimeout)
	return out, err
}

func (c *client) runEvent(provider, action string, fields map[string]string) (eventOutcome, error) {
	var out eventOutcome
	body := map[string]any{"provider": provider, "action": action, "fields": fields}
	err := c.call(http.MethodPost, "/events/send", body, &out, actionTimeout)
	return out, err
}

func (eventsTab) name() string { return "Events" }
func (eventsTab) empty() string {
	return "No providers: list them in localaws.json's webhooks section to simulate their events here."
}

func (eventsTab) columns() []column {
	return []column{
		{title: "Provider", width: 9},
		{title: "Event", width: 24, flex: 3},
		{title: "Sends to", width: 20, flex: 2, tone: mutedTone},
		{title: "", width: 10, tone: eventTone},
	}
}

func eventTone(cell string) lipgloss.Style {
	if cell == "ready" {
		return styleOK
	}
	return styleErr
}

func (eventsTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		providers, err := c.events()
		if err != nil {
			return nil, err
		}
		var rows []row
		for _, p := range providers {
			state := "ready"
			if p.Error != "" {
				state = "not set up"
			}
			for _, a := range p.Actions {
				rows = append(rows, row{id: p.Provider + "/" + a.Name, item: eventEntry{p, a}, cells: []string{p.Provider, a.Label, orDash(p.Target), state}})
			}
		}
		return rows, nil
	}
}

func (eventsTab) open(r row) *detail {
	e := r.item.(eventEntry)
	var d doc
	d.fields("Provider", e.provider.Provider, "Event", e.action.Label, "Sends to", orDash(e.provider.Target))
	if e.provider.Error != "" {
		d.fields("Problem", styleErr.Render(e.provider.Error))
	}
	if e.action.Help != "" {
		d.section("What it sends", e.action.Help)
	}
	var lines []string
	for _, f := range e.action.Fields {
		line := f.Name
		if f.Value != "" {
			line += " = " + f.Value
		}
		if f.Help != "" {
			line += styleMuted.Render("  " + f.Help)
		}
		lines = append(lines, line)
	}
	d.section("Fields (s opens the form)", strings.Join(lines, "\n"))
	return &detail{title: e.provider.Provider + " " + e.action.Name, row: r, body: d.String()}
}

func (eventsTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "simulate")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			e := r.item.(eventEntry)
			if e.provider.Error != "" {
				return m.say(e.provider.Error, true)
			}
			m.openModal(newEventForm(e))
			return nil
		}},
	}
}

// runEventCmd sends the action and reports each webhook's answer.
func runEventCmd(m *Model, e eventEntry, fields map[string]string) tea.Cmd {
	return m.call("simulating "+e.provider.Provider+" "+e.action.Name+"…", func(c *client) resultMsg {
		out, err := c.runEvent(e.provider.Provider, e.action.Name, fields)
		if err != nil {
			return resultMsg{err: err}
		}
		return eventResultMsg(e, out)
	})
}

// eventResultMsg shows each webhook's answer and selects the invocation the
// last one started, so esc from the answer lands on it.
func eventResultMsg(e eventEntry, out eventOutcome) resultMsg {
	var d doc
	failed := false
	msg := resultMsg{text: out.Summary}
	for i, r := range out.Results {
		code := fmt.Sprint(r.Status)
		to := r.Function
		if to == "" {
			to = r.Target
		}
		d.fields("Event", r.Event, "Sent to", to, "Answer", httpTone(code).Render(code), "Invocation", orDash(r.Invocation))
		d.section(fmt.Sprintf("Response %d", i+1), prettyJSON(r.Response))
		failed = failed || r.Status >= 400
		if r.Invocation != "" {
			msg.jump, msg.jumpFunction = r.Invocation, r.Function
		}
	}
	if len(out.Object) > 0 && string(out.Object) != "null" {
		d.section("What changed", prettyJSON(string(out.Object)))
	}
	if msg.jump != "" {
		d.section("", styleMuted.Render("esc: the last invocation is selected in Invocations"))
	}
	msg.failed = failed
	msg.showTitle, msg.showBody = e.provider.Provider+" "+e.action.Name, d.String()
	return msg
}

// eventForm is a compact form, one line per field, so a long one (a Persona
// case) fits: ←/→ steps through a field's choices, and typing is refused
// where only the choices are allowed. It scrolls to keep the focus in view.
type eventForm struct {
	entry  eventEntry
	fields []eventField
	inputs []textinput.Model
	// choice is the option a field shows (-1: typed, not chosen).
	choice []int
	area   *textarea.Model
	focus  int
	err    string
	width  int
	height int
}

func newEventForm(e eventEntry) *eventForm {
	f := &eventForm{entry: e, fields: e.action.Fields}
	for _, spec := range f.fields {
		in := textinput.New()
		in.Prompt = ""
		in.Placeholder = spec.Help
		in.PlaceholderStyle = styleMuted
		in.Cursor.SetMode(cursor.CursorStatic)
		in.SetValue(spec.Value)
		f.inputs = append(f.inputs, in)
		choice := -1
		for i, o := range spec.Options {
			if o.Value == spec.Value {
				choice = i
			}
		}
		f.choice = append(f.choice, choice)
		if spec.Multiline && f.area == nil {
			area := textarea.New()
			area.ShowLineNumbers = false
			area.Prompt = "│ "
			area.FocusedStyle.Prompt = styleAccent
			area.FocusedStyle.CursorLine = stylePlain
			area.Cursor.SetMode(cursor.CursorStatic)
			area.SetValue(spec.Value)
			f.area = &area
		}
	}
	f.focusOn(0)
	return f
}

func (f *eventForm) focusOn(i int) {
	if len(f.fields) == 0 {
		return
	}
	f.focus = (i + len(f.fields)) % len(f.fields)
	for j := range f.inputs {
		if j == f.focus && !f.fields[j].Multiline {
			f.inputs[j].Focus()
		} else {
			f.inputs[j].Blur()
		}
	}
	if f.area != nil {
		if f.fields[f.focus].Multiline {
			f.area.Focus()
		} else {
			f.area.Blur()
		}
	}
}

// values are the form's fields as /api/events/send takes them.
func (f *eventForm) values() map[string]string {
	out := map[string]string{}
	for i, spec := range f.fields {
		v := strings.TrimSpace(f.inputs[i].Value())
		if spec.Multiline && f.area != nil {
			v = strings.TrimSpace(f.area.Value())
		}
		if v != "" {
			out[spec.Name] = v
		}
	}
	return out
}

// check refuses what the server would, before anything is sent.
func (f *eventForm) check() error {
	for i, spec := range f.fields {
		v := strings.TrimSpace(f.inputs[i].Value())
		if !spec.Strict || spec.Multiline {
			continue
		}
		if len(spec.Options) == 0 {
			return fmt.Errorf("%s: %s", spec.Label, orDefaultText(spec.Help, "nothing to choose from"))
		}
		ok := false
		for _, o := range spec.Options {
			ok = ok || o.Value == v
		}
		if !ok {
			return fmt.Errorf("%s must be one of its choices (←/→)", spec.Label)
		}
	}
	return nil
}

func orDefaultText(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func (f *eventForm) update(m *Model, k tea.KeyMsg) (bool, tea.Cmd) {
	if len(f.fields) == 0 {
		switch k.String() {
		case "esc":
			return true, nil
		case "enter", "ctrl+s":
			return true, runEventCmd(m, f.entry, map[string]string{})
		}
		return false, nil
	}
	spec := f.fields[f.focus]
	switch k.String() {
	case "esc":
		return true, nil
	case "ctrl+s":
		return f.submit(m)
	case "enter":
		if !spec.Multiline {
			return f.submit(m)
		}
	case "tab", "down":
		if !spec.Multiline || k.String() == "tab" {
			f.focusOn(f.focus + 1)
			return false, nil
		}
	case "shift+tab", "up":
		if !spec.Multiline || k.String() == "shift+tab" {
			f.focusOn(f.focus - 1)
			return false, nil
		}
	case "left", "right":
		if len(spec.Options) > 0 {
			step := 1
			if k.String() == "left" {
				step = -1
			}
			n := len(spec.Options)
			c := f.choice[f.focus]
			if c < 0 && step < 0 {
				c = 0
			}
			c = ((c+step)%n + n) % n
			f.choice[f.focus] = c
			f.inputs[f.focus].SetValue(spec.Options[c].Value)
			f.inputs[f.focus].CursorEnd()
			return false, nil
		}
	}
	if spec.Multiline && f.area != nil {
		var cmd tea.Cmd
		*f.area, cmd = f.area.Update(k)
		return false, cmd
	}
	if spec.Strict {
		// Only the choices: typing would make a value the server refuses.
		return false, nil
	}
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(k)
	f.choice[f.focus] = -1
	for i, o := range spec.Options {
		if o.Value == f.inputs[f.focus].Value() {
			f.choice[f.focus] = i
		}
	}
	return false, cmd
}

func (f *eventForm) submit(m *Model) (bool, tea.Cmd) {
	if err := f.check(); err != nil {
		f.err = err.Error()
		return false, nil
	}
	return true, runEventCmd(m, f.entry, f.values())
}

func (f *eventForm) resize(width, height int) {
	f.width, f.height = width, height
	inner := boxWidth(width) - 4
	for i := range f.inputs {
		f.inputs[i].Width = max(inner-labelWidth-3, 10)
	}
	if f.area != nil {
		f.area.SetWidth(inner)
		f.area.SetHeight(max(min(height-12, 10), 3))
	}
}

const labelWidth = 22

func (f *eventForm) view() string {
	title := styleBold.Render(f.entry.provider.Provider+": "+f.entry.action.Label) + styleMuted.Render("  → "+orDash(f.entry.provider.Target))
	inner := boxWidth(f.width) - 4
	var lines []string
	focusLine := 0
	for i, spec := range f.fields {
		label := spec.Label
		if len(label) > labelWidth {
			label = label[:labelWidth-1] + "…"
		}
		label = fmt.Sprintf("%-*s", labelWidth, label)
		marker := "  "
		if i == f.focus {
			marker = styleAccent.Render("› ")
			label = styleAccent.Render(label)
			focusLine = len(lines)
		} else {
			label = styleMuted.Render(label)
		}
		value := f.inputs[i].View()
		if spec.Multiline {
			value = styleMuted.Render("(below)")
		} else if len(spec.Options) > 0 {
			value += styleMuted.Render(fmt.Sprintf("  ‹%d/%d›", f.choice[i]+1, len(spec.Options)))
			if f.choice[i] < 0 {
				value = f.inputs[i].View() + styleMuted.Render(fmt.Sprintf("  ‹%d choices›", len(spec.Options)))
			}
		}
		lines = append(lines, marker+label+" "+value)
		if i == f.focus {
			var note []string
			if c := f.choice[i]; c >= 0 && spec.Options[c].Label != "" && spec.Options[c].Label != spec.Options[c].Value {
				note = append(note, spec.Options[c].Label)
			}
			if spec.Help != "" && f.inputs[i].Value() != "" {
				note = append(note, spec.Help)
			}
			if len(note) > 0 {
				lines = append(lines, "  "+strings.Repeat(" ", labelWidth+1)+styleMuted.Render(truncateText(strings.Join(note, " · "), inner-labelWidth-3)))
			}
		}
	}
	// Scroll so the focused field stays in view.
	room := max(f.height-8, 4)
	if f.area != nil {
		room = max(room-f.area.Height()-2, 3)
	}
	if total := len(lines); total > room {
		start := min(max(focusLine-room/2, 0), total-room)
		end := start + room
		window := slices.Clone(lines[start:end])
		if start > 0 {
			window[0] = styleMuted.Render("  ↑ more")
		}
		if end < total {
			window[len(window)-1] = styleMuted.Render("  ↓ more")
		}
		lines = window
	}
	body := []string{title}
	if f.entry.action.Help != "" {
		body = append(body, styleMuted.Render(truncateText(f.entry.action.Help, inner)))
	}
	body = append(body, "")
	body = append(body, lines...)
	if f.area != nil {
		body = append(body, "", f.area.View())
	}
	if f.err != "" {
		body = append(body, "", styleErr.Render(f.err))
	}
	submitKey := "enter"
	if f.area != nil {
		submitKey = "ctrl+s"
	}
	body = append(body, "", keyHint(submitKey, "send", "↑/↓", "field", "←/→", "choice", "esc", "cancel"))
	return styleBox.Width(boxWidth(f.width)).Render(strings.Join(body, "\n"))
}

func truncateText(s string, n int) string {
	r := []rune(s)
	if n <= 1 || len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
