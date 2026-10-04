// Package tui is a terminal UI for a running localaws server. It shows what
// the web dashboard shows (invocations, functions, queues, schedules,
// captured messages, HubSpot, Stripe, replay and hooks) and drives the same
// actions, all through the server's JSON API under /_localaws/api.
package tui

import (
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Run shows the TUI for the localaws server at baseURL (for example
// http://127.0.0.1:4566) until the user quits. The server need not be up
// yet: the TUI says so and keeps retrying. dataDir is where this config keeps
// its state; a server keeping it elsewhere belongs to another checkout, and
// the TUI shows it but changes nothing there ("" skips the check).
func Run(baseURL, dataDir string) error {
	// The colours depend on the terminal's background, which lipgloss asks
	// the terminal for once. Ask before Bubble Tea reads the keyboard, or
	// the answer would arrive as keystrokes. (A terminal that never answers
	// makes this wait termenv's fixed 5 seconds; real terminals answer at once.)
	lipgloss.HasDarkBackground()
	c := newClient(baseURL)
	c.dataDir = dataDir
	_, err := tea.NewProgram(newModel(c), tea.WithAltScreen()).Run()
	return err
}
