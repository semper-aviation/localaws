package webhooks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
			map[string]config.WebhookTarget{"persona": {Function: "persona-hook", SecretEnv: "SECRET"}},
			map[string][]string{"persona-hook": {"SECRET=n"}})

		send(t, s, Request{Provider: "persona", Body: json.RawMessage(`null`)})

		if body := (*got)[0].body; !strings.Contains(body, `"name":"inquiry.completed"`) {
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

// at follows keys into nested JSON objects; nil when a step is missing.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

func decodeJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return out
}

func act(t *testing.T, s *Sender, provider, action string, fields map[string]string) ActResult {
	t.Helper()
	res, err := s.Act(context.Background(), ActRequest{Provider: provider, Action: action, Fields: fields})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// verifyPersona checks Persona-Signature as Persona documents it: v1 is the
// hex HMAC-SHA256 of "<t>.<body>".
func verifyPersona(t *testing.T, header, secret, body string) {
	t.Helper()
	sig := map[string]string{}
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(part, "=")
		sig[k] = v
	}
	if sig["t"] == "" || sig["v1"] != hmacHex(secret, sig["t"]+"."+body) {
		t.Fatalf("Persona-Signature %q does not verify", header)
	}
}

func TestPersonaWebhooks(t *testing.T) {
	newPersona := func(t *testing.T) (*Sender, *[]captured) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"persona": {Function: "persona-hook", SecretEnv: "PERSONA_WEBHOOK_SECRET"}},
			map[string][]string{"persona-hook": {"PERSONA_WEBHOOK_SECRET=wbhsec_x"}})
		return s, got
	}

	t.Run("an inquiry action sends a camelCase inquiry event and records the person for the API", func(t *testing.T) {
		s, got := newPersona(t)

		res := act(t, s, "persona", "inquiry", map[string]string{"status": "approved", "referenceId": "usr9", "name-first": "Ada", "updatedAt": "2026-10-05T10:00:00Z"})

		req := (*got)[0]
		verifyPersona(t, req.headers.Get("Persona-Signature"), "wbhsec_x", req.body)
		event := decodeJSON(t, req.body)
		data := at(event, "data", "attributes", "payload", "data")
		if res.Results[0].Event != "inquiry.approved" || at(event, "data", "attributes", "name") != "inquiry.approved" || at(data, "type") != "inquiry" {
			t.Fatalf("event %s", req.body)
		}
		if at(data, "attributes", "status") != "approved" || at(data, "attributes", "referenceId") != "usr9" || at(data, "attributes", "updatedAt") != "2026-10-05T10:00:00.000Z" {
			t.Fatalf("attributes %v", at(data, "attributes"))
		}
		list := s.Persona.List()
		if len(list) != 1 || list[0].ID != at(data, "id") || list[0].Status != "approved" {
			t.Fatalf("the local Persona has %+v", list)
		}
	})

	t.Run("an inquiry.* event name stands in for the status, and a ref moves that inquiry on", func(t *testing.T) {
		s, got := newPersona(t)
		act(t, s, "persona", "inquiry", map[string]string{"status": "created", "referenceId": "usr9"})
		id := s.Persona.List()[0].ID

		send(t, s, Request{Provider: "persona", Event: "inquiry.completed", Ref: id})

		data := at(decodeJSON(t, (*got)[1].body), "data", "attributes", "payload", "data")
		if at(data, "id") != id || at(data, "attributes", "status") != "completed" || at(data, "attributes", "referenceId") != "usr9" {
			t.Fatalf("payload.data %v", data)
		}
	})

	t.Run("a case action carries the business inquiry with the reference id in included", func(t *testing.T) {
		s, got := newPersona(t)

		act(t, s, "persona", "case", map[string]string{"status": "Ready for Review", "referenceId": "cmp7"})

		event := decodeJSON(t, (*got)[0].body)
		included, _ := at(event, "data", "attributes", "payload", "included").([]any)
		if at(event, "data", "attributes", "name") != "case.status-updated" || len(included) != 2 || at(included[0], "attributes", "referenceId") != "cmp7" {
			t.Fatalf("event %s", (*got)[0].body)
		}
	})
}

