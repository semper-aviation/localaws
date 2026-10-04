package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// modal is a dialog that has the keyboard until it closes.
type modal interface {
	// update handles a key; done closes the dialog unless it opened
	// another one in its place.
	update(m *Model, k tea.KeyMsg) (done bool, cmd tea.Cmd)
	resize(width, height int)
	view() string
}

// boxWidth is how wide a dialog is drawn in a terminal width wide.
func boxWidth(width int) int { return max(min(width-2, 100), 20) }

// keyHint renders "key description" pairs for a dialog's last line.
func keyHint(pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, styleAccent.Render(pairs[i])+" "+styleMuted.Render(pairs[i+1]))
	}
	return strings.Join(parts, styleRule.Render(" • "))
}

// confirm asks a yes/no question before a destructive action.
type confirm struct {
	prompt string
	yes    func(m *Model) tea.Cmd
	width  int
}

func (c *confirm) update(m *Model, k tea.KeyMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "y", "Y":
		return true, c.yes(m)
	case "n", "N", "esc":
		return true, nil
	}
	return false, nil
}

func (c *confirm) resize(width, _ int) { c.width = width }

func (c *confirm) view() string {
	return styleBox.Width(boxWidth(c.width)).Render(c.prompt + "\n\n" + keyHint("y", "yes", "n/esc", "no"))
}

// picker chooses one of a few options.
type picker struct {
	title   string
	options []string
	cursor  int
	choose  func(m *Model, option string) tea.Cmd
	width   int
}

func (p *picker) update(m *Model, k tea.KeyMsg) (bool, tea.Cmd) {
	switch {
	case key.Matches(k, keys.up):
		p.cursor = max(p.cursor-1, 0)
	case key.Matches(k, keys.down):
		p.cursor = min(p.cursor+1, len(p.options)-1)
	case key.Matches(k, keys.open):
		return true, p.choose(m, p.options[p.cursor])
	case key.Matches(k, keys.back):
		return true, nil
	}
	return false, nil
}

func (p *picker) resize(width, _ int) { p.width = width }

func (p *picker) view() string {
	lines := []string{styleBold.Render(p.title), ""}
	for i, o := range p.options {
		if i == p.cursor {
			lines = append(lines, styleAccent.Render("› ")+styleSelected.Render(o))
		} else {
			lines = append(lines, "  "+o)
		}
	}
	lines = append(lines, "", keyHint("↑/↓", "choose", "enter", "select", "esc", "cancel"))
	return styleBox.Width(boxWidth(p.width)).Render(strings.Join(lines, "\n"))
}

// form is a dialog of labelled one-line inputs and, optionally, a
// multi-line editor below them for a JSON event or a message body.
type form struct {
	title     string
	verb      string // what submitting does, for the key hint
	labels    []string
	inputs    []textinput.Model
	areaLabel string
	area      *textarea.Model
	focus     int // an index into inputs; len(inputs) is the editor
	err       string
	submit    func(m *Model, f *form) (tea.Cmd, error)
	width     int
}

func newForm(title, verb string, submit func(m *Model, f *form) (tea.Cmd, error)) *form {
	return &form{title: title, verb: verb, submit: submit}
}

// field adds a one-line input.
func (f *form) field(label, value, placeholder string) *form {
	in := textinput.New()
	in.Prompt = "› "
	in.PromptStyle = styleAccent
	in.Placeholder = placeholder
	in.PlaceholderStyle = styleMuted
	// A steady cursor: blinking would need the cursor's ticks routed here.
	in.Cursor.SetMode(cursor.CursorStatic)
	in.SetValue(value)
	f.labels = append(f.labels, label)
	f.inputs = append(f.inputs, in)
	f.focusOn(0)
	return f
}

// editor adds the multi-line editor and puts the cursor in it.
func (f *form) editor(label, value string) *form {
	area := textarea.New()
	area.ShowLineNumbers = false
	area.Prompt = "│ "
	area.FocusedStyle.Prompt = styleAccent
	area.FocusedStyle.CursorLine = stylePlain
	area.Cursor.SetMode(cursor.CursorStatic)
	area.SetValue(value)
	f.areaLabel, f.area = label, &area
	f.focusOn(len(f.inputs))
	return f
}

// value is input i's text, trimmed ("" for an input the form lacks).
func (f *form) value(i int) string {
	if i >= len(f.inputs) {
		return ""
	}
	return strings.TrimSpace(f.inputs[i].Value())
}

// text is the editor's text.
func (f *form) text() string { return f.area.Value() }

func (f *form) fieldCount() int {
	if f.area != nil {
		return len(f.inputs) + 1
	}
	return len(f.inputs)
}

func (f *form) focusOn(i int) {
	f.focus = i
	for j := range f.inputs {
		if j == i {
			f.inputs[j].Focus()
		} else {
			f.inputs[j].Blur()
		}
	}
	if f.area != nil {
		if i == len(f.inputs) {
			f.area.Focus()
		} else {
			f.area.Blur()
		}
	}
}

func (f *form) update(m *Model, k tea.KeyMsg) (bool, tea.Cmd) {
	switch k.String() {
	case "esc":
		return true, nil
	case "ctrl+s":
		return f.trySubmit(m)
	case "enter":
		// In the editor enter is a newline; ctrl+s submits from anywhere.
		if f.focus < len(f.inputs) || f.area == nil {
			return f.trySubmit(m)
		}
	}
	if f.fieldCount() == 0 {
		// Nothing to type into or move between.
		return false, nil
	}
	switch k.String() {
	case "tab":
		f.focusOn((f.focus + 1) % f.fieldCount())
		return false, nil
	case "shift+tab":
		f.focusOn((f.focus + f.fieldCount() - 1) % f.fieldCount())
		return false, nil
	}
	var cmd tea.Cmd
	if f.focus < len(f.inputs) {
		f.inputs[f.focus], cmd = f.inputs[f.focus].Update(k)
	} else {
		*f.area, cmd = f.area.Update(k)
	}
	return false, cmd
}

func (f *form) trySubmit(m *Model) (bool, tea.Cmd) {
	cmd, err := f.submit(m, f)
	if err != nil {
		f.err = err.Error()
		return false, nil
	}
	return true, cmd
}

func (f *form) resize(width, height int) {
	f.width = width
	inner := boxWidth(width) - 4 // border and padding
	for i := range f.inputs {
		f.inputs[i].Width = inner - 3
	}
	if f.area != nil {
		f.area.SetWidth(inner)
		// Everything else in the box: border, title, the inputs (three
		// lines each), the editor's label, an error, the key hint.
		f.area.SetHeight(max(min(height-9-3*len(f.inputs), 16), 3))
	}
}

func (f *form) view() string {
	lines := []string{styleBold.Render(f.title)}
	label := func(i int, text string) string {
		if i == f.focus {
			return styleAccent.Render(text)
		}
		return styleMuted.Render(text)
	}
	for i, in := range f.inputs {
		lines = append(lines, "", label(i, f.labels[i]), in.View())
	}
	if f.area != nil {
		lines = append(lines, "", label(len(f.inputs), f.areaLabel), f.area.View())
	}
	if f.err != "" {
		lines = append(lines, "", styleErr.Render(f.err))
	}
	submitKey := "enter"
	if f.area != nil {
		submitKey = "ctrl+s"
	}
	hints := []string{submitKey, f.verb}
	if f.fieldCount() > 1 {
		hints = append(hints, "tab", "next field")
	}
	lines = append(lines, "", keyHint(append(hints, "esc", "cancel")...))
	return styleBox.Width(boxWidth(f.width)).Render(strings.Join(lines, "\n"))
}
