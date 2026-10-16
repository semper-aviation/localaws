package tui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

func TestMain(m *testing.M) {
	// Plain text even when run in a terminal, so views compare as strings,
	// and no background query for the adaptive colours.
	lipgloss.SetColorProfile(termenv.Ascii)
	lipgloss.SetHasDarkBackground(true)
	os.Exit(m.Run())
}

// fakeServer stands in for localaws: it answers canned JSON by method and
// path, and records every request.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	routes   map[string]string
	failures map[string]int
	requests []request
}

type request struct {
	method, path, query, body string
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{failures: map[string]int{}, routes: map[string]string{
		"GET /_localaws/api/status":                                           statusJSON,
		"GET /_localaws/api/invocations":                                      invocationsJSON,
		"GET /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000001": invocationJSON,
		"GET /_localaws/api/outbox":                                           outboxJSON,
		"GET /_localaws/api/stripe/intents":                                   intentsJSON,
		"GET /_localaws/api/hubspot/objects":                                  `[]`,
		"GET /_localaws/api/scenarios":                                        `[]`,
		"GET /_localaws/api/scenarios/runs":                                   `[]`,
		"GET /_localaws/api/events":                                           eventsJSON,
		"GET /_localaws/api/fragment":                                         fragmentJSON,
		"GET /_localaws/api/increase":                                         increaseJSON,
		"GET /_localaws/api/traces":                                           tracesJSON,
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, request{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
	answer, ok := f.routes[r.Method+" "+r.URL.Path]
	failure := f.failures[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if failure != 0 {
		w.WriteHeader(failure)
	}
	switch {
	case ok:
		_, _ = io.WriteString(w, answer)
	case r.Method != http.MethodGet:
		_, _ = io.WriteString(w, `{}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	}
}

func (f *fakeServer) answer(route, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[route] = body
	delete(f.failures, route)
}

// fail answers route with an error status and body.
func (f *fakeServer) fail(route string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[route] = body
	f.failures[route] = status
}

// sent returns the requests made with method to path, oldest first.
func (f *fakeServer) sent(method, path string) []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []request
	for _, r := range f.requests {
		if r.method == method && r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// jsonEqual fails unless got and want are the same JSON value.
func jsonEqual(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("body %q is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want %q is not JSON: %v", want, err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Fatalf("body = %s, want %s", gb, wb)
	}
}

// start returns a model connected to f, sized and past its first poll.
func start(t *testing.T, f *fakeServer) *Model {
	t.Helper()
	m := newModel(newClient(f.URL))
	send(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	drive(t, m, m.Init())
	return m
}

// send feeds msg to the model, then everything its commands produce.
func send(t *testing.T, m *Model, msg tea.Msg) {
	t.Helper()
	_, cmd := m.Update(msg)
	drive(t, m, cmd)
}

// drive runs commands the way Bubble Tea would and feeds their messages
// back until the model goes quiet. Commands that take longer than a moment
// (the poll tick, the status line's expiry) are dropped, which is what
// stops this from polling forever.
func drive(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	queue := run(cmd)
	for i := 0; len(queue) > 0; i++ {
		if i > 500 {
			t.Fatal("the model never went quiet")
		}
		msg := queue[0]
		queue = queue[1:]
		_, next := m.Update(msg)
		queue = append(queue, run(next)...)
	}
}

// run runs cmd, and the commands of any batch it returns, collecting the
// messages that arrive within a moment.
func run(cmd tea.Cmd) []tea.Msg {
	deadline := time.After(200 * time.Millisecond)
	// Buffered so a command that answers after the deadline does not block.
	results := make(chan tea.Msg, 256)
	pending := 0
	start := func(c tea.Cmd) {
		if c != nil {
			pending++
			go func() { results <- c() }()
		}
	}
	start(cmd)
	var out []tea.Msg
	for pending > 0 {
		select {
		case msg := <-results:
			pending--
			switch msg := msg.(type) {
			case nil:
			case tea.BatchMsg:
				for _, c := range msg {
					start(c)
				}
			default:
				out = append(out, msg)
			}
		case <-deadline:
			return out
		}
	}
	return out
}

// press sends keys: names like "enter", "esc", "tab", or text typed as is.
func press(t *testing.T, m *Model, names ...string) {
	t.Helper()
	special := map[string]tea.KeyType{
		"enter": tea.KeyEnter, "esc": tea.KeyEsc, "tab": tea.KeyTab, "shift+tab": tea.KeyShiftTab,
		"left": tea.KeyLeft, "right": tea.KeyRight, "up": tea.KeyUp, "down": tea.KeyDown,
		"ctrl+s": tea.KeyCtrlS, "backspace": tea.KeyBackspace,
	}
	for _, name := range names {
		if k, ok := special[name]; ok {
			send(t, m, tea.KeyMsg{Type: k})
		} else {
			send(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(name)})
		}
	}
}

const statusJSON = `{
  "baseUrl": "http://127.0.0.1:4566",
  "postgres": "localhost:5432/goodwin",
  "dataDir": "/tmp/localaws",
  "functions": [
    {"name": "payment-update-notifications-sandbox", "stack": "PaymentStack", "handler": "dist/payment.handler",
     "timeoutSeconds": 30, "concurrency": 1, "disabled": false, "triggers": ["sqs goodwin-payment-processor-sandbox"]},
    {"name": "stripe-webhook-callback-sandbox", "stack": "WebhookStack", "handler": "dist/stripe.handler",
     "timeoutSeconds": 10, "concurrency": 1, "disabled": false,
     "functionUrl": "http://127.0.0.1:4566/lambda-url/stripe-webhook-callback-sandbox/", "triggers": ["function URL"]}
  ],
  "queues": [
    {"name": "goodwin-hubspot-book-trip-sandbox", "url": "http://127.0.0.1:4566/000000000000/goodwin-hubspot-book-trip-sandbox",
     "fifo": false, "visible": 3, "inFlight": 1, "delayed": 0,
     "deadLetterQueue": "goodwin-hubspot-book-trip-dlq-sandbox", "maxReceiveCount": 3, "visibilityTimeoutSeconds": 180},
    {"name": "goodwin-hubspot-book-trip-dlq-sandbox", "url": "http://127.0.0.1:4566/000000000000/goodwin-hubspot-book-trip-dlq-sandbox",
     "fifo": false, "visible": 2, "inFlight": 0, "delayed": 0, "visibilityTimeoutSeconds": 30},
    {"name": "goodwin-zapier-integration-delivery-sandbox.fifo", "url": "http://127.0.0.1:4566/000000000000/goodwin-zapier-integration-delivery-sandbox.fifo",
     "fifo": true, "visible": 0, "inFlight": 0, "delayed": 0, "visibilityTimeoutSeconds": 30}
  ],
  "rules": [
    {"name": "invoice-snapshot-schedule", "schedule": "cron(0 6 * * ? *)", "enabled": true,
     "nextRun": "2026-10-04T06:00:00Z", "targets": ["function invoice-snapshot-sandbox"]},
    {"name": "email-classifier-s3", "enabled": true, "nextRun": "0001-01-01T00:00:00Z", "targets": ["function email-classifier-sandbox"]}
  ],
  "buckets": ["goodwin-emails-sandbox"],
  "s3Root": "/tmp/localaws/s3",
  "outbox": {"mail": 1, "sms": 1},
  "hubspotTypes": {"deals": 1, "contacts": 3},
  "stripeIntents": 1,
  "hooks": [{"name": "zapier", "status": 200}],
  "replay": [{"var": "FLIGHTAWARE_API_URL", "upstream": "https://aeroapi.flightaware.com", "mode": "auto", "matchBody": true, "recordings": 4}],
  "components": ["invocations", "outbox", "sqs"],
  "webhooks": {"stripe": "stripe-webhook-callback-sandbox"},
  "egress": [{"host": "api.example.com", "decision": "block", "target": "unknown", "count": 2, "last": "2026-10-05T10:00:00Z", "method": "GET", "path": "/v1/things", "processes": ["yarn start"]}]
}`

const invocationsJSON = `[
  {"id": "5f1c2a9e-0000-4000-8000-000000000001", "function": "payment-update-notifications-sandbox",
   "source": "sqs goodwin-payment-processor-sandbox", "status": "error",
   "enqueued": "2026-10-03T09:00:00Z", "started": "2026-10-03T09:00:00.1Z", "durationMs": 1520,
   "errorType": "TypeError", "errorMessage": "Cannot read properties of undefined",
   "request": "{\"Records\":[]}", "response": "{\"errorType\":\"TypeError\"}", "logs": null},
  {"id": "5f1c2a9e-0000-4000-8000-000000000002", "function": "stripe-webhook-callback-sandbox",
   "source": "function URL", "status": "ok", "enqueued": "2026-10-03T08:59:00Z", "durationMs": 42,
   "request": "{}", "response": "{\"statusCode\":200}", "logs": null}
]`

const invocationJSON = `{"id": "5f1c2a9e-0000-4000-8000-000000000001", "function": "payment-update-notifications-sandbox",
  "source": "sqs goodwin-payment-processor-sandbox", "status": "error",
  "enqueued": "2026-10-03T09:00:00Z", "started": "2026-10-03T09:00:00.1Z", "durationMs": 1520,
  "errorType": "TypeError", "errorMessage": "Cannot read properties of undefined",
  "request": "{\"Records\":[{\"messageId\":\"m-1\"}]}", "response": "{\"errorType\":\"TypeError\"}",
  "logs": ["INFO hello from the handler", "ERROR it went wrong"]}`

const outboxJSON = `[
  {"id": "0a1b2c3d4e5f60718293a4", "kind": "mail", "at": "2026-10-03T09:01:00Z", "from": "ops@goodwin.test",
   "to": ["flyer@example.test"], "subject": "Your trip is booked", "meta": {"templateId": "d-123"}},
  {"id": "sms0001", "kind": "sms", "at": "2026-10-03T09:02:00Z", "from": "+15005550006",
   "to": ["+15555550100"], "subject": "Your code is 1234", "meta": {"sid": "SM0123456789", "accountSid": "AC1"}}
]`

const fragmentJSON = `{
  "invoices": [{"id": "QR-100001", "version": 2, "created": "2026-10-05T12:00:00.000Z", "tags": {"brokerage_id": "cmp1"},
    "lineItems": 3, "payments": 1, "payinsExpected": "100000", "payinsActual": "60000", "payoutsExpected": "90000",
    "payoutsActual": "0", "netActual": "60000", "parties": [{"externalId": "usr_client", "netRemaining": "40000"}]}],
  "transactions": [{"id": "transaction_1", "externalId": "sandbox_inbound_wire_transfer_1", "account": "flyer_sweep_usr_client",
    "amount": "60000", "unallocated": "0", "posted": "2026-10-05T12:01:00.000Z", "version": 1, "invoices": ["QR-100001"],
    "tags": {"payment_method": "Wire"}}],
  "accounts": [{"external_id": "flyer_sweep_usr_client"}]
}`

const tracesJSON = `{
  "stats": {"exports": 2, "rejected": 0},
  "kept": 1,
  "traces": [{"traceId": "2b23fc37b4c9e7e87431d61a1f62933f", "name": "GET /api/v1/users/me", "service": "goodwin-api", "start": "2026-10-16T13:55:11.674Z", "durationMs": 12.3, "spanCount": 3, "errors": 1, "httpStatus": 200, "root": true}]
}`

const increaseJSON = `{
  "accounts": [{"id": "sandbox_account_reserve", "name": "Goodwin Reserve", "currentBalance": 100000000, "availableBalance": 99000000, "accountNumbers": ["sandbox_account_number_r1"]}],
  "transfers": [{"id": "sandbox_inbound_wire_transfer_1", "type": "inbound_wire_transfer", "status": "accepted", "amount": 250000, "accountId": "sandbox_account_reserve", "createdAt": "2026-10-05T12:00:00Z", "counterparty": "ACME HOLDINGS LLC"}]
}`

const intentsJSON = `[
  {"id": "pi_123", "object": "payment_intent", "amount": 123456, "currency": "usd", "status": "requires_capture",
   "capture_method": "manual", "created": 1790000000, "metadata": {"trip": "T-1"}}
]`

// gotoTab switches to the tab named name, whatever its key.
func gotoTab(t *testing.T, m *Model, name string) {
	t.Helper()
	for i, tab := range m.tabs {
		if tab.view.name() == name {
			drive(t, m, m.switchTab(i))
			return
		}
	}
	t.Fatalf("no %s tab", name)
}