func TestCheckoutWebhooks(t *testing.T) {
	newCKO := func(t *testing.T) (*Sender, *[]captured) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"cko": {Function: "cko-hook", SecretEnv: "KEY", MetadataFields: []string{"proposalId", "qrId"}}},
			map[string][]string{"cko-hook": {"KEY=cko-key"}})
		return s, got
	}

	t.Run("an approved payment carries its id, amount, response, metadata and links", func(t *testing.T) {
		s, got := newCKO(t)

		act(t, s, "cko", "payment", map[string]string{"type": "payment_approved", "amount": "45000", "currency": "usd", "proposalId": "prp_1", "qrId": "QR-000001",
			"customerEmail": "flyer@example.com", "metadata": `{"clientId":"usr1"}`})

		req := (*got)[0]
		if req.headers.Get("Cko-Signature") != hmacHex("cko-key", req.body) {
			t.Fatal("Cko-Signature does not verify")
		}
		event := decodeJSON(t, req.body)
		data := at(event, "data")
		id, _ := at(data, "id").(string)
		if event["type"] != "payment_approved" || !strings.HasPrefix(event["id"].(string), "evt_") || event["created_on"] == nil || !strings.HasPrefix(id, "pay_") {
			t.Fatalf("event %s", req.body)
		}
		want := map[string]any{"amount": float64(45000), "currency": "USD", "response_code": "10000", "response_summary": "Approved"}
		for k, v := range want {
			if at(data, k) != v {
				t.Errorf("data.%s = %v, want %v", k, at(data, k), v)
			}
		}
		if !reflect.DeepEqual(at(data, "metadata"), map[string]any{"proposalId": "prp_1", "qrId": "QR-000001", "clientId": "usr1"}) {
			t.Fatalf("metadata %v", at(data, "metadata"))
		}
		if at(data, "customer", "email") != "flyer@example.com" || at(data, "source", "type") != "card" {
			t.Fatalf("data %v", data)
		}
		if at(event, "_links", "payment", "href") != "https://api.sandbox.checkout.com/payments/"+id {
			t.Fatalf("_links %v", event["_links"])
		}
	})

	t.Run("a capture of the same payment keeps its metadata and updates its balances", func(t *testing.T) {
		s, got := newCKO(t)
		act(t, s, "cko", "payment", map[string]string{"type": "payment_approved", "amount": "45000", "proposalId": "prp_1"})
		id := at(decodeJSON(t, (*got)[0].body), "data", "id").(string)

		act(t, s, "cko", "payment", map[string]string{"type": "payment_captured", "paymentId": id, "amount": "40000"})
		act(t, s, "cko", "payment", map[string]string{"type": "payment_refunded", "paymentId": id})

		captured := at(decodeJSON(t, (*got)[1].body), "data")
		if at(captured, "id") != id || at(captured, "amount") != float64(40000) || at(captured, "metadata", "proposalId") != "prp_1" {
			t.Fatalf("captured %v", captured)
		}
		if at(captured, "balances", "total_captured") != float64(40000) || at(captured, "balances", "available_to_capture") != float64(5000) {
			t.Fatalf("balances %v", at(captured, "balances"))
		}
		refunded := at(decodeJSON(t, (*got)[2].body), "data")
		if at(refunded, "amount") != float64(40000) || at(refunded, "balances", "available_to_refund") != float64(0) {
			t.Fatalf("refunded %v", refunded)
		}
	})

	t.Run("a decline reports the chosen response code", func(t *testing.T) {
		s, got := newCKO(t)
		act(t, s, "cko", "payment", map[string]string{"type": "payment_declined", "responseCode": "20054"})
		data := at(decodeJSON(t, (*got)[0].body), "data")
		if at(data, "response_code") != "20054" || at(data, "response_summary") != "Expired Card" {
			t.Fatalf("data %v", data)
		}
	})

	t.Run("refuses to capture more than was approved", func(t *testing.T) {
		s, got := newCKO(t)
		act(t, s, "cko", "payment", map[string]string{"type": "payment_approved", "amount": "1000"})
		id := at(decodeJSON(t, (*got)[0].body), "data", "id").(string)
		_, err := s.Act(context.Background(), ActRequest{Provider: "cko", Action: "payment", Fields: map[string]string{"type": "payment_captured", "paymentId": id, "amount": "2000"}})
		if err == nil || !strings.Contains(err.Error(), "left to capture") || len(*got) != 1 {
			t.Fatalf("error %v, %d sent", err, len(*got))
		}
	})
}

