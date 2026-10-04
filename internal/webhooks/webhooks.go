// Package webhooks sends signed provider webhooks to the local webhook
// functions, through their function URLs, so the signature checks run for
// real. localaws.json's webhooks section names each provider's function and
// the variables in its environment that hold the signing secret.
package webhooks

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/sendgrid"
	"github.com/semper-aviation/localaws/internal/stripe"
)

// Providers lists the signing schemes Send knows.
var Providers = []string{"stripe", "twilio", "sendgrid", "persona", "cko", "nylas"}

// Request describes one webhook to send.
type Request struct {
	Provider string          `json:"provider"`
	Event    string          `json:"event"`
	Ref      string          `json:"ref"`
	Body     json.RawMessage `json:"body,omitempty"`
	Function string          `json:"function"`
	// stripe is an event the local Stripe made, sent in place of Body.
	stripe *stripe.Event
}

// Result is the receiving function's answer.
type Result struct {
	Function string `json:"function"`
	Status   int    `json:"status"`
	Response string `json:"response"`
	Event    string `json:"event"`
}

// Sender signs and posts webhooks.
type Sender struct {
	BaseURL     string
	Lambda      *lambda.Manager
	Outbox      *outbox.Store
	Stripe      *stripe.API
	Targets     map[string]config.WebhookTarget
	sendgridKey *ecdsa.PrivateKey
	client      *http.Client
}

// New loads (or creates) the key localaws signs SendGrid events with.
func New(dataDir, baseURL string, manager *lambda.Manager, store *outbox.Store, stripeAPI *stripe.API, targets map[string]config.WebhookTarget) (*Sender, error) {
	key, err := loadKey(filepath.Join(dataDir, "webhooks", "sendgrid-ecdsa.pem"))
	if err != nil {
		return nil, err
	}
	return &Sender{BaseURL: baseURL, Lambda: manager, Outbox: store, Stripe: stripeAPI, Targets: targets, sendgridKey: key, client: &http.Client{Timeout: 15 * time.Minute}}, nil
}

