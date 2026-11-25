// Package webhooks sends signed provider webhooks to the local webhook
// functions, through their function URLs, so the signature checks run for
// real. localaws.json's webhooks section names each provider's function and
// the variables in its environment that hold the signing secret; a provider
// whose webhooks reach an API route instead (Plaid) names its local URL.
//
// Each provider's body is built the way the provider builds it, from what the
// local fakes hold (a PaymentIntent, a captured mail or SMS, a Persona
// inquiry, a queued Plaid transfer event). events.go describes the actions
// the dashboard, TUI and CLI offer on top of Send.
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
	"encoding/base32"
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
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/dineup"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/persona"
	"github.com/semper-aviation/localaws/internal/plaid"
	"github.com/semper-aviation/localaws/internal/sendgrid"
	"github.com/semper-aviation/localaws/internal/stripe"
)

// Providers lists the signing schemes Send knows.
var Providers = []string{"stripe", "twilio", "sendgrid", "persona", "cko", "nylas", "plaid", "dineup"}

// Request describes one webhook to send.
type Request struct {
	Provider string          `json:"provider"`
	Event    string          `json:"event"`
	Ref      string          `json:"ref"`
	Body     json.RawMessage `json:"body,omitempty"`
	Function string          `json:"function"`
	// Fields are the provider's options for the body it builds (see the
	// actions in events.go): an SMS's ErrorCode, a SendGrid bounce's reason,
	// a Persona inquiry's status and person, a Checkout.com payment.
	Fields map[string]string `json:"fields,omitempty"`
	// stripe is an event the local Stripe made, sent in place of Body.
	stripe *stripe.Event
}

// Result is the receiver's answer. Function is the function that received
// the webhook and Invocation its invocation; Target is the URL a webhook to
// an API route (Plaid) went to.
type Result struct {
	Function   string `json:"function"`
	Target     string `json:"target,omitempty"`
	Invocation string `json:"invocation,omitempty"`
	Status     int    `json:"status"`
	Response   string `json:"response"`
	Event      string `json:"event"`
}

// Sender signs and posts webhooks.
type Sender struct {
	BaseURL string
	Lambda  *lambda.Manager
	Outbox  *outbox.Store
	Stripe  *stripe.API
	Persona *persona.API
	Plaid   *plaid.API
	Targets map[string]config.WebhookTarget
	// AppEnv looks up a variable the way the app sees it (the env files,
	// then the shell), for a urlEnv that names no function's variable.
	AppEnv func(string) string
	// LocalHosts are other host names that count as this machine, such as
	// Docker Compose service names localaws shares a network with.
	LocalHosts  []string
	sendgridKey *ecdsa.PrivateKey
	client      *http.Client

	ckoMu       sync.Mutex
	ckoPayments map[string]*ckoPayment
	ckoOrder    []string

	// Nylas holds the messages Nylas notifications are about.
	Nylas *nylas.Store
	// DineUp holds the flights DineUp deliveries are about.
	DineUp *dineup.API
	// NylasApps are localaws.json's nylas.applications: an application with
	// a function of its own gets the notifications about its grants.
	NylasApps map[string]config.NylasApplication
}

