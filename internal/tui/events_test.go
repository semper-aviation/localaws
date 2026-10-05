package tui

import (
	"strings"
	"testing"
)

const eventsJSON = `[
  {"provider": "stripe", "target": "stripe-webhook-callback-sandbox", "actions": [
    {"name": "refund", "label": "Refund (from the Dashboard)", "help": "charge.refunded, refund.created…", "fields": [
      {"name": "intent", "label": "PaymentIntent", "value": "pi_123", "strict": true,
       "options": [{"value": "pi_123", "label": "pi_123 · 1234.56 USD · succeeded"}, {"value": "pi_456", "label": "pi_456 · 10.00 USD · succeeded"}]},
      {"name": "amount", "label": "Amount (cents)", "help": "Empty refunds everything not yet refunded."},
      {"name": "reason", "label": "Reason", "strict": true, "options": [{"value": "", "label": "none"}, {"value": "duplicate"}]}
    ]},
    {"name": "raw", "label": "Send a webhook with my own body", "fields": [
      {"name": "event", "label": "Event type", "value": "payment_intent.succeeded"},
      {"name": "body", "label": "Body", "multiline": true}
    ]}
  ]},
  {"provider": "persona", "target": "persona-webhook-callback-sandbox", "error": "persona-webhook-callback-sandbox has no signing secret", "actions": [
    {"name": "inquiry", "label": "Inquiry (KYC) status", "fields": []}
  ]}
]`

const refundAnswer = `{"provider": "stripe", "action": "refund", "summary": "stripe charge.refunded → 200, refund.created → 200",
  "results": [
    {"function": "stripe-webhook-callback-sandbox", "invocation": "5f1c2a9e-0000-4000-8000-000000000001", "status": 200, "response": "{\"received\":true}", "event": "charge.refunded"},
    {"function": "stripe-webhook-callback-sandbox", "invocation": "5f1c2a9e-0000-4000-8000-000000000002", "status": 200, "response": "{\"ok\":1}", "event": "refund.created"}
  ],
  "object": {"id": "re_1", "object": "refund", "amount": 500}}`

func TestEventsTab(t *testing.T) {
	t.Run("lists each provider's events and where they go", func(t *testing.T) {
		m := start(t, newFakeServer(t))
		gotoTab(t, m, "Events")
		mustShow(t, m, "Refund (from the Dashboard)", "stripe-webhook-callback-sandbox", "ready", "Inquiry (KYC) status", "not set up")
	})

	t.Run("a form steps through choices, takes typed values and posts them", func(t *testing.T) {
		f := newFakeServer(t)
		f.answer("POST /_localaws/api/events/send", refundAnswer)
		m := start(t, f)
		gotoTab(t, m, "Events")
		press(t, m, "s")
		mustShow(t, m, "stripe: Refund (from the Dashboard)", "pi_123 · 1234.56 USD · succeeded")

		// The intent is a strict choice: typing does nothing, → picks the next.
		press(t, m, "x", "right", "down", "5", "0", "0", "down", "right", "enter")

		onePost(t, f, "/_localaws/api/events/send", `{"provider": "stripe", "action": "refund", "fields": {"intent": "pi_456", "amount": "500", "reason": "duplicate"}}`)
		mustShow(t, m, "stripe charge.refunded → 200, refund.created → 200", `"received": true`, "re_1")
		if m.current().view.name() != "Invocations" || m.tabs[0].grid.pending != "" && m.tabs[0].grid.pending != "5f1c2a9e-0000-4000-8000-000000000002" {
			t.Fatalf("on %s, pending %q", m.current().view.name(), m.tabs[0].grid.pending)
		}
	})

	t.Run("a provider that is not set up says why instead of opening the form", func(t *testing.T) {
		f := newFakeServer(t)
		m := start(t, f)
		gotoTab(t, m, "Events")
		press(t, m, "j", "j", "s")
		mustShow(t, m, "has no signing secret")
		noPost(t, f, "/_localaws/api/events/send")
	})

	t.Run("a raw body is sent with ctrl+s", func(t *testing.T) {
		f := newFakeServer(t)
		f.answer("POST /_localaws/api/events/send", `{"summary": "stripe payment_intent.succeeded → 200", "results": []}`)
		m := start(t, f)
		gotoTab(t, m, "Events")
		press(t, m, "j", "s", "down", `{"id":"pi_9"}`, "ctrl+s")
		posts := f.sent("POST", "/_localaws/api/events/send")
		if len(posts) != 1 || !strings.Contains(posts[0].body, `"body":"{\"id\":\"pi_9\"}"`) {
			t.Fatalf("posted %+v", posts)
		}
	})

	t.Run("an error from the server stays on screen", func(t *testing.T) {
		f := newFakeServer(t)
		f.fail("POST /_localaws/api/events/send", 400, `{"error": "Charge ch_1 has already been refunded."}`)
		m := start(t, f)
		gotoTab(t, m, "Events")
		press(t, m, "s", "enter")
		mustShow(t, m, "Charge ch_1 has already been refunded.")
	})
}
