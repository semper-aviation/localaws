package webhooks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/lambda"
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
		if strings.Join(names, " ") != "receive notify report expire-grant delete-grant send-fault send-timing raw" {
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

	t.Run("expires a grant and sends grant.expired from the system source", func(t *testing.T) {
		s, mail, store, got := setup(t)
		res := act(t, s, "nylas", "expire-grant", map[string]string{"grant": "grant-1"})
		if g, _ := mail.Grant("grant-1"); g.GrantStatus != "invalid" {
			t.Fatalf("grant %+v", g)
		}
		if len(res.Results) != 1 || res.Results[0].Event != "grant.expired" || res.Results[0].Status != 200 || len(*got) != 1 {
			t.Fatalf("result %+v, posted %d", res, len(*got))
		}
		var n struct {
			Type   string `json:"type"`
			Source string `json:"source"`
			Data   struct {
				ApplicationID string         `json:"application_id"`
				Object        map[string]any `json:"object"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte((*got)[0].body), &n)
		o := n.Data.Object
		if n.Type != "grant.expired" || n.Source != "/nylas/system" || n.Data.ApplicationID != "app-local" || o["code"] != float64(25009) || o["grant_id"] != "grant-1" || o["provider"] != "google" || o["email"] != "ops@charter.test" || o["grant_updated_at"] == nil {
			t.Fatalf("posted %s", (*got)[0].body)
		}
		if item, ok := store.Find(outbox.Webhook, "latest", ""); !ok || item.Meta["event"] != "grant.expired" || item.Meta["grantId"] != "grant-1" || item.Subject != "grant.expired" {
			t.Fatalf("outbox %+v", item)
		}
	})

	t.Run("deletes a grant and sends grant.deleted about it", func(t *testing.T) {
		s, mail, _, got := setup(t)
		mail.Compose(nylas.Compose{From: "jane@flyer.test", To: []string{"ops@charter.test"}, Body: "x"})
		res := act(t, s, "nylas", "delete-grant", map[string]string{"grant": "ops@charter.test"})
		if _, ok := mail.Grant("grant-1"); ok || len(mail.Messages("")) != 0 {
			t.Fatal("the grant or its mail is still there")
		}
		if len(res.Results) != 1 || res.Results[0].Event != "grant.deleted" || !strings.Contains((*got)[0].body, `"code":25013`) || !strings.Contains((*got)[0].body, `"grant_id":"grant-1"`) {
			t.Fatalf("result %+v, posted %s", res, (*got)[0].body)
		}
		// The generic command still builds one for a grant that is gone.
		send(t, s, Request{Provider: "nylas", Event: "grant.deleted", Ref: "grant-1"})
		if len(*got) != 2 {
			t.Fatalf("posted %d", len(*got))
		}
		if _, err := s.Send(context.Background(), Request{Provider: "nylas", Event: "grant.expired", Ref: "nobody"}); err == nil || !strings.Contains(err.Error(), "no grant nobody") {
			t.Fatalf("error %v", err)
		}
	})

	t.Run("sets what the next sends meet and how long they take, sending nothing", func(t *testing.T) {
		s, mail, _, got := setup(t)
		res := act(t, s, "nylas", "send-fault", map[string]string{"fault": "429", "count": "2", "retryAfter": "5", "hang": "160"})
		if f := mail.Fault(); f.Kind != "429" || f.Remaining != 2 || f.RetryAfter != 5*time.Second || len(*got) != 0 || !strings.HasPrefix(res.Summary, "the next 2 sends answer 429 with Retry-After 5s") {
			t.Fatalf("fault %+v, summary %q, posted %d", f, res.Summary, len(*got))
		}
		res = act(t, s, "nylas", "send-timing", map[string]string{"latency": "0.5", "attachmentLatency": "2", "copyDelay": "1", "copyUpdated": "true"})
		if tm := mail.Timing(); tm.Latency != 500*time.Millisecond || tm.AttachmentLatency != 2*time.Second || tm.CopyDelay != time.Second || !tm.CopyUpdated || !strings.Contains(res.Summary, "then a message.updated") {
			t.Fatalf("timing %+v, summary %q", tm, res.Summary)
		}
		act(t, s, "nylas", "send-fault", map[string]string{"fault": "none"})
		if f := mail.Fault(); f.Kind != "" {
			t.Fatalf("fault %+v", f)
		}
		if _, err := s.Act(context.Background(), ActRequest{Provider: "nylas", Action: "send-fault", Fields: map[string]string{"fault": "429", "count": "two"}}); err == nil {
			t.Fatal("took a count that is not a number")
		}
	})

	// A second application, as Goodwin's broker mailboxes are: its own
	// callback, which finds each application's secret in one JSON variable.
	brokers := func(t *testing.T) (*Sender, *nylas.Store, *[]captured, nylas.Message) {
		s, _, _ := newTestSender(t,
			map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_WEBHOOK_SECRET"}},
			map[string][]string{
				"nylas-webhook-callback-sandbox":     {"NYLAS_WEBHOOK_SECRET=nylas-secret"},
				"nylas-app-webhook-callback-sandbox": {`NYLAS_APPS={"app-broker":{"webhookSecret":"broker-secret","apiUri":"x"},"app-other":{"webhookSecret":"other-secret"}}`},
			})
		s.NylasApps = map[string]config.NylasApplication{"app-broker": {Function: "nylas-app-webhook-callback", SecretEnv: "NYLAS_APPS", Tracking: true}}
		var got []captured
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got = append(got, captured{path: r.URL.Path, headers: r.Header.Clone(), body: string(body)})
			w.Header().Set("x-amzn-RequestId", "inv-1")
			_, _ = w.Write([]byte(`ok`))
		}))
		t.Cleanup(srv.Close)
		s.BaseURL = srv.URL
		mail, err := nylas.New(t.TempDir(), []nylas.Grant{
			{ID: "grant-1", Email: "ops@charter.test"},
			{ID: "grant-broker", Email: "broker@brokerage.test", ApplicationID: "app-broker"}})
		if err != nil {
			t.Fatal(err)
		}
		mail.ApplicationID = "app-local"
		mail.TrackingApplications = map[string]bool{"app-broker": true}
		s.Nylas = mail
		sent, apiErr := mail.Send("grant-broker", nylas.SendRequest{
			To: []nylas.Participant{{Email: "ops@operator.test"}}, Subject: "QR-1234", Body: "<p>Quote request</p>",
			TrackingOptions: json.RawMessage(`{"opens":true,"links":false,"thread_replies":true}`)})
		if apiErr != nil {
			t.Fatal(apiErr)
		}
		return s, mail, &got, sent
	}

	t.Run("reports on a sent message to its application's function, signed with that application's secret", func(t *testing.T) {
		s, mail, got, sent := brokers(t)
		reply, err := mail.Compose(nylas.Compose{InReplyTo: sent.ID, Body: "We can do Friday"})
		if err != nil {
			t.Fatal(err)
		}
		for i, event := range nylas.DeliveryEvents {
			res := act(t, s, "nylas", "report", map[string]string{"message": sent.ID, "event": event})
			if len(res.Results) != 1 || res.Results[0].Function != "nylas-app-webhook-callback-sandbox" || res.Results[0].Event != event || res.Results[0].Status != 200 {
				t.Fatalf("%s: %+v", event, res)
			}
			req := (*got)[i]
			if req.path != "/lambda-url/nylas-app-webhook-callback-sandbox/" || req.headers.Get("X-Nylas-Signature") != hmacHex("broker-secret", req.body) {
				t.Fatalf("%s went to %s with a signature that does not verify", event, req.path)
			}
			var n struct {
				Type string `json:"type"`
				Data struct {
					ApplicationID string         `json:"application_id"`
					GrantID       string         `json:"grant_id"`
					Object        map[string]any `json:"object"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(req.body), &n); err != nil || n.Type != event || n.Data.ApplicationID != "app-broker" {
				t.Fatalf("%s: %s", event, req.body)
			}
			// What Goodwin's handler reads to find the message it sent.
			o := n.Data.Object
			origin, _ := o["origin"].(map[string]any)
			switch event {
			case "message.opened":
				if n.Data.GrantID != "grant-broker" || o["message_id"] != sent.ID || len(o["recents"].([]any)) != 1 {
					t.Fatalf("%s", req.body)
				}
			case "thread.replied":
				if n.Data.GrantID != "grant-broker" || o["reply_to_message_id"] != sent.ID || o["message_id"] != reply.ID {
					t.Fatalf("%s", req.body)
				}
			case "message.bounce_detected":
				if n.Data.GrantID != "grant-broker" || origin["id"] != sent.ID || origin["mimeId"] != sent.HeaderValue("Message-ID") || o["code"] != "550" {
					t.Fatalf("%s", req.body)
				}
			case "message.send_failed":
				if n.Data.GrantID != "grant-broker" || o["id"] != sent.ID {
					t.Fatalf("%s", req.body)
				}
			case "message.deleted":
				if o["id"] != sent.ID || o["grant_id"] != "grant-broker" || len(o) != 3 {
					t.Fatalf("%s", req.body)
				}
			}
		}
		// Each is kept on the message it is about, whatever its payload's shape.
		d := mail.Deliveries(sent.ID)
		if len(d) != len(nylas.DeliveryEvents) || d[1].Event != "thread.replied" || d[2].Function != "nylas-app-webhook-callback-sandbox" || d[2].Invocation != "inv-1" {
			t.Fatalf("deliveries %+v", d)
		}

		res := act(t, s, "nylas", "report", map[string]string{"message": sent.ID, "event": "message.bounce_detected", "reason": "Domain not found", "type": "domain_not_found", "code": "554", "address": "ops@operator.test"})
		if body := (*got)[len(*got)-1].body; len(res.Results) != 1 || !strings.Contains(body, `"bounce_reason":"Domain not found"`) || !strings.Contains(body, `"code":"554"`) {
			t.Fatalf("bounce %s", body)
		}
		if _, err := s.Act(context.Background(), ActRequest{Provider: "nylas", Action: "report", Fields: map[string]string{"message": sent.ID, "event": "message.created"}}); err == nil || !strings.Contains(err.Error(), "event is one of message.opened") {
			t.Fatalf("error %v", err)
		}
	})

	t.Run("every notification about an application's grant goes to its function; the others stay", func(t *testing.T) {
		s, mail, got, sent := brokers(t)
		send(t, s, Request{Provider: "nylas", Event: "message.created", Ref: sent.ID})
		send(t, s, Request{Provider: "nylas", Event: "grant.expired", Ref: "grant-broker"})
		inbound, _ := mail.Compose(nylas.Compose{From: "jane@flyer.test", To: []string{"ops@charter.test"}, Body: "hi"})
		send(t, s, Request{Provider: "nylas", Event: "message.deleted", Ref: inbound.ID})
		// A body of one's own is routed by the application it names.
		send(t, s, Request{Provider: "nylas", Event: "message.opened", Body: json.RawMessage(`{"type":"message.opened","data":{"application_id":"app-broker"}}`)})
		want := []struct{ path, secret, application string }{
			{"/lambda-url/nylas-app-webhook-callback-sandbox/", "broker-secret", `"application_id":"app-broker"`},
			{"/lambda-url/nylas-app-webhook-callback-sandbox/", "broker-secret", `"application_id":"app-broker"`},
			{"/lambda-url/nylas-webhook-callback-sandbox/", "nylas-secret", `"application_id":"app-local"`},
			{"/lambda-url/nylas-app-webhook-callback-sandbox/", "broker-secret", `"application_id":"app-broker"`},
		}
		if len(*got) != len(want) {
			t.Fatalf("posted %d", len(*got))
		}
		for i, w := range want {
			req := (*got)[i]
			if req.path != w.path || req.headers.Get("X-Nylas-Signature") != hmacHex(w.secret, req.body) || !strings.Contains(req.body, w.application) {
				t.Errorf("notification %d went to %s: %s", i, req.path, req.body)
			}
		}
	})

	t.Run("an application its function's secrets do not list cannot be signed for", func(t *testing.T) {
		s, _, got, sent := brokers(t)
		s.NylasApps = map[string]config.NylasApplication{"app-broker": {Function: "nylas-app-webhook-callback", SecretEnv: "NYLAS_APPS"}}
		s.Lambda.Register(lambda.Spec{Name: "nylas-app-webhook-callback-sandbox", Handler: "index.handler", Env: []string{`NYLAS_APPS={"app-other":{"webhookSecret":"other-secret"}}`}})
		_, err := s.Send(context.Background(), Request{Provider: "nylas", Event: "message.opened", Ref: sent.ID})
		if err == nil || !strings.Contains(err.Error(), `NYLAS_APPS holds no webhookSecret for the Nylas application "app-broker"`) || len(*got) != 0 {
			t.Fatalf("error %v, posted %d", err, len(*got))
		}
		s.NylasApps = map[string]config.NylasApplication{"app-broker": {Function: "gone", SecretEnv: "NYLAS_APPS"}}
		if _, err := s.Send(context.Background(), Request{Provider: "nylas", Event: "message.opened", Ref: sent.ID}); err == nil || !strings.Contains(err.Error(), "nylas.applications.app-broker.function: no function gone") {
			t.Fatalf("error %v", err)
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
