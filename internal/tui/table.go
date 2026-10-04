package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// column is one table column. A fixed column is width cells wide; a flex
// column starts at width and takes a share of the spare room in proportion
// to flex.
type column struct {
	title string
	width int
	flex  int
	right bool
	tone  tone
}

// row is one table row. id keeps the selection on the same item when the
// rows refresh; item is the API value behind the row, for actions.
type row struct {
	id    string
	cells []string
	item  any
}

const (
	markerWidth = 2 // "› " before the selected row
	columnGap   = 2
)

// table is a scrolling, filterable list of rows with a cursor. It is drawn
// here rather than with bubbles/table because that one cannot colour a
// single cell: it truncates cells counting escape codes as text, and a
// coloured cell's reset cuts its selected-row highlight short.
type table struct {
	cols   []column
	all    []row
	rows   []row // all, narrowed by filter
	filter string
	cursor int
	offset int
	height int // rows shown below the header
	// pending is a row to select as soon as it arrives (an invocation the
	// user jumped to before the list caught up).
	pending string
}

// setRows replaces the rows, keeping the selection on the same item.
func (t *table) setRows(rows []row) {
	keep, _ := t.selected()
	t.all = rows
	t.narrow()
	if t.pending != "" && t.selectID(t.pending) {
		t.pending = ""
		return
	}
	if keep.id != "" {
		t.selectID(keep.id)
	}
}

// setFilter shows only rows containing text (case-insensitive).
func (t *table) setFilter(text string) {
	keep, _ := t.selected()
	t.filter = text
	t.narrow()
	if keep.id != "" {
		t.selectID(keep.id)
	}
}

func (t *table) narrow() {
	if t.filter == "" {
		t.rows = t.all
	} else {
		needle := strings.ToLower(t.filter)
		t.rows = nil
		for _, r := range t.all {
			if strings.Contains(strings.ToLower(strings.Join(r.cells, " ")), needle) {
				t.rows = append(t.rows, r)
			}
		}
	}
	t.clamp()
}

func (t *table) selected() (row, bool) {
	if t.cursor < 0 || t.cursor >= len(t.rows) {
		return row{}, false
	}
	return t.rows[t.cursor], true
}

func (t *table) selectID(id string) bool {
	for i, r := range t.rows {
		if r.id == id {
			t.cursor = i
			t.clamp()
			return true
		}
	}
	return false
}

func (t *table) move(n int) {
	t.cursor += n
	t.clamp()
}

func (t *table) top() { t.move(-len(t.rows)) }

func (t *table) bottom() { t.move(len(t.rows)) }

func (t *table) setHeight(h int) {
	t.height = max(h, 1)
	t.clamp()
}

// clamp keeps the cursor on a row and the cursor's row on screen, without
// leaving blank lines below the last row when the list shrinks.
func (t *table) clamp() {
	t.cursor = max(min(t.cursor, len(t.rows)-1), 0)
	if t.cursor < t.offset {
		t.offset = t.cursor
	}
	if t.cursor >= t.offset+t.height {
		t.offset = t.cursor - t.height + 1
	}
	t.offset = max(min(t.offset, len(t.rows)-t.height), 0)
}

func (t *table) view(width int) string {
	widths := layout(t.cols, width-markerWidth)
	lines := make([]string, 0, t.height+1)
	header := strings.Repeat(" ", markerWidth)
	for i, c := range t.cols {
		if i > 0 {
			header += strings.Repeat(" ", columnGap)
		}
		header += styleColumn.Render(fit(c.title, widths[i], c.right))
	}
	lines = append(lines, ansi.Truncate(header, width, ""))
	for i := t.offset; i < len(t.rows) && i < t.offset+t.height; i++ {
		lines = append(lines, ansi.Truncate(t.line(t.rows[i], widths, i == t.cursor), width, ""))
	}
	return strings.Join(lines, "\n")
}

func (t *table) line(r row, widths []int, selected bool) string {
	var b strings.Builder
	gap := strings.Repeat(" ", columnGap)
	if selected {
		b.WriteString(styleAccent.Render("› "))
		gap = styleSelected.Render(gap)
	} else {
		b.WriteString(strings.Repeat(" ", markerWidth))
	}
	for i, c := range t.cols {
		if i > 0 {
			b.WriteString(gap)
		}
		text := ""
		if i < len(r.cells) {
			text = r.cells[i]
		}
		style := stylePlain
		if c.tone != nil {
			style = c.tone(text)
		}
		if selected {
			style = style.Inherit(styleSelected)
		}
		b.WriteString(style.Render(fit(text, widths[i], c.right)))
	}
	return b.String()
}

// layout gives each column its width within total, sharing what the fixed
// widths leave among the flex columns.
func layout(cols []column, total int) []int {
	widths := make([]int, len(cols))
	spare := total - columnGap*(len(cols)-1)
	flex, last := 0, -1
	for i, c := range cols {
		widths[i] = c.width
		spare -= c.width
		if c.flex > 0 {
			flex += c.flex
			last = i
		}
	}
	if spare <= 0 || flex == 0 {
		return widths
	}
	given := 0
	for i, c := range cols {
		share := spare * c.flex / flex
		widths[i] += share
		given += share
	}
	widths[last] += spare - given
	return widths
}

// fit makes text exactly width cells wide on one line: control characters
// become spaces and anything too long ends in "…".
func fit(text string, width int, right bool) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	if ansi.StringWidth(text) > width {
		text = ansi.Truncate(text, width, "…")
	}
	pad := strings.Repeat(" ", max(width-ansi.StringWidth(text), 0))
	if right {
		return pad + text
	}
	return text + pad
}