// New loads (or creates) the keys localaws signs SendGrid events and Plaid
// webhooks with.
func New(dataDir, baseURL string, manager *lambda.Manager, store *outbox.Store, stripeAPI *stripe.API, targets map[string]config.WebhookTarget) (*Sender, error) {
	key, err := loadKey(filepath.Join(dataDir, "webhooks", "sendgrid-ecdsa.pem"))
	if err != nil {
		return nil, err
	}
	plaidAPI, err := plaid.New(dataDir)
	if err != nil {
		return nil, err
	}
	return &Sender{
		BaseURL: baseURL, Lambda: manager, Outbox: store, Stripe: stripeAPI, Persona: persona.New(), Plaid: plaidAPI, Targets: targets,
		AppEnv: os.Getenv, sendgridKey: key, client: &http.Client{Timeout: 15 * time.Minute}, ckoPayments: map[string]*ckoPayment{},
	}, nil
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
	if req.Provider == "plaid" {
		return s.sendPlaid(ctx, req, target, ok)
	}
	// where names the target's place in localaws.json, for the errors.
	where := "webhooks." + req.Provider
	nylasApp := ""
	if req.Provider == "nylas" {
		// A Nylas application with a function of its own gets the
		// notifications about its grants.
		nylasApp = s.nylasApplication(req)
		if app, has := s.NylasApps[nylasApp]; has && app.Function != "" {
			target, ok = config.WebhookTarget{Function: app.Function, SecretEnv: app.SecretEnv}, true
			where = "nylas.applications." + nylasApp
		}
	}
	if !ok || target.Function == "" {
		return Result{}, fmt.Errorf("localaws.json has no %s.function", where)
	}
	fn, ok := s.Lambda.Resolve(target.Function)
	if !ok {
		return Result{}, fmt.Errorf("%s.function: no function %s", where, target.Function)
	}
	env := func(key string) string {
		v, _ := s.Lambda.EnvValue(fn, key)
		return v
	}
	started := time.Now()
	secret := env(target.SecretEnv)
	if req.Provider != "sendgrid" && (target.SecretEnv == "" || secret == "") {
		return Result{}, fmt.Errorf("%s has no signing secret: set %s.secretEnv to a variable in its environment", fn, where)
	}
	if req.Provider == "nylas" {
		var err error
		if secret, err = applicationSecret(secret, nylasApp); err != nil {
			return Result{}, fmt.Errorf("%s: %s %w", fn, target.SecretEnv, err)
		}
	}
	var (
		body    []byte
		headers = map[string]string{}
		event   = req.Event
		dest    = s.BaseURL + "/lambda-url/" + fn + "/"
		err     error
		// marker is a header value unique to this webhook, to find the
		// invocation it started.
		marker string
		// nylasMessage is the stored message a Nylas notification is about.
		nylasMessage string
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
			marker = headers["Stripe-Signature"]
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
			marker = headers["X-Twilio-Signature"]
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
			marker = headers["X-Twilio-Email-Event-Webhook-Signature"]
		}
	case "persona":
		body, event, err = s.personaEvent(req)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		headers["Content-Type"] = "application/json"
		headers["Persona-Signature"] = "t=" + ts + ",v1=" + hmacHex(secret, ts+"."+string(body))
		marker = headers["Persona-Signature"]
	case "cko":
		body, event, err = s.ckoEvent(req)
		headers["Content-Type"] = "application/json"
		headers["Cko-Signature"] = hmacHex(secret, string(body))
		marker = headers["Cko-Signature"]
		if auth := env(target.AuthorizationEnv); target.AuthorizationEnv != "" && auth != "" {
			headers["Authorization"] = auth
		}
	case "dineup":
		var delivery string
		body, event, delivery, err = s.dineupEvent(req)
		// DineUp signs "<t>.<raw body>" and gives each attempt a new t; the
		// receiver refuses one more than five minutes from its own clock.
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		headers["Content-Type"] = "application/json"
		headers["DineUp-Signature"] = "t=" + ts + ",v1=" + hmacHex(secret, ts+"."+string(body))
		if delivery != "" {
			headers["DineUp-Delivery"] = delivery
		}
		marker = headers["DineUp-Signature"]
	case "nylas":
		body, event, nylasMessage, err = s.nylasEvent(req)
		headers["Content-Type"] = "application/json"
		headers["X-Nylas-Signature"] = hmacHex(secret, string(body))
		marker = headers["X-Nylas-Signature"]
	}
	if err != nil {
		return Result{}, err
	}
	res, err := s.post(ctx, dest, body, headers, event)
	res.Function = fn
	// A function URL names its invocation in x-amzn-RequestId; a webhook that
	// went elsewhere (a hook that forwarded it) is matched in the history.
	if err == nil && res.Invocation == "" && strings.HasPrefix(dest, s.BaseURL+"/lambda-url/") {
		res.Invocation = s.invocationOf(fn, marker, started)
	}
	if err == nil && req.Provider == "nylas" {
		s.recordNylas(body, nylasMessage, res)
	}
	return res, err
}

