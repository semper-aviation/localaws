package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

const secondInvocation = `{"id": "5f1c2a9e-0000-4000-8000-000000000002", "function": "stripe-webhook-callback-sandbox",
  "status": "ok", "durationMs": 42, "request": "{}", "logs": ["INFO the second one"]}`

func onePost(t *testing.T, f *fakeServer, path, want string) {
	t.Helper()
	posts := f.sent("POST", path)
	if len(posts) != 1 {
		t.Fatalf("%d POSTs to %s, want 1", len(posts), path)
	}
	jsonEqual(t, posts[0].body, want)
}

func noPost(t *testing.T, f *fakeServer, path string) {
	t.Helper()
	if n := len(f.sent("POST", path)); n != 0 {
		t.Fatalf("%d POSTs to %s, want none", n, path)
	}
}

func TestPurgeAsksFirstThenPostsTheQueue(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "3", "j", "x")
	mustShow(t, m, "Purge every message in goodwin-hubspot-book-trip-dlq-sandbox?")
	noPost(t, f, "/_localaws/api/sqs/purge")

	press(t, m, "y")
	onePost(t, f, "/_localaws/api/sqs/purge", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
	mustShow(t, m, "purged goodwin-hubspot-book-trip-dlq-sandbox")
}

func TestPurgeCanBeCancelled(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "3", "x", "n")
	noPost(t, f, "/_localaws/api/sqs/purge")
	mustNotShow(t, m, "Purge every message")
}

func TestRedriveOnlyFromADeadLetterQueue(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/sqs/redrive", `{"moved": 2, "to": "goodwin-hubspot-book-trip-sandbox"}`)
	m := start(t, f)
	press(t, m, "3", "d")
	mustShow(t, m, "goodwin-hubspot-book-trip-sandbox is not a dead-letter queue")
	noPost(t, f, "/_localaws/api/sqs/redrive")

	press(t, m, "j", "d")
	onePost(t, f, "/_localaws/api/sqs/redrive", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
	mustShow(t, m, "moved 2 messages to goodwin-hubspot-book-trip-sandbox")
}

func TestSendToAFIFOQueueFillsGroupAndDedupIDs(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/sqs/send", `{"messageId": "msg-1"}`)
	m := start(t, f)
	press(t, m, "3", "G", "s")
	mustShow(t, m, "Message group ID", "Deduplication ID", "ctrl+s send")
	press(t, m, "ctrl+s")
	posts := f.sent("POST", "/_localaws/api/sqs/send")
	if len(posts) != 1 || !strings.Contains(posts[0].body, `"groupId":"localaws"`) || !strings.Contains(posts[0].body, `"dedupId":"`) ||
		!strings.Contains(posts[0].body, `"body":"{}"`) {
		t.Fatalf("posts = %+v", posts)
	}
	mustShow(t, m, "sent msg-1 to goodwin-zapier-integration-delivery-sandbox.fifo")
}

func TestInvokeSendsTheEditedEventAndOpensTheInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/invoke", `{"requestId": "77777777-0000-4000-8000-000000000009", "failed": false}`)
	f.answer("GET /_localaws/api/invocations/77777777-0000-4000-8000-000000000009", `{"id": "77777777-0000-4000-8000-000000000009",
		"function": "payment-update-notifications-sandbox", "status": "ok", "request": "{\"hello\":\"world\"}", "logs": ["INFO invoked by hand"]}`)
	m := start(t, f)
	press(t, m, "2", "i")
	mustShow(t, m, "Invoke payment-update-notifications-sandbox", "ctrl+s invoke")

	press(t, m, "backspace", "backspace", `{"hello":"world"}`, "ctrl+s")
	onePost(t, f, "/_localaws/api/invoke", `{"function": "payment-update-notifications-sandbox", "payload": {"hello": "world"}, "async": false}`)
	if m.current().view.name() != "Invocations" || m.detail == nil {
		t.Fatalf("after invoking, tab %s with detail %v", m.current().view.name(), m.detail)
	}
	mustShow(t, m, "INFO invoked by hand", `"hello": "world"`, "invoked payment-update-notifications-sandbox (ok)")
}

func TestInvokeRejectsAnEventThatIsNotJSON(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "2", "i", "backspace", "x", "ctrl+s")
	mustShow(t, m, "the event is not valid JSON")
	noPost(t, f, "/_localaws/api/invoke")
	press(t, m, "esc")
	mustNotShow(t, m, "Invoke payment-update-notifications-sandbox")
}

func TestReplayRunsTheEventAgainAndJumpsToTheNewInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000001/replay",
		`{"requestId": "5f1c2a9e-0000-4000-8000-000000000002", "failed": false}`)
	f.answer("GET /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000002", secondInvocation)
	m := start(t, f)
	press(t, m, "R")
	mustShow(t, m, "replayed 5f1c2a9e as 5f1c2a9e-0000-4000-8000-000000000002 (ok)", "INFO the second one")
	press(t, m, "esc")
	if r, _ := m.current().grid.selected(); r.id != "5f1c2a9e-0000-4000-8000-000000000002" {
		t.Fatalf("selected %q after the jump", r.id)
	}
}

func TestFunctionFilterCyclesThroughTheListedFunctions(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	lastQuery := func() string {
		gets := f.sent("GET", "/_localaws/api/invocations")
		return gets[len(gets)-1].query
	}
	press(t, m, "f")
	if q := lastQuery(); q != "function=payment-update-notifications-sandbox&limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "function payment-update-notifications-sandbox")
	press(t, m, "f")
	if q := lastQuery(); q != "function=stripe-webhook-callback-sandbox&limit=200" {
		t.Fatalf("query = %q", q)
	}
	press(t, m, "f")
	if q := lastQuery(); q != "limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "all functions")
}

