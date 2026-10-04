package webhooks

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/stripe"
)

type captured struct {
	path    string
	query   string
	headers http.Header
	body    string
}

// newTestSender registers functions (name → env) and points the sender at
// a server that records what would have reached each function URL.
func newTestSender(t *testing.T, targets map[string]config.WebhookTarget, functions map[string][]string) (*Sender, *outbox.Store, *[]captured) {
	t.Helper()
	logx.SetQuiet(true)
	m, err := lambda.NewManager(lambda.Options{DataDir: t.TempDir(), Environment: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	for name, env := range functions {
		m.Register(lambda.Spec{Name: name, Handler: "index.handler", Env: env})
	}
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, captured{path: r.URL.Path, query: r.URL.RawQuery, headers: r.Header.Clone(), body: string(body)})
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	t.Cleanup(srv.Close)
	store := outbox.New(10)
	s, err := New(t.TempDir(), srv.URL, m, store, stripe.New(), targets)
	if err != nil {
		t.Fatal(err)
	}
	return s, store, &got
}

func send(t *testing.T, s *Sender, req Request) Result {
	t.Helper()
	res, err := s.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestSignatures(t *testing.T) {
	// Expected values come from the providers' own SDKs (stripe-node's
	// generateTestHeaderString, twilio-node's getExpectedTwilioSignature).
	t.Run("Stripe's v1 signature matches stripe-node", func(t *testing.T) {
		got := hmacHex("whsec_localaws", `1700000000.{"id":"evt_1"}`)
		if got != "0f4fbb0e9272b07f9f5cc41adfaf71c9d2beb1ff3b766a95d486fbad540f7d1f" {
			t.Fatalf("got %s", got)
		}
	})
	t.Run("Twilio's signature matches twilio-node", func(t *testing.T) {
		form := url.Values{"MessageSid": {"SM0001"}, "MessageStatus": {"delivered"}, "To": {"+15005550006"}, "AccountSid": {"AC0001"}}
		got := twilioSignature("localaws-token", "http://127.0.0.1:4566/lambda-url/twilio-webhook-callback-sandbox/", form)
		if got != "L6kfMFJzcDxaNWkSCs6SjAJeMJo=" {
			t.Fatalf("got %s", got)
		}
	})
}

func TestSend(t *testing.T) {
	t.Run("signs a Stripe event with the secret in the configured function's environment", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"stripe": {Function: "payments-hook", SecretEnv: "HOOK_SECRET"}},
			map[string][]string{"payments-hook-sandbox": {"HOOK_SECRET=whsec_from_env"}})

		res := send(t, s, Request{Provider: "stripe", Event: "payment_intent.canceled", Body: json.RawMessage(`{"id":"pi_1","object":"payment_intent"}`)})

		if res.Function != "payments-hook-sandbox" || res.Status != 200 || res.Event != "payment_intent.canceled" {
			t.Fatalf("result %+v", res)
		}
		req := (*got)[0]
		if req.path != "/lambda-url/payments-hook-sandbox/" {
			t.Fatalf("posted to %s", req.path)
		}
		sig := map[string]string{}
		for _, part := range strings.Split(req.headers.Get("Stripe-Signature"), ",") {
			k, v, _ := strings.Cut(part, "=")
			sig[k] = v
		}
		if sig["v1"] != hmacHex("whsec_from_env", sig["t"]+"."+req.body) {
			t.Fatalf("Stripe-Signature %q does not verify with whsec_from_env", req.headers.Get("Stripe-Signature"))
		}
		// stripe-node ignores every scheme but v1, so a test v0 must not be
		// one it would accept.
		if len(sig["v0"]) != 64 || sig["v0"] == sig["v1"] {
			t.Fatalf("Stripe-Signature %q has no separate test-mode v0", req.headers.Get("Stripe-Signature"))
		}
		var event struct {
			Type string `json:"type"`
			Data struct {
				Object map[string]string `json:"object"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(req.body), &event)
		if event.Type != "payment_intent.canceled" || event.Data.Object["id"] != "pi_1" {
			t.Fatalf("event %s", req.body)
		}
	})

	t.Run("sends an automatic Stripe event with the object it was given, not the latest intent", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"stripe": {Function: "payments-hook", SecretEnv: "HOOK_SECRET"}},
			map[string][]string{"payments-hook-sandbox": {"HOOK_SECRET=whsec_from_env"}})
		charge := map[string]any{"id": "ch_1", "object": "charge", "captured": false, "payment_intent": "pi_1"}

		res, err := s.StripeEvent(context.Background(), stripe.Event{Type: "charge.succeeded", Object: charge})
		if err != nil {
			t.Fatal(err)
		}

		var event map[string]any
		_ = json.Unmarshal([]byte((*got)[0].body), &event)
		data, _ := event["data"].(map[string]any)
		object, _ := data["object"].(map[string]any)
		if res.Event != "charge.succeeded" || event["type"] != "charge.succeeded" || object["id"] != "ch_1" || object["captured"] != false {
			t.Fatalf("event %s", (*got)[0].body)
		}
		if _, has := data["previous_attributes"]; has {
			t.Fatalf("a non-update event has previous_attributes: %s", (*got)[0].body)
		}
	})

	t.Run("an automatic Stripe event names the request that caused it and what an update changed", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"stripe": {Function: "payments-hook", SecretEnv: "HOOK_SECRET"}},
			map[string][]string{"payments-hook-sandbox": {"HOOK_SECRET=whsec_from_env"}})

		_, err := s.StripeEvent(context.Background(), stripe.Event{
			Type: "charge.updated", Object: map[string]any{"id": "ch_1", "balance_transaction": "txn_1"},
			PreviousAttributes: map[string]any{"balance_transaction": nil}, RequestID: "req_1", IdempotencyKey: "key-1",
		})
		if err != nil {
			t.Fatal(err)
		}

		var event struct {
			Data struct {
				PreviousAttributes map[string]any `json:"previous_attributes"`
			} `json:"data"`
			Request map[string]any `json:"request"`
		}
		_ = json.Unmarshal([]byte((*got)[0].body), &event)
		if v, has := event.Data.PreviousAttributes["balance_transaction"]; !has || v != nil {
			t.Fatalf("previous_attributes %v", event.Data.PreviousAttributes)
		}
		if event.Request["id"] != "req_1" || event.Request["idempotency_key"] != "key-1" {
			t.Fatalf("request %v", event.Request)
		}
	})

	t.Run("signs a Twilio status callback against the URL in urlEnv and marks the SMS", func(t *testing.T) {
		const callbackURL = "https://hooks.example.test/twilio"
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"twilio": {Function: "sms-hook", SecretEnv: "TOKEN", URLEnv: "CALLBACK_URL"}},
			map[string][]string{"sms-hook": {"TOKEN=tw-token", "CALLBACK_URL=" + callbackURL}})
		sms := store.Add(outbox.Item{Kind: outbox.SMS, To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM42", "accountSid": "AC42"}, Payload: json.RawMessage(`{}`)})

		send(t, s, Request{Provider: "twilio", Event: "undelivered"})

		req := (*got)[0]
		form, _ := url.ParseQuery(req.body)
		if form.Get("MessageSid") != "SM42" || form.Get("MessageStatus") != "undelivered" || form.Get("ErrorCode") != "30006" || form.Get("To") != "+15005550009" {
			t.Fatalf("form %s", req.body)
		}
		if req.headers.Get("X-Twilio-Signature") != twilioSignature("tw-token", callbackURL, form) {
			t.Fatal("X-Twilio-Signature is not signed with TOKEN over CALLBACK_URL")
		}
		if item, _ := store.Get(sms.ID); item.Meta["status"] != "undelivered" {
			t.Fatalf("SMS status %q", item.Meta["status"])
		}
	})

	t.Run("posts a Twilio status callback to the message's own StatusCallback, signed over it with its query string", func(t *testing.T) {
		const statusCallback = "https://abc123.lambda-url.us-east-1.on.aws/twilio/status?leg=7&env=sandbox"
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"twilio": {Function: "sms-hook", SecretEnv: "TOKEN", URLEnv: "CALLBACK_URL"}},
			map[string][]string{"sms-hook": {"TOKEN=tw-token", "CALLBACK_URL=https://hooks.example.test/twilio"}})
		store.Add(outbox.Item{Kind: outbox.SMS, To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM9", "accountSid": "AC9", "statusCallback": statusCallback}, Payload: json.RawMessage(`{}`)})

		send(t, s, Request{Provider: "twilio", Event: "sent", Ref: "SM9"})

		req := (*got)[0]
		form, _ := url.ParseQuery(req.body)
		if req.path != "/lambda-url/sms-hook/twilio/status" || req.query != "leg=7&env=sandbox" {
			t.Fatalf("posted to %s?%s", req.path, req.query)
		}
		if req.headers.Get("X-Twilio-Signature") != twilioSignature("tw-token", statusCallback, form) {
			t.Fatal("X-Twilio-Signature is not signed over the StatusCallback")
		}
	})

	t.Run("posts a Twilio status callback on this machine to that URL, with no urlEnv needed", func(t *testing.T) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"twilio": {Function: "sms-hook", SecretEnv: "TOKEN"}},
			map[string][]string{"sms-hook": {"TOKEN=tw-token"}})
		statusCallback := s.BaseURL + "/_hooks/sms-status?trip=42"
		store.Add(outbox.Item{Kind: outbox.SMS, To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM8", "accountSid": "AC8", "statusCallback": statusCallback}, Payload: json.RawMessage(`{}`)})

		send(t, s, Request{Provider: "twilio", Event: "delivered", Ref: "SM8"})

		req := (*got)[0]
		form, _ := url.ParseQuery(req.body)
		if req.path != "/_hooks/sms-status" || req.query != "trip=42" || req.headers.Get("X-Twilio-Signature") != twilioSignature("tw-token", statusCallback, form) {
			t.Fatalf("posted to %s?%s", req.path, req.query)
		}
	})

	t.Run("reports a Twilio send's own number and the carrier's receipt date", func(t *testing.T) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"twilio": {Function: "sms-hook", SecretEnv: "TOKEN", URLEnv: "CALLBACK_URL"}},
			map[string][]string{"sms-hook": {"TOKEN=tw-token", "CALLBACK_URL=https://hooks.example.test/twilio"}})
		store.Add(outbox.Item{Kind: outbox.SMS, From: "+15005550001", To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM7", "accountSid": "AC7"}, Payload: json.RawMessage(`{}`)})

		send(t, s, Request{Provider: "twilio", Event: "sent", Ref: "SM7"})
		send(t, s, Request{Provider: "twilio", Event: "delivered", Ref: "SM7"})

		sent, _ := url.ParseQuery((*got)[0].body)
		delivered, _ := url.ParseQuery((*got)[1].body)
		if sent.Get("From") != "+15005550001" || sent.Has("RawDlrDoneDate") || sent.Has("ErrorCode") {
			t.Fatalf("sent %s", (*got)[0].body)
		}
		if done := delivered.Get("RawDlrDoneDate"); len(done) != 10 || strings.Trim(done, "0123456789") != "" {
			t.Fatalf("delivered %s", (*got)[1].body)
		}
	})

	t.Run("sends CKO's Authorization header from authorizationEnv", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"cko": {Function: "cko-hook", SecretEnv: "KEY", AuthorizationEnv: "AUTH"}},
			map[string][]string{"cko-hook": {"KEY=cko-key", "AUTH=cko-auth"}})

		send(t, s, Request{Provider: "cko", Event: "payment_declined"})

		req := (*got)[0]
		if req.headers.Get("Authorization") != "cko-auth" {
			t.Fatalf("Authorization %q", req.headers.Get("Authorization"))
		}
		if req.headers.Get("Cko-Signature") != hmacHex("cko-key", req.body) {
			t.Fatal("Cko-Signature does not verify with KEY")
		}
		if !strings.Contains(req.body, `"type":"payment_declined"`) {
			t.Fatalf("body %s", req.body)
		}
	})

	t.Run("signs SendGrid events with the key SendGridPublicKey publishes", func(t *testing.T) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"sendgrid": {Function: "mail-hook"}},
			map[string][]string{"mail-hook": nil})
		store.Add(outbox.Item{Kind: outbox.Mail, To: []string{"a@example.test", "b@example.test"}, Payload: json.RawMessage(`{"custom_args":{"tripId":"7"},"personalizations":[{"to":[{"email":"a@example.test"},{"email":"b@example.test"}]}]}`)})

		send(t, s, Request{Provider: "sendgrid", Event: "bounce"})

		req := (*got)[0]
		der, _ := base64.StdEncoding.DecodeString(s.SendGridPublicKey())
		pub, err := x509.ParsePKIXPublicKey(der)
		if err != nil {
			t.Fatal(err)
		}
		sig, _ := base64.StdEncoding.DecodeString(req.headers.Get("X-Twilio-Email-Event-Webhook-Signature"))
		digest := sha256.Sum256([]byte(req.headers.Get("X-Twilio-Email-Event-Webhook-Timestamp") + req.body))
		if !ecdsa.VerifyASN1(pub.(*ecdsa.PublicKey), digest[:], sig) {
			t.Fatal("signature does not verify with the published key")
		}
		var events []map[string]any
		_ = json.Unmarshal([]byte(req.body), &events)
		if len(events) != 2 || events[1]["email"] != "b@example.test" || events[0]["event"] != "bounce" || events[0]["tripId"] != "7" {
			t.Fatalf("events %s", req.body)
		}
	})

	t.Run("reports each SendGrid recipient with its own personalization's custom args, keeping their types", func(t *testing.T) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"sendgrid": {Function: "mail-hook"}},
			map[string][]string{"mail-hook": nil})
		store.Add(outbox.Item{Kind: outbox.Mail, Payload: json.RawMessage(`{
			"custom_args":{"trackable":true,"environment":"sandbox"},
			"personalizations":[
				{"to":[{"email":"a@example.test"}],"custom_args":{"referenceKeyId":"qro-1"}},
				{"to":[{"email":"b@example.test"}],"cc":[{"email":"c@example.test"}],"custom_args":{"referenceKeyId":"qro-2","emailCc":["c@example.test"]}}]}`)})

		send(t, s, Request{Provider: "sendgrid", Event: "delivered"})

		var events []map[string]any
		_ = json.Unmarshal([]byte((*got)[0].body), &events)
		want := []struct {
			email, ref string
			cc         []any
		}{
			{"a@example.test", "qro-1", nil},
			{"b@example.test", "qro-2", []any{"c@example.test"}},
			{"c@example.test", "qro-2", []any{"c@example.test"}},
		}
		if len(events) != len(want) {
			t.Fatalf("events %s", (*got)[0].body)
		}
		for i, w := range want {
			e := events[i]
			cc, _ := e["emailCc"].([]any)
			if e["email"] != w.email || e["referenceKeyId"] != w.ref || e["trackable"] != true || e["environment"] != "sandbox" || len(cc) != len(w.cc) {
				t.Errorf("event %d: %v", i, e)
			}
		}
	})

	t.Run("gives each SendGrid event type its own fields", func(t *testing.T) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"sendgrid": {Function: "mail-hook"}},
			map[string][]string{"mail-hook": nil})
		store.Add(outbox.Item{Kind: outbox.Mail, Payload: json.RawMessage(`{"categories":["quotes"],"personalizations":[{"to":[{"email":"a@example.test"}]}]}`)})
		cases := []struct {
			event  string
			want   map[string]any
			absent []string
		}{
			{"delivered", map[string]any{"response": "250 OK"}, []string{"reason", "type"}},
			{"bounce", map[string]any{"type": "bounce", "status": "5.0.0", "reason": "500 unknown recipient"}, nil},
			{"dropped", map[string]any{"reason": "Bounced Address", "status": "5.0.0"}, []string{"type"}},
			{"deferred", map[string]any{"response": "400 try again later", "attempt": "1"}, nil},
			{"open", map[string]any{"sg_machine_open": false}, []string{"smtp-id"}},
			{"click", map[string]any{"url": "https://example.com/"}, []string{"smtp-id"}},
		}
		for i, c := range cases {
			send(t, s, Request{Provider: "sendgrid", Event: c.event})
			var events []map[string]any
			_ = json.Unmarshal([]byte((*got)[i].body), &events)
			e := events[0]
			if category, _ := e["category"].([]any); len(category) != 1 || category[0] != "quotes" {
				t.Errorf("%s: category %v", c.event, e["category"])
			}
			for k, v := range c.want {
				if e[k] != v {
					t.Errorf("%s: %s is %v, want %v", c.event, k, e[k], v)
				}
			}
			for _, k := range c.absent {
				if _, ok := e[k]; ok {
					t.Errorf("%s: has %s", c.event, k)
				}
			}
		}
	})

	t.Run("treats a JSON null body as no body", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"nylas": {Function: "nylas-hook", SecretEnv: "SECRET"}},
			map[string][]string{"nylas-hook": {"SECRET=n"}})

		send(t, s, Request{Provider: "nylas", Body: json.RawMessage(`null`)})

		if body := (*got)[0].body; !strings.Contains(body, `"type":"message.created"`) {
			t.Fatalf("body %s", body)
		}
	})

	errorCases := []struct {
		name      string
		targets   map[string]config.WebhookTarget
		functions map[string][]string
		req       Request
		want      string
	}{
		{"an unknown provider", nil, nil, Request{Provider: "paypal"}, `unknown provider "paypal"`},
		{"a provider with no configured function", map[string]config.WebhookTarget{}, nil, Request{Provider: "stripe"}, "no webhooks.stripe.function"},
		{"a configured function that does not exist",
			map[string]config.WebhookTarget{"stripe": {Function: "missing", SecretEnv: "S"}}, nil,
			Request{Provider: "stripe"}, "no function missing"},
		{"a provider with no secretEnv",
			map[string]config.WebhookTarget{"persona": {Function: "p"}}, map[string][]string{"p": {"S=x"}},
			Request{Provider: "persona"}, "set webhooks.persona.secretEnv"},
		{"a secretEnv the function's environment does not set",
			map[string]config.WebhookTarget{"persona": {Function: "p", SecretEnv: "S"}}, map[string][]string{"p": nil},
			Request{Provider: "persona"}, "has no signing secret"},
		{"Twilio with no urlEnv",
			map[string]config.WebhookTarget{"twilio": {Function: "t", SecretEnv: "S"}}, map[string][]string{"t": {"S=x"}},
			Request{Provider: "twilio", Ref: "latest"}, "set webhooks.twilio.urlEnv"},
	}
	for _, tc := range errorCases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			s, store, got := newTestSender(t, tc.targets, tc.functions)
			store.Add(outbox.Item{Kind: outbox.SMS, Meta: map[string]string{"sid": "SM1"}, Payload: json.RawMessage(`{}`)})
			_, err := s.Send(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if len(*got) != 0 {
				t.Fatal("sent a webhook anyway")
			}
		})
	}
}