// invocationOf finds the invocation a webhook started: the newest of fn's
// since it was sent whose event carries marker (its signature), else the
// newest since then.
func (s *Sender) invocationOf(fn, marker string, since time.Time) string {
	fallback := ""
	for _, r := range s.Lambda.History.List(fn, 20, false) {
		if r.Enqueued.Before(since) {
			break
		}
		if marker != "" && strings.Contains(r.Request, marker) {
			return r.ID
		}
		if fallback == "" {
			fallback = r.ID
		}
	}
	return fallback
}

// destination is the URL a target's webhooks are posted to: urlEnv's value
// when the env files or the environment set it (so a container can point
// them elsewhere), else url.
func (s *Sender) destination(t config.WebhookTarget) string {
	if t.URLEnv != "" && s.AppEnv != nil {
		if v := s.AppEnv(t.URLEnv); v != "" {
			return v
		}
	}
	return t.URL
}

// sendPlaid posts a Plaid webhook to the local API route that receives it,
// with the Plaid-Verification JWT Plaid signs it with.
func (s *Sender) sendPlaid(ctx context.Context, req Request, target config.WebhookTarget, configured bool) (Result, error) {
	dest := s.destination(target)
	if !configured || dest == "" {
		return Result{}, errors.New("localaws.json has no webhooks.plaid.url (or a urlEnv the env files set): the local URL of the route that receives Plaid webhooks")
	}
	u, err := url.Parse(dest)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return Result{}, fmt.Errorf("webhooks.plaid: %q is not a URL", dest)
	}
	// Nothing leaves this machine.
	if base, _ := url.Parse(s.BaseURL); !s.isLocal(u.Hostname()) && (base == nil || u.Host != base.Host) {
		return Result{}, fmt.Errorf("webhooks.plaid: %s is not on this machine; localaws only posts to local URLs", u.Host)
	}
	event := orDefault(req.Event, "TRANSFER_EVENTS_UPDATE")
	body := s.bodyOr(req, map[string]any{"webhook_type": plaidWebhookType(event), "webhook_code": event, "environment": "sandbox"})
	jwt, err := s.Plaid.Sign(body, time.Now())
	if err != nil {
		return Result{}, err
	}
	res, err := s.post(ctx, dest, body, map[string]string{"Content-Type": "application/json", "Plaid-Verification": jwt}, event)
	res.Target = dest
	return res, err
}

// plaidWebhookType is the webhook_type of a webhook_code.
func plaidWebhookType(code string) string {
	switch {
	case strings.HasPrefix(code, "TRANSFER_"), strings.HasPrefix(code, "RECURRING_"):
		return "TRANSFER"
	case code == "SYNC_UPDATES_AVAILABLE", strings.HasSuffix(code, "_UPDATE"):
		return "TRANSACTIONS"
	}
	return "ITEM"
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
	if base, err := url.Parse(s.BaseURL); (err == nil && u.Host == base.Host) || s.isLocal(u.Hostname()) {
		return callbackURL
	}
	local := s.BaseURL + "/lambda-url/" + fn + "/" + strings.TrimPrefix(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		local += "?" + u.RawQuery
	}
	return local
}

func (s *Sender) isLocal(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || slices.Contains(s.LocalHosts, strings.ToLower(host))
}

func (s *Sender) post(ctx context.Context, dest string, body []byte, headers map[string]string, event string) (Result, error) {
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
	return Result{Status: res.StatusCode, Response: string(answer), Event: event, Invocation: res.Header.Get("x-amzn-RequestId")}, nil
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
	if !slices.Contains(TwilioStatuses, status) {
		return nil, "", "", fmt.Errorf("status %q is not one of %s", status, strings.Join(TwilioStatuses, ", "))
	}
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
		code := orDefault(req.Fields["errorCode"], "30006")
		if _, known := TwilioErrorCodes[code]; !known {
			return nil, "", "", fmt.Errorf("errorCode %s is not one of Twilio's delivery error codes (%s)", code, strings.Join(sortedKeys(TwilioErrorCodes), ", "))
		}
		form.Set("ErrorCode", code)
	}
	// The carrier's delivery receipt date, YYMMDDhhmm:
	// https://www.twilio.com/docs/messaging/guides/track-outbound-message-status
	if status == "delivered" || status == "undelivered" {
		form.Set("RawDlrDoneDate", time.Now().UTC().Format("0601021504"))
	}
	s.Outbox.Update(item.ID, map[string]string{"status": status})
	return form, item.Meta["statusCallback"], status, nil
}