func TestPlaidWebhooks(t *testing.T) {
	t.Run("a transfer status queues the event and sends a verifiable TRANSFER_EVENTS_UPDATE to the API route", func(t *testing.T) {
		s, _, got := newTestSender(t, nil, nil)
		s.Targets = map[string]config.WebhookTarget{"plaid": {URL: s.BaseURL + "/api/v1/plaid/webhooks/status"}}

		res := act(t, s, "plaid", "transfer", map[string]string{"transferId": "tr_42", "eventType": "settled", "amount": "1200.5"})

		req := (*got)[0]
		if req.path != "/api/v1/plaid/webhooks/status" || res.Results[0].Target != s.BaseURL+"/api/v1/plaid/webhooks/status" || res.Results[0].Function != "" {
			t.Fatalf("posted to %s: %+v", req.path, res)
		}
		if body := decodeJSON(t, req.body); !reflect.DeepEqual(body, map[string]any{"webhook_type": "TRANSFER", "webhook_code": "TRANSFER_EVENTS_UPDATE", "environment": "sandbox"}) {
			t.Fatalf("body %s", req.body)
		}
		// Verified as Plaid's docs describe, with the key the local Plaid serves.
		parts := strings.Split(req.headers.Get("Plaid-Verification"), ".")
		raw := func(s string) []byte { b, _ := base64.RawURLEncoding.DecodeString(s); return b }
		var header, claims map[string]any
		_ = json.Unmarshal(raw(parts[0]), &header)
		_ = json.Unmarshal(raw(parts[1]), &claims)
		rec := httptest.NewRecorder()
		s.Plaid.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_plaid/webhook_verification_key/get", strings.NewReader(`{"client_id":"c","secret":"s","key_id":"`+header["kid"].(string)+`"}`)))
		key := at(decodeJSON(t, rec.Body.String()), "key")
		pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(raw(at(key, "x").(string))), Y: new(big.Int).SetBytes(raw(at(key, "y").(string)))}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig := raw(parts[2])
		if header["alg"] != "ES256" || len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
			t.Fatalf("Plaid-Verification does not verify: %v", header)
		}
		bodySum := sha256.Sum256([]byte(req.body))
		if claims["request_body_sha256"] != hex.EncodeToString(bodySum[:]) {
			t.Fatalf("claims %v", claims)
		}

		events := s.Plaid.Events()
		if len(events) != 1 || events[0].TransferID != "tr_42" || events[0].EventType != "settled" || events[0].TransferAmount != "1200.50" || res.Object == nil {
			t.Fatalf("queued %+v", events)
		}
	})

	t.Run("refuses a URL that is not on this machine, and queues nothing", func(t *testing.T) {
		s, _, got := newTestSender(t, map[string]config.WebhookTarget{"plaid": {URL: "https://api.example.com/plaid"}}, nil)
		_, err := s.Act(context.Background(), ActRequest{Provider: "plaid", Action: "raw"})
		if err == nil || !strings.Contains(err.Error(), "not on this machine") || len(*got) != 0 {
			t.Fatalf("error %v, %d sent", err, len(*got))
		}
	})

	t.Run("reads the URL from urlEnv in the app's environment", func(t *testing.T) {
		s, _, got := newTestSender(t, map[string]config.WebhookTarget{"plaid": {URLEnv: "PLAID_WEBHOOK_URL"}}, nil)
		s.AppEnv = func(k string) string {
			if k == "PLAID_WEBHOOK_URL" {
				return s.BaseURL + "/hooks/plaid"
			}
			return ""
		}
		send(t, s, Request{Provider: "plaid"})
		if (*got)[0].path != "/hooks/plaid" {
			t.Fatalf("posted to %s", (*got)[0].path)
		}
	})

	t.Run("prefers urlEnv over url when the environment sets it, so a container can redirect them", func(t *testing.T) {
		s, _, got := newTestSender(t, map[string]config.WebhookTarget{"plaid": {URL: "http://127.0.0.1:1/unused", URLEnv: "PLAID_WEBHOOK_URL"}}, nil)
		s.AppEnv = func(k string) string {
			if k == "PLAID_WEBHOOK_URL" {
				return s.BaseURL + "/from-env"
			}
			return ""
		}
		send(t, s, Request{Provider: "plaid"})
		if (*got)[0].path != "/from-env" {
			t.Fatalf("posted to %s", (*got)[0].path)
		}
	})

	t.Run("posts to a host named in LocalHosts, such as a Compose service", func(t *testing.T) {
		s, _, _ := newTestSender(t, map[string]config.WebhookTarget{"plaid": {URL: "http://api:1/plaid"}}, nil)
		_, err := s.Act(context.Background(), ActRequest{Provider: "plaid", Action: "raw"})
		if err == nil || !strings.Contains(err.Error(), "not on this machine") {
			t.Fatalf("without LocalHosts: error %v", err)
		}
		s.LocalHosts = []string{"api"}
		_, err = s.Act(context.Background(), ActRequest{Provider: "plaid", Action: "raw"})
		if err != nil && strings.Contains(err.Error(), "not on this machine") {
			t.Fatalf("with LocalHosts: error %v", err)
		}
	})
}

