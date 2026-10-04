package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/lipgloss"
)

// Each colour has a light- and a dark-background variant (the dashboard's
// palette), so the TUI reads on either kind of terminal. Text without a
// colour uses the terminal's own foreground.
var (
	colorMuted  = lipgloss.AdaptiveColor{Light: "#6B6B66", Dark: "#9C9B94"}
	colorLine   = lipgloss.AdaptiveColor{Light: "#D9D8D2", Dark: "#3A3A36"}
	colorAccent = lipgloss.AdaptiveColor{Light: "#2F5FD0", Dark: "#7AA2FF"}
	colorOK     = lipgloss.AdaptiveColor{Light: "#1F7A3D", Dark: "#5CC184"}
	colorErr    = lipgloss.AdaptiveColor{Light: "#B42318", Dark: "#FF7A6B"}
	colorWarn   = lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#E3B341"}
	colorSelect = lipgloss.AdaptiveColor{Light: "#E4E9F7", Dark: "#2A3042"}
)

var (
	stylePlain     = lipgloss.NewStyle()
	styleBold      = lipgloss.NewStyle().Bold(true)
	styleMuted     = lipgloss.NewStyle().Foreground(colorMuted)
	styleAccent    = lipgloss.NewStyle().Foreground(colorAccent)
	styleOK        = lipgloss.NewStyle().Foreground(colorOK)
	styleErr       = lipgloss.NewStyle().Foreground(colorErr)
	styleWarn      = lipgloss.NewStyle().Foreground(colorWarn)
	styleRule      = lipgloss.NewStyle().Foreground(colorLine)
	styleBrand     = lipgloss.NewStyle().Bold(true).Foreground(colorAccent)
	styleHeading   = lipgloss.NewStyle().Bold(true).Foreground(colorAccent)
	styleColumn    = lipgloss.NewStyle().Bold(true).Foreground(colorMuted)
	styleSelected  = lipgloss.NewStyle().Background(colorSelect)
	styleTab       = lipgloss.NewStyle().Foreground(colorMuted).Padding(0, 1)
	styleTabActive = lipgloss.NewStyle().Bold(true).Foreground(colorAccent).Underline(true).Padding(0, 1)
	styleBox       = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colorAccent).Padding(0, 1)
)

// helpModel is the key help with the palette above; bubbles' default
// greys are too faint on a dark background.
func helpModel() help.Model {
	h := help.New()
	h.Styles.ShortKey = styleAccent
	h.Styles.FullKey = styleAccent
	h.Styles.ShortDesc = styleMuted
	h.Styles.FullDesc = styleMuted
	h.Styles.ShortSeparator = styleRule
	h.Styles.FullSeparator = styleRule
	h.Styles.Ellipsis = styleMuted
	return h
}

// tone picks a cell's style from its text.
type tone func(cell string) lipgloss.Style

func mutedTone(string) lipgloss.Style { return styleMuted }

// invocationTone colours an invocation status: ok, error, or still going.
func invocationTone(cell string) lipgloss.Style {
	switch {
	case strings.HasPrefix(cell, "ok"):
		return styleOK
	case strings.HasPrefix(cell, "error"):
		return styleErr
	case strings.HasPrefix(cell, "running"), strings.HasPrefix(cell, "queued"):
		return styleWarn
	}
	return stylePlain
}

// httpTone colours an HTTP status code.
func httpTone(cell string) lipgloss.Style {
	switch {
	case strings.HasPrefix(cell, "2"):
		return styleOK
	case strings.HasPrefix(cell, "4"), strings.HasPrefix(cell, "5"):
		return styleErr
	}
	return styleWarn
}

// stripeTone colours a PaymentIntent status.
func stripeTone(cell string) lipgloss.Style {
	switch {
	case cell == "succeeded":
		return styleOK
	case cell == "canceled":
		return styleMuted
	case strings.HasPrefix(cell, "requires_"), cell == "processing":
		return styleWarn
	}
	return stylePlain
}

// yesNoTone shows "yes" in green and "no" muted.
func yesNoTone(cell string) lipgloss.Style {
	if cell == "yes" {
		return styleOK
	}
	return styleMuted
}
