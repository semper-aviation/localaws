package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const inboxJSON = `[
  {"id": "msg-1", "grant_id": "grant-ops", "thread_id": "thr-1", "mailbox": "ops@charter.test", "subject": "Quote TEB-MIA",
   "from": [{"name": "Jane", "email": "jane@flyer.test"}], "to": [{"email": "ops@charter.test"}], "date": 1790000000,
   "folders": ["INBOX"], "snippet": "2 pax", "body": "<div dir=\"ltr\">Two pax<br>Friday</div>", "unread": true,
   "attachments": [{"id": "att-1", "filename": "trip.pdf", "content_type": "application/pdf", "size": 4}],
   "deliveries": [{"at": "2026-10-03T09:00:00Z", "event": "message.created", "function": "nylas-webhook-callback-sandbox",
     "status": 200, "response": "{\"ok\":true}", "invocation": "5f1c2a9e-0000-4000-8000-000000000001"}]}
]`

const composedJSON = `{"message": {"id": "msg-2", "mailbox": "ops@charter.test", "thread_id": "thr-2"},
  "delivery": {"event": "message.created", "function": "nylas-webhook-callback-sandbox", "status": 200,
    "response": "{\"queued\":\"goodwin-nylas\"}", "invocation": "77777777-0000-4000-8000-000000000009"}}`

// openInbox starts the TUI on the Inbox tab.
func openInbox(t *testing.T, f *fakeServer) *Model {
	t.Helper()
	f.answer("GET /_localaws/api/nylas/messages", inboxJSON)
	f.answer("GET /_localaws/api/nylas/messages/msg-1", strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(inboxJSON), "["), "]"))
	m := start(t, f)
	for i, tab := range m.tabs {
		if tab.view.name() == "Inbox" {
			drive(t, m, m.switchTab(i))
			return m
		}
	}
	t.Fatal("no Inbox tab")
	return nil
}

func TestInboxListsTheLocalNylasMail(t *testing.T) {
	m := openInbox(t, newFakeServer(t))
	mustShow(t, m, "ops@charter.test", "INBOX", "Jane <jane@flyer.test>", "● Quote TEB-MIA", "200")

	press(t, m, "enter")
	mustShow(t, m, "Two pax", "Friday", "thr-1", "trip.pdf", "application/pdf", "message.created  nylas-webhook-callback-sandbox → 200", "invocation 5f1c2a9e")
}

func TestComposeSendsTheMessageAndShowsTheFunctionsAnswer(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/nylas/messages", composedJSON)
	m := openInbox(t, f)
	file := filepath.Join(t.TempDir(), "itinerary.txt")
	_ = os.WriteFile(file, []byte("TEB-MIA"), 0o600)

	press(t, m, "c")
	mustShow(t, m, "Compose an inbound email", "To (the inbox)", "ctrl+s send")
	press(t, m, "ops@charter.test", "tab", "Jane <jane@flyer.test>", "tab", "Quote", "tab", file, "tab", "tab", "read-after=30 truncated", "tab", "2 pax")
	press(t, m, "ctrl+s")

	onePost(t, f, "/_localaws/api/nylas/messages", `{"from": "Jane <jane@flyer.test>", "to": ["ops@charter.test"], "subject": "Quote", "body": "2 pax",
		"folder": "INBOX", "attachments": [{"filename": "itinerary.txt", "content": "VEVCLU1JQQ=="}], "truncated": true, "readAfterSeconds": 30}`)
	mustShow(t, m, "message.created → nylas-webhook-callback-sandbox 200", "goodwin-nylas", "77777777-0000-4000-8000-000000000009")
}

func TestComposeRefusesWhatTheServerWouldRefuse(t *testing.T) {
	cases := []struct {
		name string
		keys []string
		want string
	}{
		{"no sender", []string{"ops@charter.test"}, "to (the inbox) and from are required"},
		{"an unknown option", []string{"ops@charter.test", "tab", "a@x.test", "tab", "tab", "tab", "tab", "bounce"}, `unknown option "bounce"`},
		{"a delay that is not a number", []string{"ops@charter.test", "tab", "a@x.test", "tab", "tab", "tab", "tab", "delay=soon"}, "delay needs a number of seconds"},
		{"a file that is not there", []string{"ops@charter.test", "tab", "a@x.test", "tab", "tab", "/no/such/file.pdf"}, "attach:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeServer(t)
			m := openInbox(t, f)
			press(t, m, "c")
			press(t, m, c.keys...)
			press(t, m, "ctrl+s")
			mustShow(t, m, c.want)
			noPost(t, f, "/_localaws/api/nylas/messages")
		})
	}
}

func TestComposeSaysWhenTheWebhookWasNotSent(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/nylas/messages", `{"message": {"id": "msg-2"}, "delivery": {"event": "message.created", "error": "localaws.json has no webhooks.nylas.function"}}`)
	m := openInbox(t, f)
	press(t, m, "c", "ops@charter.test", "tab", "a@x.test", "ctrl+s")
	mustShow(t, m, "stored msg-2, but the webhook was not sent: localaws.json has no webhooks.nylas.function")
}

func TestRepliesJoinTheThread(t *testing.T) {
	for _, c := range []struct {
		key, want string
	}{
		{"R", `{"inReplyTo": "msg-1", "body": "and a stop in ORL"}`},
		{"o", `{"inReplyTo": "msg-1", "folder": "SENT", "body": "and a stop in ORL"}`},
	} {
		t.Run(c.key, func(t *testing.T) {
			f := newFakeServer(t)
			f.answer("POST /_localaws/api/nylas/messages", composedJSON)
			m := openInbox(t, f)
			// The cursor starts in the body; the sender defaults to the thread's.
			press(t, m, c.key, "and a stop in ORL", "ctrl+s")
			onePost(t, f, "/_localaws/api/nylas/messages", c.want)
		})
	}
}

func TestToggleReadSendsMessageUpdated(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/nylas/messages/msg-1/update", `{"message": {"id": "msg-1", "unread": false},
	  "delivery": {"event": "message.updated", "function": "nylas-webhook-callback-sandbox", "status": 200}}`)
	m := openInbox(t, f)
	press(t, m, "u")
	onePost(t, f, "/_localaws/api/nylas/messages/msg-1/update", `{"unread": false}`)
	mustShow(t, m, "marked read; message.updated → nylas-webhook-callback-sandbox 200")
}

func TestResendAsksForTheEvent(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/nylas/messages/msg-1/webhook", composedJSON)
	m := openInbox(t, f)
	press(t, m, "w")
	mustShow(t, m, "Resend a webhook for msg-1")
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/nylas/messages/msg-1/webhook", `{"event": "message.created"}`)
}

func TestOpenInvocationJumpsToTheWebhooksRun(t *testing.T) {
	m := openInbox(t, newFakeServer(t))
	press(t, m, "i")
	if got := m.current().view.name(); got != "Invocations" || m.detail == nil {
		t.Fatalf("tab %s, detail %v", got, m.detail != nil)
	}
	mustShow(t, m, "INFO hello from the handler")
}

func TestBodyText(t *testing.T) {
	got := bodyText("<div dir=\"ltr\">Need a jet &lt;Friday&gt;<br>\n<br>\n2 pax</div>\n")
	if want := "Need a jet <Friday>\n\n2 pax"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if !strings.Contains(bodyText("<p>a</p><p>b</p>"), "a\nb") {
		t.Fatal("paragraphs run together")
	}
}
