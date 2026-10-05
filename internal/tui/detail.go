package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// detail is the scrollable view enter opens on a row.
type detail struct {
	seq   int
	title string
	// row is the item shown; the tab's item keys act on it, so they keep
	// working even when the list has moved on.
	row row
	// keys work only in this view (the HubSpot sync's), before the tab's.
	keys []action
	// load fetches the body again on every poll, so a running invocation
	// or a queue fills in live. It is nil for a body fixed when opened.
	load    func(*client) (string, error)
	body    string
	err     error
	loading bool
	vp      viewport.Model
}

func (d *detail) setBody(body string) {
	d.body = body
	d.vp.SetContent(wrap(body, d.vp.Width))
}

func (d *detail) resize(width, height int) {
	d.vp.Width, d.vp.Height = width, height
	d.vp.SetContent(wrap(d.body, width))
}

// wrap breaks lines wider than width, word by word where it can. Lines that
// fit are left alone so JSON indentation survives.
func wrap(text string, width int) string {
	text = strings.NewReplacer("\t", "    ", "\r", "").Replace(text)
	if width <= 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if ansi.StringWidth(l) > width {
			lines[i] = ansi.Wrap(l, width, "")
		}
	}
	return strings.Join(lines, "\n")
}

// doc builds a detail view's text from aligned fields and titled sections.
type doc struct{ b strings.Builder }

// fields writes key/value pairs; see fieldLines.
func (d *doc) fields(pairs ...string) {
	if text := fieldLines(pairs...); text != "" {
		d.b.WriteString(text + "\n")
	}
}

// section writes a heading and its body, "(none)" when the body is empty.
func (d *doc) section(title, body string) {
	if d.b.Len() > 0 {
		d.b.WriteString("\n")
	}
	d.b.WriteString(styleHeading.Render(title) + "\n")
	if strings.TrimSpace(body) == "" {
		body = styleMuted.Render("(none)")
	}
	d.b.WriteString(strings.TrimRight(body, "\n") + "\n")
}

func (d *doc) String() string { return strings.TrimRight(d.b.String(), "\n") }

// fieldLines lays out key/value pairs with the values aligned, skipping
// pairs whose value is empty.
func fieldLines(pairs ...string) string {
	width := 0
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			width = max(width, len(pairs[i]))
		}
	}
	var lines []string
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			continue
		}
		lines = append(lines, styleMuted.Render(pairs[i]+strings.Repeat(" ", width-len(pairs[i])))+"  "+pairs[i+1])
	}
	return strings.Join(lines, "\n")
}

// paint styles each line of text on its own: lipgloss pads every line of a
// multi-line block to the widest one, which wrap would then break again.
func paint(style lipgloss.Style, text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = style.Render(l)
	}
	return strings.Join(lines, "\n")
}