// TwilioStatuses are the statuses a status callback reports
// (https://www.twilio.com/docs/messaging/api/message-resource#message-status-values).
var TwilioStatuses = []string{"queued", "sending", "sent", "delivered", "undelivered", "failed", "read"}

// TwilioErrorCodes are the delivery errors a failed or undelivered message
// reports (https://www.twilio.com/docs/api/errors).
var TwilioErrorCodes = map[string]string{
	"30001": "Queue overflow",
	"30002": "Account suspended",
	"30003": "Unreachable destination handset",
	"30004": "Message blocked",
	"30005": "Unknown destination handset",
	"30006": "Landline or unreachable carrier",
	"30007": "Message filtered",
	"30008": "Unknown error",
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

// SendGridEvents are the event types SendGrid's Event Webhook posts
// (https://www.twilio.com/docs/sendgrid/for-developers/tracking-events/event).
var SendGridEvents = []string{"processed", "delivered", "deferred", "bounce", "dropped", "open", "click", "spamreport", "unsubscribe", "group_unsubscribe"}

// engagement events come from the recipient, not the mail server, so they
// carry no smtp-id.
var engagement = []string{"open", "click", "spamreport", "unsubscribe", "group_unsubscribe"}

func (s *Sender) sendgridEvents(req Request) ([]byte, string, error) {
	eventType := orDefault(req.Event, "delivered")
	if len(req.Body) > 0 {
		return req.Body, eventType, nil
	}
	if !slices.Contains(SendGridEvents, eventType) {
		return nil, "", fmt.Errorf("event %q is not one of %s", eventType, strings.Join(SendGridEvents, ", "))
	}
	item, ok := s.Outbox.Find(outbox.Mail, req.Ref, "")
	if !ok {
		return nil, "", errors.New("no captured email to report on; send one first or pass its message id")
	}
	var mail sendgrid.Mail
	_ = json.Unmarshal(item.Payload, &mail)
	fields, err := sendgridFields(eventType, req.Fields)
	if err != nil {
		return nil, "", err
	}
	only := strings.ToLower(strings.TrimSpace(req.Fields["recipient"]))
	now := time.Now().Unix()
	var events []map[string]any
	// One event per recipient, carrying that recipient's personalization's
	// custom args with their JSON types, as SendGrid reports them.
	for i, rcpt := range mail.EventRecipients() {
		if only != "" && strings.ToLower(rcpt.Email) != only {
			continue
		}
		e := map[string]any{}
		for k, v := range rcpt.Args {
			e[k] = v
		}
		e["email"] = rcpt.Email
		e["timestamp"] = now
		e["event"] = eventType
		e["sg_event_id"] = sendgridEventID()
		e["sg_message_id"] = sendgridMessageID(item.ID, i)
		if !slices.Contains(engagement, eventType) {
			e["smtp-id"] = "<" + item.ID + "@localaws>"
		}
		if len(mail.Categories) > 0 {
			e["category"] = mail.Categories
		}
		for k, v := range fields {
			e[k] = v
		}
		events = append(events, e)
	}
	if len(events) == 0 {
		return nil, "", fmt.Errorf("%s was not sent to %s", item.ID, req.Fields["recipient"])
	}
	raw, err := json.Marshal(events)
	return raw, eventType, err
}

// sendgridMessageID is a recipient's sg_message_id: SendGrid sends each
// recipient its own message, named by the X-Message-Id the send answered
// with and a suffix of the filter that handled it, so every event about one
// recipient carries the same id and no two recipients share one.
func sendgridMessageID(messageID string, recipient int) string {
	sum := sha256.Sum256([]byte(messageID + "/" + strconv.Itoa(recipient)))
	return fmt.Sprintf("%s.filterdrecv-localaws-%s-%d", messageID, hex.EncodeToString(sum[:4]), recipient)
}

// sendgridEventID looks like SendGrid's: 22 URL-safe base64 characters.
func sendgridEventID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// SendGridBounceClassifications are a bounce's bounce_classification values.
var SendGridBounceClassifications = []string{"Invalid Address", "Technical", "Content", "Reputation", "Frequency or Volume Too High", "Mailbox Unavailable", "Unclassified"}

// sendgridFields are the fields an event type adds, with the example values
// from SendGrid's event reference, overridden by the request's fields
// (reason, status, response, attempt, type and bounceClassification for
// bounces, url for clicks, asmGroupId for group unsubscribes). A dropped
// event has a reason and status but, unlike a bounce, no type.
func sendgridFields(eventType string, given map[string]string) (map[string]any, error) {
	const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)"
	url := orDefault(given["url"], "https://example.com/")
	out := map[string]any{}
	switch eventType {
	case "delivered":
		out["response"] = orDefault(given["response"], "250 OK")
	case "deferred":
		out["response"] = orDefault(given["response"], "400 try again later")
		out["attempt"] = orDefault(given["attempt"], "1")
	case "bounce":
		kind := orDefault(given["type"], "bounce")
		if kind != "bounce" && kind != "blocked" {
			return nil, fmt.Errorf("a bounce's type is bounce or blocked, not %q", kind)
		}
		class := orDefault(given["bounceClassification"], "Invalid Address")
		if !slices.Contains(SendGridBounceClassifications, class) {
			return nil, fmt.Errorf("bounceClassification %q is not one of %s", class, strings.Join(SendGridBounceClassifications, ", "))
		}
		out["reason"] = orDefault(given["reason"], "500 unknown recipient")
		out["status"] = orDefault(given["status"], "5.0.0")
		out["type"], out["bounce_classification"] = kind, class
	case "dropped":
		out["reason"] = orDefault(given["reason"], "Bounced Address")
		out["status"] = orDefault(given["status"], "5.0.0")
	case "open":
		out["sg_machine_open"] = given["machineOpen"] == "true"
		out["useragent"], out["ip"] = userAgent, "203.0.113.10"
	case "click":
		out["url"], out["url_offset"] = url, map[string]any{"index": 0, "type": "html"}
		out["useragent"], out["ip"] = userAgent, "203.0.113.10"
	case "group_unsubscribe":
		group, err := strconv.Atoi(orDefault(given["asmGroupId"], "1"))
		if err != nil {
			return nil, fmt.Errorf("asmGroupId %q is not a number", given["asmGroupId"])
		}
		out["asm_group_id"], out["url"] = group, url
		out["useragent"], out["ip"] = userAgent, "203.0.113.10"
	}
	return out, nil
}

