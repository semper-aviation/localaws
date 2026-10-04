package tui

import (
	"net/http/httptest"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func mustShow(t *testing.T, m *Model, texts ...string) {
	t.Helper()
	view := m.View()
	for _, text := range texts {
		if !strings.Contains(view, text) {
			t.Fatalf("the view has no %q:\n%s", text, view)
		}
	}
}

func mustNotShow(t *testing.T, m *Model, text string) {
	t.Helper()
	if view := m.View(); strings.Contains(view, text) {
		t.Fatalf("the view has %q:\n%s", text, view)
	}
}

func TestFirstPollFillsHeaderAndInvocations(t *testing.T) {
	m := start(t, newFakeServer(t))
	mustShow(t, m, "● live", "2 functions", "3 queues (6 waiting)", "2 in outbox",
		"payment-update-notifications-sandbox", "error · TypeError", "1.5 s", "stripe-webhook-callback-sandbox", "42 ms")
}

func TestKeysSwitchTabs(t *testing.T) {
	m := start(t, newFakeServer(t))
	steps := []struct {
		key  string
		tab  string
		text string
	}{
		{"3", "Queues", "goodwin-hubspot-book-trip-dlq-sandbox"},
		{"tab", "Schedules", "cron(0 6 * * ? *)"},
		{"shift+tab", "Queues", "goodwin-zapier-integration-delivery-sandbox.fifo"},
		{"left", "Functions", "sqs goodwin-payment-processor-sandbox"},
		{"right", "Queues", "after 3"},
		{"9", "Hooks", "zapier"},
		{"tab", "Invocations", "TypeError"},
		{"shift+tab", "Hooks", "zapier"},
		{"8", "Replay", "aeroapi.flightaware.com"},
		{"7", "Stripe", "$1,234.56"},
	}
	for _, s := range steps {
		press(t, m, s.key)
		if got := m.current().view.name(); got != s.tab {
			t.Fatalf("after %s the tab is %s, want %s", s.key, got, s.tab)
		}
		mustShow(t, m, s.text)
	}
}

func TestEnterOpensDetailAndEscGoesBack(t *testing.T) {
	m := start(t, newFakeServer(t))
	press(t, m, "enter")
	if m.detail == nil {
		t.Fatal("enter opened no detail")
	}
	mustShow(t, m, "INFO hello from the handler", "TypeError: Cannot read properties of undefined", `"messageId": "m-1"`)
	press(t, m, "esc")
	if m.detail != nil {
		t.Fatal("esc left the detail open")
	}
	mustShow(t, m, "Duration", "stripe-webhook-callback-sandbox")
	mustNotShow(t, m, "hello from the handler")
}

func TestNavigationMovesTheSelection(t *testing.T) {
	m := start(t, newFakeServer(t))
	press(t, m, "3", "j")
	if r, _ := m.current().grid.selected(); r.id != "goodwin-hubspot-book-trip-dlq-sandbox" {
		t.Fatalf("j selected %q", r.id)
	}
	press(t, m, "G")
	if r, _ := m.current().grid.selected(); r.id != "goodwin-zapier-integration-delivery-sandbox.fifo" {
		t.Fatalf("G selected %q", r.id)
	}
	press(t, m, "g")
	if r, _ := m.current().grid.selected(); r.id != "goodwin-hubspot-book-trip-sandbox" {
		t.Fatalf("g selected %q", r.id)
	}
	mustShow(t, m, "1/3")
}

func TestSlashFiltersRows(t *testing.T) {
	m := start(t, newFakeServer(t))
	press(t, m, "3", "/", "fifo")
	if n := len(m.current().grid.rows); n != 1 {
		t.Fatalf("the filter left %d rows", n)
	}
	press(t, m, "enter")
	mustShow(t, m, "/fifo", "1/1 of 3")
	mustNotShow(t, m, "goodwin-hubspot-book-trip-dlq-sandbox")
	press(t, m, "esc")
	if n := len(m.current().grid.rows); n != 3 {
		t.Fatalf("esc left %d rows", n)
	}
}

func TestQuestionMarkTogglesTheTabsKeys(t *testing.T) {
	m := start(t, newFakeServer(t))
	press(t, m, "3")
	mustNotShow(t, m, "redrive DLQ")
	press(t, m, "?")
	mustShow(t, m, "purge", "redrive DLQ", "peek", "next tab")
	press(t, m, "?")
	mustNotShow(t, m, "redrive DLQ")
}

func TestUnreachableServerShowsHowToStartIt(t *testing.T) {
	closed := httptest.NewServer(nil)
	closed.Close()
	m := newModel(newClient(closed.URL))
	send(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	drive(t, m, m.Init())
	mustShow(t, m, "● unreachable", "Can't reach localaws at "+closed.URL, "localaws serve", "Retrying")
}

func TestServerGoingAwayIsShownAndRecovers(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	f.fail("GET /_localaws/api/status", 500, `{"error": "boom"}`)
	drive(t, m, m.refresh())
	mustShow(t, m, "● unreachable", "boom")
	f.answer("GET /_localaws/api/status", statusJSON)
	drive(t, m, m.refresh())
	mustShow(t, m, "● live", "payment-update-notifications-sandbox")
}

func TestResizeFitsTheTable(t *testing.T) {
	m := start(t, newFakeServer(t))
	send(t, m, tea.WindowSizeMsg{Width: 60, Height: 12})
	lines := strings.Split(m.View(), "\n")
	if len(lines) != 12 {
		t.Errorf("the view is %d lines for a 12-line terminal", len(lines))
	}
	for _, l := range lines {
		if w := len([]rune(l)); w > 60 {
			t.Errorf("a %d-wide line in a 60-wide terminal: %q", w, l)
		}
	}
	mustShow(t, m, "…")
}