func TestSendGridEvents(t *testing.T) {
	newMail := func(t *testing.T) (*Sender, *[]captured, outbox.Item) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"sendgrid": {Function: "mail-hook"}},
			map[string][]string{"mail-hook": nil})
		item := store.Add(outbox.Item{Kind: outbox.Mail, ID: "msg1", Payload: json.RawMessage(`{"personalizations":[
			{"to":[{"email":"a@example.test"},{"email":"b@example.test"}]},
			{"to":[{"email":"c@example.test"}]}]}`)})
		return s, got, item
	}
	events := func(t *testing.T, body string) []map[string]any {
		t.Helper()
		var out []map[string]any
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("each recipient has its own sg_message_id, the same on every event about it", func(t *testing.T) {
		s, got, _ := newMail(t)
		send(t, s, Request{Provider: "sendgrid", Event: "processed"})
		send(t, s, Request{Provider: "sendgrid", Event: "delivered"})

		processed, delivered := events(t, (*got)[0].body), events(t, (*got)[1].body)
		seen := map[any]bool{}
		for i, e := range processed {
			id, _ := e["sg_message_id"].(string)
			if !strings.HasPrefix(id, "msg1.filterdrecv-") || seen[id] {
				t.Fatalf("event %d sg_message_id %q (seen %v)", i, id, seen)
			}
			seen[id] = true
			if delivered[i]["sg_message_id"] != id || delivered[i]["email"] != e["email"] {
				t.Fatalf("delivered %d: %v, processed %v", i, delivered[i], e)
			}
			if delivered[i]["sg_event_id"] == e["sg_event_id"] {
				t.Fatalf("two events share sg_event_id %v", e["sg_event_id"])
			}
		}
		if len(seen) != 3 {
			t.Fatalf("%d ids for 3 recipients", len(seen))
		}
	})

	t.Run("reports on one recipient when asked", func(t *testing.T) {
		s, got, _ := newMail(t)
		send(t, s, Request{Provider: "sendgrid", Event: "open", Fields: map[string]string{"recipient": "C@example.test"}})
		if e := events(t, (*got)[0].body); len(e) != 1 || e[0]["email"] != "c@example.test" {
			t.Fatalf("events %v", e)
		}
	})

	cases := []struct {
		event  string
		fields map[string]string
		want   map[string]any
		absent []string
	}{
		{"processed", nil, map[string]any{"event": "processed"}, []string{"reason", "response"}},
		{"bounce", map[string]string{"type": "blocked", "reason": "550 5.7.1 blocked", "bounceClassification": "Reputation"},
			map[string]any{"type": "blocked", "reason": "550 5.7.1 blocked", "status": "5.0.0", "bounce_classification": "Reputation"}, nil},
		{"spamreport", nil, map[string]any{"event": "spamreport"}, []string{"smtp-id", "reason"}},
		{"unsubscribe", nil, map[string]any{"event": "unsubscribe"}, []string{"smtp-id"}},
		{"group_unsubscribe", map[string]string{"asmGroupId": "42"}, map[string]any{"asm_group_id": float64(42), "url": "https://example.com/"}, []string{"smtp-id"}},
		{"click", map[string]string{"url": "https://example.com/quote/7"}, map[string]any{"url": "https://example.com/quote/7"}, []string{"smtp-id"}},
		{"deferred", map[string]string{"attempt": "3"}, map[string]any{"attempt": "3", "smtp-id": "<msg1@localaws>"}, nil},
	}
	for _, c := range cases {
		t.Run("a "+c.event+" event has its documented fields", func(t *testing.T) {
			s, got, _ := newMail(t)
			send(t, s, Request{Provider: "sendgrid", Event: c.event, Fields: c.fields})
			e := events(t, (*got)[0].body)[0]
			for k, v := range c.want {
				if e[k] != v {
					t.Errorf("%s = %v, want %v", k, e[k], v)
				}
			}
			for _, k := range c.absent {
				if _, has := e[k]; has {
					t.Errorf("has %s", k)
				}
			}
		})
	}

	t.Run("refuses an event type SendGrid does not send", func(t *testing.T) {
		s, got, _ := newMail(t)
		if _, err := s.Send(context.Background(), Request{Provider: "sendgrid", Event: "opened"}); err == nil || len(*got) != 0 {
			t.Fatalf("error %v", err)
		}
	})
}