// personaEvent builds a Persona event from the request's fields (kind,
// status, referenceId, updatedAt, inflection and the inquiry's or case's
// field values, by their Persona names), recording the inquiry or case in
// the local Persona so the API that fetches it sees the same values. Ref
// names an inquiry or case to move on; Event (inquiry.completed) may stand in
// for kind and status.
func (s *Sender) personaEvent(req Request) ([]byte, string, error) {
	if len(req.Body) > 0 {
		return req.Body, orDefault(req.Event, "inquiry.completed"), nil
	}
	in := persona.Input{ID: orDefault(req.Fields["id"], req.Ref), Fields: map[string]string{}}
	if in.ID == "latest" {
		in.ID = ""
	}
	in.Kind, in.Status = persona.EventInput(req.Event)
	for k, v := range req.Fields {
		switch k {
		case "kind":
			if v != "" {
				in.Kind = v
			}
		case "status":
			if v != "" {
				in.Status = v
			}
		case "referenceId":
			in.ReferenceID = v
		case "updatedAt":
			in.UpdatedAt = v
		case "inflection":
			in.Inflection = v
		case "id":
		default:
			in.Fields[k] = v
		}
	}
	if in.Kind == "" {
		in.Kind = "inquiry"
	}
	return s.Persona.Simulate(in)
}

// CKOEvents are the Checkout.com payment events the simulator builds
// (https://www.checkout.com/docs/developer-resources/webhooks/webhook-event-types).
var CKOEvents = []string{"payment_approved", "payment_pending", "payment_declined", "payment_captured", "payment_capture_declined", "payment_refunded", "payment_refund_declined", "payment_voided", "payment_void_declined", "payment_expired", "payment_canceled"}

