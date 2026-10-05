package webhooks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/outbox"
)

func TestNylas(t *testing.T) {
	setup := func(t *testing.T) (*Sender, *nylas.Store, *outbox.Store, *[]captured) {
		s, store, _ := newTestSender(t,
			map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_WEBHOOK_SECRET"}},
			map[string][]string{"nylas-webhook-callback-sandbox": {"NYLAS_WEBHOOK_SECRET=nylas-secret"}})
		// A function URL that names its invocation, as localaws's do.
		var got []captured
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got = append(got, captured{path: r.URL.Path, headers: r.Header.Clone(), body: string(body)})
			w.Header().Set("x-amzn-RequestId", "inv-1")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)
		s.BaseURL = srv.URL
		mail, err := nylas.New(t.TempDir(), []nylas.Grant{{ID: "grant-1", Email: "ops@charter.test"}})
		if err != nil {
			t.Fatal(err)
		}
		mail.ApplicationID = "app-local"
		s.Nylas = mail
		return s, mail, store, &got
	}

	t.Run("signs a notification about a stored message and records its delivery", func(t *testing.T) {
		s, mail, store, got := setup(t)
		m, _ := mail.Compose(nylas.Compose{From: "jane@flyer.test", To: []string{"ops@charter.test"}, Subject: "Quote", Body: "hi",
			Attachments: []nylas.NewAttachment{{Filename: "a.pdf", Content: []byte("%PDF")}}})

		res := send(t, s, Request{Provider: "nylas", Ref: m.ID})

		if res.Function != "nylas-webhook-callback-sandbox" || res.Status != 200 || res.Event != "message.created" || res.Invocation != "inv-1" {
			t.Fatalf("result %+v", res)
		}
		req := (*got)[0]
		if req.path != "/lambda-url/nylas-webhook-callback-sandbox/" || req.headers.Get("Content-Type") != "application/json" {
			t.Fatalf("posted %s %v", req.path, req.headers)
		}
		// Hex HMAC-SHA256 of the raw body with the webhook secret.
		if req.headers.Get("X-Nylas-Signature") != hmacHex("nylas-secret", req.body) {
			t.Fatalf("X-Nylas-Signature %q does not verify", req.headers.Get("X-Nylas-Signature"))
		}
		var n struct {
			SpecVersion string `json:"specversion"`
			Type        string `json:"type"`
			Source      string `json:"source"`
			ID          string `json:"id"`
			Time        int64  `json:"time"`
			Attempt     int    `json:"webhook_delivery_attempt"`
			Data        struct {
				ApplicationID string        `json:"application_id"`
				Object        nylas.Message `json:"object"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(req.body), &n); err != nil {
			t.Fatal(err)
		}
		o := n.Data.Object
		if n.SpecVersion != "1.0" || n.Type != "message.created" || n.Source != "/google/emails/realtime" || n.ID == "" || n.Time == 0 || n.Attempt != 1 || n.Data.ApplicationID != "app-local" {
			t.Fatalf("envelope %s", req.body)
		}
		if o.Object != "message" || o.ID != m.ID || o.GrantID != "grant-1" || o.ThreadID != m.ThreadID || o.Subject != "Quote" || o.From[0].Email != "jane@flyer.test" ||
			o.Folders[0] != "INBOX" || o.Snippet != "hi" || len(o.Attachments) != 1 || o.Attachments[0].Filename != "a.pdf" {
			t.Fatalf("object %s", req.body)
		}

		item, ok := store.Find(outbox.Webhook, "latest", "")
		if !ok || item.Meta["provider"] != "nylas" || item.Meta["status"] != "200" || item.Meta["messageId"] != m.ID || item.Meta["invocation"] != "inv-1" ||
			item.Meta["webhookId"] != n.ID || item.To[0] != "nylas-webhook-callback-sandbox" || string(item.Payload) != req.body {
			t.Fatalf("outbox %+v", item)
		}
		d := mail.Deliveries(m.ID)
		if len(d) != 1 || d[0].Event != "message.created" || d[0].Status != 200 || d[0].Response != `{"ok":true}` || d[0].Invocation != "inv-1" || d[0].OutboxID != item.ID {
			t.Fatalf("deliveries %+v", d)
		}
	})

	t.Run("leaves the body out of a truncated notification", func(t *testing.T) {
		s, mail, _, got := setup(t)
		mail.Compose(nylas.Compose{From: "jane@flyer.test", To: []string{"ops@charter.test"}, Body: "long"})
		send(t, s, Request{Provider: "nylas", Event: "message.created.truncated"})
		body := (*got)[0].body
		if !strings.Contains(body, `"type":"message.created.truncated"`) || strings.Contains(body, `"body"`) {
			t.Fatalf("body %s", body)
		}
	})

	t.Run("sends a given body as it is", func(t *testing.T) {
		s, _, _, got := setup(t)
		send(t, s, Request{Provider: "nylas", Event: "grant.expired", Body: json.RawMessage(`{"type":"grant.expired"}`)})
		if (*got)[0].body != `{"type":"grant.expired"}` {
			t.Fatalf("body %s", (*got)[0].body)
		}
	})

	t.Run("the Events tab receives an email as the Inbox tab composes one", func(t *testing.T) {
		s, mail, store, got := setup(t)
		var names []string
		for _, a := range s.Catalog()[0].Actions {
			names = append(names, a.Name)
		}
		if strings.Join(names, " ") != "receive notify raw" {
			t.Fatalf("nylas actions %v", names)
		}
		if to := s.Catalog()[0].Actions[0].Fields[0]; to.Name != "to" || to.Value != "ops@charter.test" {
			t.Fatalf("the inbox field is not filled from the grants: %+v", to)
		}

		res := act(t, s, "nylas", "receive", map[string]string{"to": "ops@charter.test", "from": "Jane <jane@flyer.test>", "subject": "Quote TEB-MIA", "body": "2 pax"})

		msgs := mail.Messages("grant-1")
		if len(msgs) != 1 || msgs[0].Subject != "Quote TEB-MIA" || msgs[0].From[0].Email != "jane@flyer.test" {
			t.Fatalf("stored %+v", msgs)
		}
		if len(res.Results) != 1 || res.Results[0].Event != "message.created" || res.Results[0].Status != 200 || res.Results[0].Invocation != "inv-1" || len(*got) != 1 {
			t.Fatalf("result %+v, posted %d", res, len(*got))
		}
		// Recorded once: in the outbox and on the message.
		if hooks := store.List(outbox.Webhook, 0); len(hooks) != 1 || len(mail.Deliveries(msgs[0].ID)) != 1 {
			t.Fatalf("outbox %+v, deliveries %+v", hooks, mail.Deliveries(msgs[0].ID))
		}

		act(t, s, "nylas", "notify", map[string]string{"message": msgs[0].ID, "event": "message.updated"})
		if !strings.Contains((*got)[1].body, `"type":"message.updated"`) {
			t.Fatalf("notify sent %s", (*got)[1].body)
		}
	})

	t.Run("a notification that cannot be sent is kept on the stored message", func(t *testing.T) {
		s, mail, _, got := setup(t)
		s.Targets["nylas"] = config.WebhookTarget{Function: "gone"}

		res := act(t, s, "nylas", "receive", map[string]string{"to": "ops@charter.test", "from": "jane@flyer.test"})

		msgs := mail.Messages("")
		if len(msgs) != 1 || len(*got) != 0 || !strings.Contains(res.Summary, "no notification went out: webhooks.nylas.function: no function gone") {
			t.Fatalf("summary %q, stored %d, posted %d", res.Summary, len(msgs), len(*got))
		}
		if d := mail.Deliveries(msgs[0].ID); len(d) != 1 || !strings.Contains(d[0].Error, "no function gone") {
			t.Fatalf("deliveries %+v", d)
		}
	})

	t.Run("refuses to report on a message the local Nylas lacks", func(t *testing.T) {
		s, _, _, got := setup(t)
		for ref, want := range map[string]string{"": "has no message yet", "msg-404": "no message msg-404"} {
			if _, err := s.Send(context.Background(), Request{Provider: "nylas", Ref: ref}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("ref %q: %v, want %q", ref, err, want)
			}
		}
		if len(*got) != 0 {
			t.Fatal("sent a webhook anyway")
		}
	})
}