func TestTwilioSequences(t *testing.T) {
	newSMS := func(t *testing.T) (*Sender, *[]captured) {
		s, store, got := newTestSender(t,
			map[string]config.WebhookTarget{"twilio": {Function: "sms-hook", SecretEnv: "TOKEN", URLEnv: "CALLBACK_URL"}},
			map[string][]string{"sms-hook": {"TOKEN=tw-token", "CALLBACK_URL=https://hooks.example.test/twilio"}})
		store.Add(outbox.Item{Kind: outbox.SMS, To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM1", "accountSid": "AC1"}, Payload: json.RawMessage(`{}`)})
		return s, got
	}

	t.Run("a failed sequence reports queued, then failed with the chosen ErrorCode", func(t *testing.T) {
		s, got := newSMS(t)

		res := act(t, s, "twilio", "status", map[string]string{"sms": "SM1", "sequence": "queued,failed", "errorCode": "30001"})

		if len(*got) != 2 || len(res.Results) != 2 {
			t.Fatalf("%d posts, %d results", len(*got), len(res.Results))
		}
		queued, _ := url.ParseQuery((*got)[0].body)
		failed, _ := url.ParseQuery((*got)[1].body)
		if queued.Get("MessageStatus") != "queued" || queued.Has("ErrorCode") || failed.Get("MessageStatus") != "failed" || failed.Get("ErrorCode") != "30001" {
			t.Fatalf("posted %s then %s", (*got)[0].body, (*got)[1].body)
		}
		if res.Summary != "twilio queued → 200, failed → 200" {
			t.Fatalf("summary %q", res.Summary)
		}
	})

	t.Run("refuses an ErrorCode Twilio does not report, and a status it does not have", func(t *testing.T) {
		s, got := newSMS(t)
		if _, err := s.Act(context.Background(), ActRequest{Provider: "twilio", Action: "status", Fields: map[string]string{"sms": "SM1", "sequence": "undelivered", "errorCode": "123"}}); err == nil || !strings.Contains(err.Error(), "errorCode 123") {
			t.Fatalf("error %v", err)
		}
		if _, err := s.Act(context.Background(), ActRequest{Provider: "twilio", Action: "status", Fields: map[string]string{"sms": "SM1", "sequence": "sent,bounced"}}); err == nil || !strings.Contains(err.Error(), `"bounced"`) {
			t.Fatalf("error %v", err)
		}
		// A misspelt field is refused rather than replaced by the form's default.
		if _, err := s.Act(context.Background(), ActRequest{Provider: "twilio", Action: "status", Fields: map[string]string{"sms": "SM1", "status": "failed"}}); err == nil || !strings.Contains(err.Error(), `twilio status has no field "status"`) {
			t.Fatalf("error %v", err)
		}
		if len(*got) != 0 {
			t.Fatalf("sent %d", len(*got))
		}
	})
}

func TestStripeActions(t *testing.T) {
	t.Run("a refund sends Stripe's events in order and returns the refund", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"stripe": {Function: "payments-hook", SecretEnv: "HOOK_SECRET"}},
			map[string][]string{"payments-hook-sandbox": {"HOOK_SECRET=whsec_x"}})
		form := url.Values{"amount": {"5000"}, "currency": {"usd"}, "confirm": {"true"}, "capture_method": {"automatic"}, "confirmation_token": {"ctoken_ok"}}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/payment_intents", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.Stripe.ServeHTTP(rec, req)
		intent := decodeJSON(t, rec.Body.String())

		res := act(t, s, "stripe", "refund", map[string]string{"intent": intent["id"].(string), "amount": "1500"})

		var types []string
		for _, r := range *got {
			types = append(types, decodeJSON(t, r.body)["type"].(string))
		}
		if !reflect.DeepEqual(types, []string{"charge.refunded", "refund.created", "charge.refund.updated", "refund.updated"}) {
			t.Fatalf("sent %v", types)
		}
		updated := decodeJSON(t, (*got)[2].body)
		if at(updated, "data", "previous_attributes", "destination_details", "card", "reference_status") != "pending" || at(updated, "request", "id") == nil {
			t.Fatalf("charge.refund.updated %s", (*got)[2].body)
		}
		if refund, _ := res.Object.(map[string]any); refund["amount"] != int64(1500) || len(res.Results) != 4 {
			t.Fatalf("result %+v", res)
		}
	})

	t.Run("an action the intent's state does not allow sends nothing", func(t *testing.T) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"stripe": {Function: "payments-hook", SecretEnv: "HOOK_SECRET"}},
			map[string][]string{"payments-hook-sandbox": {"HOOK_SECRET=whsec_x"}})
		if _, err := s.Act(context.Background(), ActRequest{Provider: "stripe", Action: "expire-hold", Fields: map[string]string{"intent": "pi_missing"}}); err == nil || len(*got) != 0 {
			t.Fatalf("error %v, sent %d", err, len(*got))
		}
	})
}