func TestRunNowFiresTheSchedulesFunctionAndOpensTheInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/schedules/run", `{"requestIds": ["5f1c2a9e-0000-4000-8000-000000000002"]}`)
	f.answer("GET /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000002", secondInvocation)
	m := start(t, f)
	press(t, m, "4", "j", "x")
	mustShow(t, m, "email-classifier-s3 is an event-pattern rule")
	noPost(t, f, "/_localaws/api/schedules/run")

	press(t, m, "k", "enter")
	onePost(t, f, "/_localaws/api/schedules/run", `{"function": "invoice-snapshot-sandbox"}`)
	if m.current().view.name() != "Invocations" {
		t.Fatalf("tab %s after run now", m.current().view.name())
	}
	mustShow(t, m, "INFO the second one", "ran invoice-snapshot-sandbox: 1 invocation")
}

func TestStripeWebhookDefaultsTheEventFromTheStatus(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/webhooks/send", `{"function": "stripe-webhook-callback-sandbox", "status": 200,
		"response": "{\"received\":true}", "event": "payment_intent.amount_capturable_updated"}`)
	m := start(t, f)
	press(t, m, "7", "w")
	mustShow(t, m, "payment_intent.amount_capturable_updated")
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/webhooks/send",
		`{"provider": "stripe", "event": "payment_intent.amount_capturable_updated", "ref": "pi_123"}`)
	if m.detail == nil {
		t.Fatal("the webhook's answer is not shown")
	}
	mustShow(t, m, `"received": true`, "stripe payment_intent.amount_capturable_updated → 200")
}

func TestWebhookKeyFollowsTheConfiguredWebhookFunctions(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "2", "w")
	mustShow(t, m, "payment-update-notifications-sandbox does not receive any provider's webhooks")

	press(t, m, "j", "w")
	mustShow(t, m, "Send a signed stripe webhook")
}

func TestSMSStatusCallbackReportsOnTheSelectedSMS(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/webhooks/send", `{"function": "twilio-webhook-callback-sandbox", "status": 200, "response": "", "event": "delivered"}`)
	m := start(t, f)
	press(t, m, "5", "t")
	mustShow(t, m, "t reports on an SMS; this is mail")

	press(t, m, "down", "t", "enter")
	onePost(t, f, "/_localaws/api/webhooks/send", `{"provider": "twilio", "event": "delivered", "ref": "SM0123456789"}`)
}

func TestKindKeyRefetchesTheOutbox(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "5", "k")
	gets := f.sent("GET", "/_localaws/api/outbox")
	if q := gets[len(gets)-1].query; q != "kind=mail&limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "mail (1)")
	press(t, m, "?")
	mustShow(t, m, "k next kind")
	mustNotShow(t, m, "↑/k")
}

func TestReplayModeKeySetsTheNextMode(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "8", "m")
	onePost(t, f, "/_localaws/api/replay/mode", `{"var": "FLIGHTAWARE_API_URL", "mode": "replay"}`)
}

func TestHookStatusMustBeAnHTTPStatus(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "9", "s", "abc", "enter")
	mustShow(t, m, "a status is a number from 100 to 599")
	noPost(t, f, "/_localaws/api/hooks/respond")

	press(t, m, "backspace", "backspace", "backspace", "503", "enter")
	onePost(t, f, "/_localaws/api/hooks/respond", `{"name": "zapier", "status": 503}`)
	mustShow(t, m, "zapier now answers 503")
}

func TestResetPicksAComponentAndConfirms(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "X")
	mustShow(t, m, "Reset which component?", "all", "invocations", "sqs")
	press(t, m, "j", "enter")
	mustShow(t, m, "Reset invocations?")
	noPost(t, f, "/_localaws/api/reset")
	press(t, m, "y")
	onePost(t, f, "/_localaws/api/reset", `{"component": "invocations"}`)
}

func TestAWebhookFormWithoutFieldsIsSafe(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	// A provider the TUI has no fields for: every key a form handles.
	m.openModal(webhookForm("acme"))
	press(t, m, "tab", "shift+tab", "x", "backspace", "ctrl+s")
	m.openModal(webhookForm("acme"))
	press(t, m, "enter")
	if n := len(f.sent("POST", "/_localaws/api/webhooks/send")); n != 2 {
		t.Fatalf("%d webhooks sent, want 2", n)
	}
}

func TestWebhookKeyDoesNotOfferAProviderItCannotSend(t *testing.T) {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/status", strings.Replace(statusJSON,
		`"webhooks": {"stripe": "stripe-webhook-callback-sandbox"}`, `"webhooks": {"acme": "stripe-webhook-callback-sandbox"}`, 1))
	m := start(t, f)
	press(t, m, "2", "j", "w")
	mustShow(t, m, "the TUI cannot send acme webhooks")
	if m.modal != nil {
		t.Fatal("a form opened for acme")
	}
}

func TestAnotherCheckoutsServerIsReadOnly(t *testing.T) {
	f := newFakeServer(t)
	c := newClient(f.URL)
	c.dataDir = "/this/checkout/.data" // the fake server's state is in /tmp/localaws
	m := newModel(c)
	send(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	drive(t, m, m.Init())
	mustShow(t, m, "another checkout's server (state in /tmp/localaws): read-only", "payment-update-notifications-sandbox")

	press(t, m, "3", "j", "x", "y")
	noPost(t, f, "/_localaws/api/sqs/purge")
	mustShow(t, m, "it belongs to another checkout")

	c.dataDir = "/tmp/localaws"
	press(t, m, "x", "y")
	onePost(t, f, "/_localaws/api/sqs/purge", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
}