func loadKey(path string) (*ecdsa.PrivateKey, error) {
	if raw, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(raw)
		if block == nil {
			return nil, fmt.Errorf("%s is not PEM", path)
		}
		return x509.ParseECPrivateKey(block.Bytes)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return key, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

// SendGridPublicKey is the base64 DER public key SENDGRID_PUBLIC_KEY holds
// so the sendgrid-webhook-callback function accepts localaws's signatures.
func (s *Sender) SendGridPublicKey() string {
	der, _ := x509.MarshalPKIXPublicKey(&s.sendgridKey.PublicKey)
	return base64.StdEncoding.EncodeToString(der)
}

// Send builds, signs and posts one webhook.
func (s *Sender) Send(ctx context.Context, req Request) (Result, error) {
	if string(bytes.TrimSpace(req.Body)) == "null" {
		req.Body = nil
	}
	if !slices.Contains(Providers, req.Provider) {
		return Result{}, fmt.Errorf("unknown provider %q (have %s)", req.Provider, strings.Join(Providers, ", "))
	}
	target, ok := s.Targets[req.Provider]
	if !ok || target.Function == "" {
		return Result{}, fmt.Errorf("localaws.json has no webhooks.%s.function", req.Provider)
	}
	fn, ok := s.Lambda.Resolve(target.Function)
	if !ok {
		return Result{}, fmt.Errorf("webhooks.%s.function: no function %s", req.Provider, target.Function)
	}
	env := func(key string) string {
		v, _ := s.Lambda.EnvValue(fn, key)
		return v
	}
	secret := env(target.SecretEnv)
	if req.Provider != "sendgrid" && (target.SecretEnv == "" || secret == "") {
		return Result{}, fmt.Errorf("%s has no signing secret: set webhooks.%s.secretEnv to a variable in its environment", fn, req.Provider)
	}
	var (
		body    []byte
		headers = map[string]string{}
		event   = req.Event
		dest    = s.BaseURL + "/lambda-url/" + fn + "/"
		err     error
	)
	switch req.Provider {
	case "stripe":
		body, event, err = s.stripeEvent(req)
		if err == nil {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			headers["Content-Type"] = "application/json"
			// Test-mode events also carry a v0 signature made with a fake
			// secret (https://docs.stripe.com/webhooks#verify-manually).
			headers["Stripe-Signature"] = "t=" + ts + ",v1=" + hmacHex(secret, ts+"."+string(body)) + ",v0=" + hmacHex("localaws_v0", ts+"."+string(body))
		}
	case "twilio":
		var form url.Values
		var statusCallback string
		form, statusCallback, event, err = s.twilioStatus(req)
		if err == nil {
			// Twilio posts to the message's StatusCallback when it has one,
			// else to its Messaging Service's (the function, at the URL in
			// urlEnv), and signs the URL it posted to, query string and all.
			callbackURL := statusCallback
			if callbackURL == "" {
				callbackURL = env(target.URLEnv)
				if callbackURL == "" {
					return Result{}, fmt.Errorf("%s has no callback URL to sign against: set webhooks.twilio.urlEnv", fn)
				}
			} else {
				dest = s.localCallback(fn, callbackURL)
			}
			body = []byte(form.Encode())
			headers["Content-Type"] = "application/x-www-form-urlencoded"
			headers["X-Twilio-Signature"] = twilioSignature(secret, callbackURL, form)
		}
	case "sendgrid":
		body, event, err = s.sendgridEvents(req)
		if err == nil {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			digest := sha256.Sum256(append([]byte(ts), body...))
			sig, signErr := ecdsa.SignASN1(rand.Reader, s.sendgridKey, digest[:])
			if signErr != nil {
				return Result{}, signErr
			}
			headers["Content-Type"] = "application/json"
			headers["X-Twilio-Email-Event-Webhook-Signature"] = base64.StdEncoding.EncodeToString(sig)
			headers["X-Twilio-Email-Event-Webhook-Timestamp"] = ts
		}
	case "persona":
		body = s.bodyOr(req, map[string]any{"data": map[string]any{"type": "event", "id": "evt_" + outbox.NewID(8), "attributes": map[string]any{"name": orDefault(event, "inquiry.completed"), "payload": map[string]any{"data": map[string]any{}}, "created-at": time.Now().UTC().Format(time.RFC3339)}}})
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		headers["Content-Type"] = "application/json"
		headers["Persona-Signature"] = "t=" + ts + ",v1=" + hmacHex(secret, ts+"."+string(body))
	case "cko":
		body = s.bodyOr(req, map[string]any{"id": "evt_" + outbox.NewID(8), "type": orDefault(event, "payment_approved"), "created_on": time.Now().UTC().Format(time.RFC3339), "data": map[string]any{}})
		headers["Content-Type"] = "application/json"
		headers["Cko-Signature"] = hmacHex(secret, string(body))
		if auth := env(target.AuthorizationEnv); target.AuthorizationEnv != "" && auth != "" {
			headers["Authorization"] = auth
		}
	case "nylas":
		body = s.bodyOr(req, map[string]any{"specversion": "1.0", "type": orDefault(event, "message.created"), "source": "/google/emails/realtime", "id": outbox.NewID(10), "time": time.Now().Unix(), "data": map[string]any{"application_id": "localaws", "object": map[string]any{}}})
		headers["Content-Type"] = "application/json"
		headers["X-Nylas-Signature"] = hmacHex(secret, string(body))
	}
	if err != nil {
		return Result{}, err
	}
	return s.post(ctx, fn, dest, body, headers, event)
}

// localCallback is where a callback URL the code chose is delivered: a URL
// on this machine (a localaws hook or function URL, a local server) as it
// is, and any other (the deployed function URL, say) to the configured
// function, keeping its path and query string, since nothing leaves.
func (s *Sender) localCallback(fn, callbackURL string) string {
	u, err := url.Parse(callbackURL)
	if err != nil || u.Host == "" {
		return s.BaseURL + "/lambda-url/" + fn + "/"
	}
	if base, err := url.Parse(s.BaseURL); (err == nil && u.Host == base.Host) || isLoopback(u.Hostname()) {
		return callbackURL
	}
	local := s.BaseURL + "/lambda-url/" + fn + "/" + strings.TrimPrefix(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		local += "?" + u.RawQuery
	}
	return local
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (s *Sender) post(ctx context.Context, fn, dest string, body []byte, headers map[string]string, event string) (Result, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, dest, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	res, err := s.client.Do(httpReq)
	if err != nil {
		return Result{}, err
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return Result{Function: fn, Status: res.StatusCode, Response: string(answer), Event: event}, nil
}

func (s *Sender) bodyOr(req Request, fallback any) []byte {
	if len(req.Body) > 0 {
		return req.Body
	}
	raw, _ := json.Marshal(fallback)
	return raw
}

// StripeEvent sends one automatic event whose data.object is the intent or
// charge as it was when the event happened.
func (s *Sender) StripeEvent(ctx context.Context, e stripe.Event) (Result, error) {
	return s.Send(ctx, Request{Provider: "stripe", Event: e.Type, stripe: &e})
}

func (s *Sender) stripeEvent(req Request) ([]byte, string, error) {
	eventType := orDefault(req.Event, "payment_intent.succeeded")
	var object any
	data := map[string]any{}
	request := map[string]any{"id": nil, "idempotency_key": nil}
	switch {
	case req.stripe != nil:
		object = req.stripe.Object
		if req.stripe.PreviousAttributes != nil {
			data["previous_attributes"] = req.stripe.PreviousAttributes
		}
		// The request that caused the event; null ids mean Stripe acted alone.
		if id := req.stripe.RequestID; id != "" {
			request["id"] = id
		}
		if key := req.stripe.IdempotencyKey; key != "" {
			request["idempotency_key"] = key
		}
	case len(req.Body) > 0:
		if err := json.Unmarshal(req.Body, &object); err != nil {
			return nil, "", fmt.Errorf("body must be the event's data.object as JSON: %w", err)
		}
	case req.Ref != "" && req.Ref != "latest":
		intent, ok := s.Stripe.Get(req.Ref)
		if !ok {
			return nil, "", fmt.Errorf("no PaymentIntent %s in the local Stripe", req.Ref)
		}
		object = intent
	default:
		intent, ok := s.Stripe.Latest()
		if !ok {
			return nil, "", errors.New("the local Stripe has no PaymentIntent yet; pass --body with the event's data.object")
		}
		object = intent
	}
	data["object"] = object
	event := map[string]any{
		"id":               "evt_" + outbox.NewID(12),
		"object":           "event",
		"api_version":      "2024-06-20",
		"created":          time.Now().Unix(),
		"data":             data,
		"livemode":         false,
		"pending_webhooks": 1,
		"request":          request,
		"type":             eventType,
	}
	raw, err := json.Marshal(event)
	return raw, eventType, err
}

// twilioStatus builds a status callback for a captured SMS, and returns the
// StatusCallback the message was sent with ("" for none).
func (s *Sender) twilioStatus(req Request) (url.Values, string, string, error) {
	status := orDefault(req.Event, "delivered")
	item, ok := s.Outbox.Find(outbox.SMS, req.Ref, "sid")
	if !ok {
		return nil, "", "", errors.New("no captured SMS to report on; send one first or pass its SID")
	}
	form := url.Values{}
	form.Set("MessageSid", item.Meta["sid"])
	form.Set("SmsSid", item.Meta["sid"])
	form.Set("MessageStatus", status)
	form.Set("SmsStatus", status)
	form.Set("AccountSid", item.Meta["accountSid"])
	if svc := item.Meta["messagingServiceSid"]; svc != "" {
		form.Set("MessagingServiceSid", svc)
	}
	// A Messaging Service picks the sender; a send from a number keeps it.
	from := "+15005550006"
	if item.From != "" && !strings.HasPrefix(item.From, "MG") {
		from = item.From
	}
	form.Set("From", from)
	if len(item.To) > 0 {
		form.Set("To", item.To[0])
	}
	form.Set("ApiVersion", "2010-04-01")
	if status == "failed" || status == "undelivered" {
		form.Set("ErrorCode", "30006")
	}
	// The carrier's delivery receipt date, YYMMDDhhmm:
	// https://www.twilio.com/docs/messaging/guides/track-outbound-message-status
	if status == "delivered" || status == "undelivered" {
		form.Set("RawDlrDoneDate", time.Now().UTC().Format("0601021504"))
	}
	s.Outbox.Update(item.ID, map[string]string{"status": status})
	return form, item.Meta["statusCallback"], status, nil
}

// twilioSignature is Twilio's X-Twilio-Signature: HMAC-SHA1 of the URL
// followed by each POST parameter name and value, sorted by name.
func twilioSignature(token, callbackURL string, form url.Values) string {
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(callbackURL)
	for _, k := range keys {
		for _, v := range form[k] {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	mac := hmac.New(sha1.New, []byte(token))
	mac.Write([]byte(b.String()))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Sender) sendgridEvents(req Request) ([]byte, string, error) {
	eventType := orDefault(req.Event, "delivered")
	if len(req.Body) > 0 {
		return req.Body, eventType, nil
	}
	item, ok := s.Outbox.Find(outbox.Mail, req.Ref, "")
	if !ok {
		return nil, "", errors.New("no captured email to report on; send one first or pass its message id")
	}
	var mail sendgrid.Mail
	_ = json.Unmarshal(item.Payload, &mail)
	now := time.Now().Unix()
	var events []map[string]any
	// One event per recipient, carrying that recipient's personalization's
	// custom args with their JSON types, as SendGrid reports them.
	for _, rcpt := range mail.EventRecipients() {
		e := map[string]any{}
		for k, v := range rcpt.Args {
			e[k] = v
		}
		e["email"] = rcpt.Email
		e["timestamp"] = now
		e["event"] = eventType
		e["sg_event_id"] = outbox.NewID(11)
		e["sg_message_id"] = item.ID + ".filterdrecv-localaws-0"
		// Engagement events come from the recipient, not the mail server.
		if eventType != "open" && eventType != "click" && eventType != "unsubscribe" {
			e["smtp-id"] = "<" + item.ID + "@localaws>"
		}
		if len(mail.Categories) > 0 {
			e["category"] = mail.Categories
		}
		for k, v := range sendgridEventFields[eventType] {
			e[k] = v
		}
		events = append(events, e)
	}
	raw, err := json.Marshal(events)
	return raw, eventType, err
}

// sendgridEventFields are the fields each event type adds, with the example
// values from https://www.twilio.com/docs/sendgrid/for-developers/tracking-events/event.
// A dropped event has a reason and status but, unlike a bounce, no type.
var sendgridEventFields = map[string]map[string]any{
	"delivered": {"response": "250 OK"},
	"deferred":  {"response": "400 try again later", "attempt": "1"},
	"bounce":    {"reason": "500 unknown recipient", "status": "5.0.0", "type": "bounce", "bounce_classification": "Invalid Address"},
	"dropped":   {"reason": "Bounced Address", "status": "5.0.0"},
	"open":      {"sg_machine_open": false, "useragent": "localaws", "ip": "127.0.0.1"},
	"click":     {"url": "https://example.com/", "url_offset": map[string]any{"index": 0, "type": "html"}, "useragent": "localaws", "ip": "127.0.0.1"},
}

func hmacHex(secret, message string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
