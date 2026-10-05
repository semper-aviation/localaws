package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// View draws the screen: header, tab bar, caption, body, status line, keys.
func (m *Model) View() string {
	return strings.Join([]string{
		m.headerView(),
		m.tabBar(),
		styleRule.Render(strings.Repeat("─", m.width)),
		m.captionView(),
		m.bodyView(),
		m.flashView(),
		m.helpView(),
	}, "\n")
}

func (m *Model) headerView() string {
	parts := []string{styleBrand.Render("localaws"), styleMuted.Render(m.client.base)}
	switch {
	case m.statusErr != nil:
		parts = append(parts, styleErr.Render("● unreachable"))
	case m.status == nil:
		parts = append(parts, styleMuted.Render("● connecting"))
	case m.client.foreign(m.status):
		parts = append(parts, styleErr.Render("● another checkout's server (state in "+m.status.DataDir+"): read-only"))
	default:
		parts = append(parts, styleOK.Render("● live"), styleMuted.Render(counts(m.status)))
	}
	return ansi.Truncate(strings.Join(parts, "  "), m.width, "…")
}

func counts(st *serverStatus) string {
	waiting, outbox := 0, 0
	for _, q := range st.Queues {
		waiting += q.Visible + q.InFlight + q.Delayed
	}
	for _, n := range st.Outbox {
		outbox += n
	}
	parts := []string{
		plural(len(st.Functions), "function"),
		fmt.Sprintf("%s (%d waiting)", plural(len(st.Queues), "queue"), waiting),
		fmt.Sprintf("%d in outbox", outbox),
	}
	if st.Postgres == "" {
		parts = append(parts, "postgres bridge off")
	}
	return strings.Join(parts, " · ")
}

func (m *Model) tabBar() string {
	labels := make([]string, len(m.tabs))
	for i, t := range m.tabs {
		label := t.view.name()
		if i < 10 {
			label = fmt.Sprintf("%d %s", (i+1)%10, label) // the tenth tab is 0
		}
		if i == m.active {
			labels[i] = styleTabActive.Render(label)
		} else {
			labels[i] = styleTab.Render(label)
		}
	}
	// On a narrow terminal the bar starts late enough to show the active tab.
	first := 0
	for first < m.active && ansi.StringWidth("‹"+strings.Join(labels[first:m.active+1], "")) > m.width {
		first++
	}
	bar := strings.Join(labels[first:], "")
	if first > 0 {
		bar = styleMuted.Render("‹") + bar
	}
	return ansi.Truncate(bar, m.width, "…")
}

// captionView is the line above the body: what the body shows and where.
func (m *Model) captionView() string {
	var left, right string
	t := m.current()
	switch {
	case m.detail != nil:
		left = styleMuted.Render("esc ‹ ") + styleBold.Render(m.detail.title)
		if m.detail.err != nil {
			left += "  " + styleErr.Render(m.detail.err.Error())
		}
		if m.detail.vp.TotalLineCount() > m.detail.vp.Height {
			right = fmt.Sprintf("%d%%", int(m.detail.vp.ScrollPercent()*100))
		}
	default:
		var parts []string
		if c, ok := t.view.(captionTab); ok {
			if text := c.caption(m.status); text != "" {
				parts = append(parts, text)
			}
		}
		if m.filtering {
			parts = append(parts, m.filterInput.View())
		} else if t.grid.filter != "" {
			parts = append(parts, styleAccent.Render("/"+t.grid.filter))
		}
		if t.err != nil && m.statusErr == nil {
			parts = append(parts, styleErr.Render(t.err.Error()))
		}
		left = strings.Join(parts, styleMuted.Render("  ·  "))
		if n := len(t.grid.rows); n > 0 {
			right = fmt.Sprintf("%d/%d", t.grid.cursor+1, n)
			if len(t.grid.all) != n {
				right += fmt.Sprintf(" of %d", len(t.grid.all))
			}
		}
	}
	right = styleMuted.Render(right)
	gap := m.width - ansi.StringWidth(left) - ansi.StringWidth(right) - 2
	if gap < 1 {
		return " " + ansi.Truncate(left, m.width-1, "…")
	}
	return " " + left + strings.Repeat(" ", gap) + right
}

// bodyView fills exactly bodyHeight lines.
func (m *Model) bodyView() string {
	var body string
	switch {
	case m.modal != nil:
		body = m.modal.view()
	case m.detail != nil:
		body = m.detail.vp.View()
	case m.statusErr != nil:
		body = m.unreachableView()
	case m.status == nil:
		body = styleMuted.Render("  connecting to " + m.client.base + "…")
	default:
		t := m.current()
		body = t.grid.view(m.width)
		if len(t.grid.rows) == 0 {
			text := t.view.empty()
			if t.grid.filter != "" {
				text = "Nothing matches /" + t.grid.filter + "."
			}
			body += "\n\n  " + styleMuted.Render(text)
		}
	}
	lines := strings.Split(body, "\n")
	if len(lines) > m.bodyHeight {
		lines = lines[:m.bodyHeight]
	}
	for len(lines) < m.bodyHeight {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (m *Model) unreachableView() string {
	return strings.Join([]string{
		"",
		"  " + styleErr.Render("Can't reach localaws at "+m.client.base),
		"  " + styleMuted.Render(m.statusErr.Error()),
		"",
		"  Start it with " + styleAccent.Render("localaws serve") + ". Retrying every second…",
	}, "\n")
}

func (m *Model) flashView() string {
	if m.flash == "" {
		return ""
	}
	style := stylePlain
	if m.flashErr {
		style = styleErr
	}
	return " " + ansi.Truncate(style.Render(strings.ReplaceAll(m.flash, "\n", " ")), m.width-1, "…")
}