func TestCatalog(t *testing.T) {
	s, store, _ := newTestSender(t,
		map[string]config.WebhookTarget{
			"twilio": {Function: "sms-hook", SecretEnv: "TOKEN"},
			"stripe": {Function: "payments-hook"},
			"zoom":   {Function: "sms-hook"},
		},
		map[string][]string{"sms-hook": {"TOKEN=t"}, "payments-hook-sandbox": nil})
	store.Add(outbox.Item{Kind: outbox.SMS, To: []string{"+15005550009"}, Meta: map[string]string{"sid": "SM7"}, Payload: json.RawMessage(`{}`)})

	catalog := s.Catalog()

	if len(catalog) != 3 || catalog[0].Provider != "stripe" || catalog[1].Provider != "twilio" || catalog[2].Provider != "zoom" {
		t.Fatalf("providers %+v", catalog)
	}
	if !strings.Contains(catalog[0].Error, "no signing secret") || catalog[1].Error != "" || catalog[1].Target != "sms-hook" || !strings.Contains(catalog[2].Error, "cannot sign zoom") {
		t.Fatalf("errors %q / %q / %q", catalog[0].Error, catalog[1].Error, catalog[2].Error)
	}
	var names []string
	for _, a := range catalog[0].Actions {
		names = append(names, a.Name)
	}
	if !reflect.DeepEqual(names, []string{"event", "refund", "dispute", "close-dispute", "settle", "expire-hold", "raw"}) {
		t.Fatalf("stripe actions %v", names)
	}
	sms := catalog[1].Actions[0].Fields[0]
	if sms.Name != "sms" || sms.Value != "SM7" || !sms.Strict || len(sms.Options) != 1 {
		t.Fatalf("the SMS field is not filled from the outbox: %+v", sms)
	}
}

// TestInvocationLink runs a real function, so it needs node.
func TestInvocationLink(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)
	m, err := lambda.NewManager(lambda.Options{Node: node, DataDir: t.TempDir(), Region: "us-east-2", Account: "000000000000", Environment: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	root, _ := filepath.Abs("../lambda/testdata")
	m.Register(lambda.Spec{Name: "persona-hook-sandbox", Handler: "handlers.echo", TaskRoot: root, Timeout: 10 * time.Second, FunctionURL: true,
		Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "SECRET=s"}})
	urls := &lambda.API{Manager: m}
	srv := httptest.NewServer(http.HandlerFunc(urls.ServeFunctionURL))
	t.Cleanup(srv.Close)
	s, err := New(t.TempDir(), srv.URL, m, outbox.New(10), stripe.New(), map[string]config.WebhookTarget{"persona": {Function: "persona-hook", SecretEnv: "SECRET"}})
	if err != nil {
		t.Fatal(err)
	}

	res := act(t, s, "persona", "inquiry", map[string]string{"status": "completed", "referenceId": "usr1"})

	r := res.Results[0]
	record, ok := m.History.Get(r.Invocation)
	if r.Status != 200 || r.Invocation == "" || !ok || record.Function != "persona-hook-sandbox" || !strings.HasPrefix(record.Source, "function URL") {
		t.Fatalf("result %+v, record %+v", r, record)
	}
	if !strings.Contains(r.Response, "inquiry.completed") {
		t.Fatalf("the function's answer %s", r.Response)
	}
}
