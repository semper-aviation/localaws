package tui

import (
	"testing"
	"time"
)

func TestClientDecodesStatus(t *testing.T) {
	f := newFakeServer(t)
	st, err := newClient(f.URL + "/").status()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Functions) != 2 || st.Functions[1].FunctionURL == "" || st.Functions[0].Triggers[0] != "sqs goodwin-payment-processor-sandbox" {
		t.Errorf("functions = %+v", st.Functions)
	}
	q := st.Queues[0]
	if q.DeadLetterQueue != "goodwin-hubspot-book-trip-dlq-sandbox" || q.MaxReceiveCount != 3 || q.Visible != 3 || q.InFlight != 1 {
		t.Errorf("queue = %+v", q)
	}
	if !st.Queues[2].FIFO {
		t.Error("the .fifo queue is not FIFO")
	}
	if r := st.Rules[0]; r.Schedule != "cron(0 6 * * ? *)" || !r.NextRun.Equal(time.Date(2026, 10, 4, 6, 0, 0, 0, time.UTC)) {
		t.Errorf("rule = %+v", r)
	}
	if !st.Rules[1].NextRun.IsZero() {
		t.Error("an event-pattern rule has a next run")
	}
	if st.Outbox["mail"] != 1 || st.HubSpotTypes["contacts"] != 3 || st.Postgres != "localhost:5432/goodwin" {
		t.Errorf("counts = %v %v, postgres %q", st.Outbox, st.HubSpotTypes, st.Postgres)
	}
	if st.Hooks[0].Name != "zapier" || st.Hooks[0].Status != 200 {
		t.Errorf("hooks = %+v", st.Hooks)
	}
	if r := st.Replay[0]; r.Var != "FLIGHTAWARE_API_URL" || r.Mode != "auto" || !r.MatchBody || r.Recordings != 4 {
		t.Errorf("replay = %+v", r)
	}
	if len(st.Components) != 3 {
		t.Errorf("components = %v", st.Components)
	}
}

func TestClientDecodesInvocations(t *testing.T) {
	f := newFakeServer(t)
	c := newClient(f.URL)
	list, err := c.invocations("payment-update-notifications", 5)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.sent("GET", "/_localaws/api/invocations")[0].query; got != "function=payment-update-notifications&limit=5" {
		t.Errorf("query = %q", got)
	}
	inv := list[0]
	if inv.Status != "error" || inv.ErrorType != "TypeError" || inv.DurationMS != 1520 || inv.Request != `{"Records":[]}` {
		t.Errorf("invocation = %+v", inv)
	}
	if !inv.Enqueued.Equal(time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("enqueued = %v", inv.Enqueued)
	}

	one, err := c.invocation(inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Logs) != 2 || one.Logs[0] != "INFO hello from the handler" {
		t.Errorf("logs = %q", one.Logs)
	}
}

func TestClientDecodesOutbox(t *testing.T) {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/outbox/sms0001", `{"id": "sms0001", "kind": "sms", "to": ["+15555550100"],
		"meta": {"sid": "SM0123456789"}, "payload": {"Body": "Your code is 1234"}}`)
	c := newClient(f.URL)
	items, err := c.outbox("sms", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.sent("GET", "/_localaws/api/outbox")[0].query; got != "kind=sms&limit=10" {
		t.Errorf("query = %q", got)
	}
	if len(items) != 2 || items[1].Meta["sid"] != "SM0123456789" || items[0].To[0] != "flyer@example.test" {
		t.Errorf("items = %+v", items)
	}
	item, err := c.outboxItem("sms0001")
	if err != nil {
		t.Fatal(err)
	}
	if string(item.Payload) != `{"Body": "Your code is 1234"}` {
		t.Errorf("payload = %s", item.Payload)
	}
}

func TestClientKeepsTheWholeStripeIntent(t *testing.T) {
	f := newFakeServer(t)
	intents, err := newClient(f.URL).stripeIntents()
	if err != nil {
		t.Fatal(err)
	}
	pi := intents[0]
	if pi.ID != "pi_123" || pi.Amount != 123456 || pi.CaptureMethod != "manual" || pi.Created != 1790000000 {
		t.Errorf("intent = %+v", pi)
	}
	jsonEqual(t, string(pi.Raw), `{"id": "pi_123", "object": "payment_intent", "amount": 123456, "currency": "usd",
		"status": "requires_capture", "capture_method": "manual", "created": 1790000000, "metadata": {"trip": "T-1"}}`)
}

func TestClientReturnsTheServersError(t *testing.T) {
	f := newFakeServer(t)
	_, err := newClient(f.URL).invocation("nope")
	if err == nil || err.Error() != "not found" {
		t.Fatalf("err = %v", err)
	}
}