// CKODeclines are response codes a declined payment or action reports
// (https://www.checkout.com/docs/developer-resources/codes/api-response-codes).
var CKODeclines = map[string]string{
	"20005": "Declined - Do Not Honour",
	"20012": "Invalid Transaction",
	"20014": "Invalid Card Number",
	"20051": "Insufficient Funds",
	"20054": "Expired Card",
	"20059": "Suspected Fraud",
	"20062": "Restricted Card",
}

// ckoPayment is what the simulator remembers of a Checkout.com payment, so
// its later events (captured after approved) carry the same id, amount and
// metadata and the right balances.
type ckoPayment struct {
	ID, Currency, Reference, Email string
	Metadata                       map[string]any
	Authorized, Captured           int64
	Refunded, Voided               int64
	Source                         map[string]any
	Customer                       string
}

// ckoEvent builds a Checkout.com payment event. Fields: paymentId (empty for
// a new payment, else one sent before), amount (minor units), currency,
// reference, customerEmail, responseCode (for a decline), metadata (a JSON
// object) and one field per webhooks.cko.metadataFields name.
func (s *Sender) ckoEvent(req Request) ([]byte, string, error) {
	eventType := orDefault(req.Event, "payment_approved")
	if len(req.Body) > 0 {
		return req.Body, eventType, nil
	}
	if !slices.Contains(CKOEvents, eventType) {
		return nil, "", fmt.Errorf("event %q is not one of %s", eventType, strings.Join(CKOEvents, ", "))
	}
	f := req.Fields
	id := orDefault(f["paymentId"], req.Ref)
	s.ckoMu.Lock()
	defer s.ckoMu.Unlock()
	if id == "latest" && len(s.ckoOrder) > 0 {
		id = s.ckoOrder[len(s.ckoOrder)-1]
	}
	p, known := s.ckoPayments[id]
	if id != "" && !known && !strings.HasPrefix(id, "pay_") {
		return nil, "", fmt.Errorf("a Checkout.com payment id starts pay_, not %q", id)
	}
	if !known {
		if id == "" || id == "latest" {
			id = "pay_" + ckoID()
		}
		p = &ckoPayment{ID: id, Currency: "USD", Metadata: map[string]any{}, Customer: "cus_" + ckoID(), Reference: "ORD-" + strings.ToUpper(outbox.NewID(4)),
			Source: map[string]any{"id": "src_" + ckoID(), "type": "card", "expiry_month": 12, "expiry_year": time.Now().Year() + 3, "scheme": "Visa", "last4": "4242", "fingerprint": strings.ToUpper(outbox.NewID(32)), "bin": "424242", "card_type": "CREDIT", "card_category": "CONSUMER", "issuer_country": "US"}}
	}
	// By default an action covers what is left for it.
	amount := p.Authorized
	switch eventType {
	case "payment_captured", "payment_capture_declined":
		amount = p.Authorized - p.Captured - p.Voided
	case "payment_refunded", "payment_refund_declined":
		amount = p.Captured - p.Refunded
	}
	if v := f["amount"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, "", fmt.Errorf("amount %q is not a positive whole number of minor units (12345 is 123.45)", v)
		}
		amount = n
	}
	if amount == 0 {
		amount = 10000
	}
	if v := f["currency"]; v != "" {
		p.Currency = strings.ToUpper(v)
	}
	if v := f["reference"]; v != "" {
		p.Reference = v
	}
	if v := f["customerEmail"]; v != "" {
		p.Email = v
	}
	if raw := strings.TrimSpace(f["metadata"]); raw != "" {
		var extra map[string]any
		if err := json.Unmarshal([]byte(raw), &extra); err != nil {
			return nil, "", fmt.Errorf("metadata must be a JSON object: %w", err)
		}
		for k, v := range extra {
			p.Metadata[k] = v
		}
	}
	for _, name := range s.Targets["cko"].MetadataFields {
		if v, set := f[name]; set && v != "" {
			p.Metadata[name] = v
		}
	}
	declineCode := orDefault(f["responseCode"], "20051")
	if _, ok := CKODeclines[declineCode]; !ok && strings.HasSuffix(eventType, "declined") {
		return nil, "", fmt.Errorf("responseCode %s is not one of %s", declineCode, strings.Join(sortedKeys(CKODeclines), ", "))
	}

	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	data := map[string]any{
		"id": p.ID, "action_id": "act_" + ckoID(), "amount": amount, "currency": p.Currency, "reference": p.Reference,
		"processed_on": now, "metadata": p.Metadata,
	}
	approved := func() {
		data["response_code"], data["response_summary"] = "10000", "Approved"
	}
	declined := func() {
		data["response_code"], data["response_summary"] = declineCode, CKODeclines[declineCode]
	}
	customer := map[string]any{"id": p.Customer}
	if p.Email != "" {
		customer["email"] = p.Email
	}
	switch eventType {
	case "payment_approved":
		p.Authorized = amount
		approved()
		data["auth_code"], data["payment_type"], data["scheme_id"] = "770687", "Regular", outbox.NewID(8)
		data["source"], data["customer"], data["risk"] = p.Source, customer, map[string]any{"flagged": false, "score": 0}
		data["processing"] = map[string]any{"acquirer_transaction_id": outbox.NewID(10), "retrieval_reference_number": outbox.NewID(6)}
	case "payment_pending":
		p.Authorized = amount
		delete(data, "action_id")
		data["source"], data["customer"] = p.Source, customer
	case "payment_declined":
		p.Authorized = amount
		declined()
		data["source"], data["customer"], data["payment_type"] = p.Source, customer, "Regular"
	case "payment_captured":
		if known && amount > p.Authorized-p.Captured-p.Voided {
			return nil, "", fmt.Errorf("%s has %d left to capture, not %d", p.ID, p.Authorized-p.Captured-p.Voided, amount)
		}
		p.Authorized = max(p.Authorized, amount)
		p.Captured += amount
		approved()
	case "payment_refunded":
		if !known {
			// A payment made elsewhere (the API, against Checkout.com):
			// take it as captured in full.
			p.Authorized, p.Captured = amount, amount
		}
		if amount > p.Captured-p.Refunded {
			return nil, "", fmt.Errorf("%s has %d captured and not refunded, not %d", p.ID, p.Captured-p.Refunded, amount)
		}
		p.Refunded += amount
		approved()
	case "payment_voided":
		if p.Captured > 0 {
			return nil, "", fmt.Errorf("%s has captures; refund it instead of voiding it", p.ID)
		}
		p.Authorized = max(p.Authorized, amount)
		p.Voided = p.Authorized
		data["amount"] = p.Authorized
		approved()
	case "payment_capture_declined", "payment_refund_declined", "payment_void_declined":
		declined()
	case "payment_expired", "payment_canceled":
		delete(data, "action_id")
	}
	if p.Authorized > 0 {
		data["balances"] = map[string]any{
			"total_authorized": p.Authorized, "total_voided": p.Voided, "available_to_void": max(p.Authorized-p.Captured-p.Voided, 0),
			"total_captured": p.Captured, "available_to_capture": max(p.Authorized-p.Captured-p.Voided, 0),
			"total_refunded": p.Refunded, "available_to_refund": p.Captured - p.Refunded,
		}
	}
	if !known {
		s.ckoPayments[p.ID] = p
		s.ckoOrder = append(s.ckoOrder, p.ID)
	}
	const api = "https://api.sandbox.checkout.com"
	eventID := "evt_" + ckoID()
	event := map[string]any{
		"id": eventID, "type": eventType, "version": "1.0.33", "created_on": now, "data": data,
		"_links": map[string]any{
			"self":            map[string]any{"href": api + "/workflows/events/" + eventID},
			"subject":         map[string]any{"href": api + "/workflows/events/subject/" + p.ID},
			"payment":         map[string]any{"href": api + "/payments/" + p.ID},
			"payment_actions": map[string]any{"href": api + "/payments/" + p.ID + "/actions"},
		},
	}
	raw, err := json.Marshal(event)
	return raw, eventType, err
}

// ckoPaymentsList is the payments sent so far, newest first.
func (s *Sender) ckoPaymentsList() []ckoPayment {
	s.ckoMu.Lock()
	defer s.ckoMu.Unlock()
	out := make([]ckoPayment, 0, len(s.ckoOrder))
	for i := len(s.ckoOrder) - 1; i >= 0; i-- {
		out = append(out, *s.ckoPayments[s.ckoOrder[i]])
	}
	return out
}

// ckoID is Checkout.com's 26-character lower-case base32 id suffix.
func ckoID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))[:26]
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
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
