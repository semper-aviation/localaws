// Package stripe is the slice of Stripe the code uses: PaymentIntents and the
// charges they make. It keeps them across restarts and, like Stripe, reports
// their changes as events (sent to the local stripe-webhook-callback
// function), each carrying the object as it was at that moment.
//
// A confirmation token or payment method whose id contains an outcome's name
// (see Outcomes) gets that outcome: "insufficient_funds", "lost_card",
// "stolen_card", "expired_card", "incorrect_cvc" and "processing_error" fail
// like those cards, "decline" is a generic decline and "3ds" needs
// authentication. SetNext picks the next confirmation's outcome instead, for
// Stripe.js's real ctoken_… ids, which cannot carry a name.
//
// A POST with an Idempotency-Key runs once: for 24 hours a repeat gets the
// first answer again, as from Stripe.
package stripe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Intent is a PaymentIntent as Stripe returns it.
type Intent map[string]any

// Charge is a charge as Stripe returns it.
type Charge map[string]any

// API serves /v1/payment_intents.
type API struct {
	mu      sync.Mutex
	intents map[string]Intent
	charges map[string]Charge
	order   []string
	next    string
	// queue holds events not yet given to OnEvent; sending is set while a
	// goroutine is giving them.
	queue   []event
	sending bool
	// OnEvent is called (from a goroutine) for each event Stripe would send,
	// one at a time in the order they happened, with the intent or charge as
	// it was then.
	OnEvent  func(eventType string, object map[string]any)
	OnChange func()

	keysMu sync.Mutex
	keys   map[string]*answer
}

// New returns an empty Stripe.
func New() *API {
	return &API{intents: map[string]Intent{}, charges: map[string]Charge{}, keys: map[string]*answer{}}
}

// Outcomes are what a confirmation can be made to do, most specific first,
// so a token naming "insufficient_funds" is not taken for a generic decline.
var Outcomes = []string{"insufficient_funds", "lost_card", "stolen_card", "expired_card", "incorrect_cvc", "processing_error", "decline", "3ds", "succeed"}

// cardErrors are the outcomes that fail, with Stripe's error code, decline
// code and message for each.
var cardErrors = map[string]struct{ code, declineCode, message string }{
	"insufficient_funds": {"card_declined", "insufficient_funds", "Your card has insufficient funds."},
	"lost_card":          {"card_declined", "lost_card", "Your card was declined."},
	"stolen_card":        {"card_declined", "stolen_card", "Your card was declined."},
	"expired_card":       {"expired_card", "", "Your card has expired."},
	"incorrect_cvc":      {"incorrect_cvc", "", "Your card's security code is incorrect."},
	"processing_error":   {"processing_error", "", "An error occurred while processing your card. Try again in a little bit."},
	"decline":            {"card_declined", "generic_decline", "Your card was declined."},
}

const missingPaymentMethod = "You cannot confirm this PaymentIntent because it's missing a payment method. You can either update the PaymentIntent with a payment method and then confirm it again, or confirm it again directly with a payment method or ConfirmationToken."

var (
	intentPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)$`)
	actionPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)/(capture|cancel|confirm)$`)
)

// reply is the answer to one API request.
type reply struct {
	status int
	body   any
}

// event is one webhook Stripe would send, with its object as it was then.
type event struct {
	kind   string
	object map[string]any
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	values, err := readForm(r)
	if err != nil {
		send(w, failure(http.StatusBadRequest, apiError("invalid_request_error", "", "", "Invalid request body")))
		return
	}
	if e := validate(r.Method, r.URL.Path, values); e != nil {
		send(w, failure(http.StatusBadRequest, e))
		return
	}
	run := func() reply { return a.route(r.Method, r.URL.Path, nest(values)) }
	if key := r.Header.Get("Idempotency-Key"); key != "" && r.Method == http.MethodPost {
		a.idempotent(w, key, r.Method+" "+r.URL.Path+"\n"+values.Encode(), run)
		return
	}
	send(w, run())
}

func (a *API) route(method, path string, params map[string]any) reply {
	switch {
	case path == "/v1/payment_intents" && method == http.MethodPost:
		return a.create(params)
	case path == "/v1/payment_intents" && method == http.MethodGet:
		return reply{http.StatusOK, map[string]any{"object": "list", "data": a.List(), "has_more": false, "url": "/v1/payment_intents"}}
	case intentPath.MatchString(path):
		id := intentPath.FindStringSubmatch(path)[1]
		if method == http.MethodPost {
			return a.update(id, params)
		}
		intent, ok := a.Get(id)
		if !ok {
			return missing(id)
		}
		return reply{http.StatusOK, intent}
	case actionPath.MatchString(path) && method == http.MethodPost:
		m := actionPath.FindStringSubmatch(path)
		return a.action(m[1], m[2], params)
	}
	return failure(http.StatusNotFound, apiError("invalid_request_error", "", "", "Unrecognized request URL ("+method+": "+path+"). localaws emulates PaymentIntents only."))
}

// validate refuses what Stripe refuses before a create or confirm runs (so
// it saves nothing against an idempotency key): an empty string for a
// parameter that cannot be unset, a missing required parameter, a return_url
// that is not a URL, and confirming a new intent with nothing to pay with.
func validate(method, path string, values url.Values) map[string]any {
	if method != http.MethodPost {
		return nil
	}
	create := path == "/v1/payment_intents"
	if m := actionPath.FindStringSubmatch(path); !create && (m == nil || m[2] != "confirm") {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "description" || key == "metadata" || strings.HasPrefix(key, "metadata[") {
			continue
		}
		if slices.Contains(values[key], "") {
			return apiError("invalid_request_error", "parameter_invalid_empty", key, fmt.Sprintf("You passed an empty string for '%[1]s'. We assume empty values are an attempt to unset a parameter; however '%[1]s' cannot be unset. You should remove '%[1]s' from your request or supply a non-empty value.", key))
		}
	}
	if create {
		if amount, err := strconv.ParseInt(values.Get("amount"), 10, 64); err != nil || amount <= 0 {
			return apiError("invalid_request_error", "parameter_missing", "amount", "Missing required param: amount.")
		}
		if values.Get("currency") == "" {
			return apiError("invalid_request_error", "parameter_missing", "currency", "Missing required param: currency.")
		}
	}
	if _, set := values["return_url"]; set && !httpURL(values.Get("return_url")) {
		return apiError("invalid_request_error", "url_invalid", "return_url", "Not a valid URL")
	}
	if create && values.Get("confirm") == "true" && values.Get("payment_method") == "" && values.Get("confirmation_token") == "" {
		return apiError("invalid_request_error", "payment_intent_unexpected_state", "", missingPaymentMethod)
	}
	return nil
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (a *API) create(params map[string]any) reply {
	amount, _ := strconv.ParseInt(str(params["amount"]), 10, 64)
	currency := str(params["currency"])
	id := "pi_" + outbox.NewID(12)
	captureMethod := str(params["capture_method"])
	if captureMethod == "" {
		captureMethod = "automatic"
	}
	intent := Intent{
		"id":                          id,
		"object":                      "payment_intent",
		"amount":                      amount,
		"amount_capturable":           0,
		"amount_received":             0,
		"capture_method":              captureMethod,
		"client_secret":               id + "_secret_" + outbox.NewID(12),
		"confirmation_method":         "automatic",
		"created":                     time.Now().Unix(),
		"currency":                    currency,
		"customer":                    nullable(params["customer"]),
		"description":                 nullable(params["description"]),
		"latest_charge":               nil,
		"last_payment_error":          nil,
		"livemode":                    false,
		"metadata":                    withMetadata(nil, params["metadata"]),
		"next_action":                 nil,
		"payment_method":              nullable(params["payment_method"]),
		"payment_method_types":        []string{"card"},
		"receipt_email":               nullable(params["receipt_email"]),
		"return_url":                  nullable(params["return_url"]),
		"statement_descriptor_suffix": nullable(params["statement_descriptor_suffix"]),
		"status":                      "requires_payment_method",
	}
	if intent["payment_method"] != nil {
		intent["status"] = "requires_confirmation"
	}
	a.mu.Lock()
	events := []event{{"payment_intent.created", clone(intent)}}
	var cardErr map[string]any
	if str(params["confirm"]) == "true" {
		var more []event
		more, cardErr = a.confirmLocked(intent, params)
		events = append(events, more...)
	}
	a.intents[id] = intent
	a.order = append(a.order, id)
	a.queueLocked(events)
	intent = clone(intent)
	a.mu.Unlock()
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s %d %s → %s", id, captureMethod, amount, currency, intent["status"])
	if cardErr != nil {
		return declined(cardErr, intent)
	}
	return reply{http.StatusOK, intent}
}

// confirmLocked attempts the payment. It returns the events that causes and,
// when the card fails, Stripe's card error.
func (a *API) confirmLocked(intent Intent, params map[string]any) ([]event, map[string]any) {
	token, given := str(params["confirmation_token"]), str(params["payment_method"])
	pm, source := str(intent["payment_method"]), token+given
	switch {
	case token != "":
		pm = "pm_" + outbox.NewID(12) // Stripe makes a payment method from the token
	case given != "":
		pm = given
	default:
		source = pm
	}
	if v := str(params["return_url"]); v != "" {
		intent["return_url"] = v
	}
	outcome := a.outcomeLocked(source)
	if outcome == "3ds" {
		intent["status"], intent["payment_method"] = "requires_action", pm
		intent["next_action"] = map[string]any{"type": "redirect_to_url", "redirect_to_url": map[string]any{"url": "https://hooks.stripe.com/localaws/3ds", "return_url": intent["return_url"]}}
		return []event{{"payment_intent.requires_action", clone(intent)}}, nil
	}

	chargeID := "ch_" + outbox.NewID(12)
	charge := Charge{
		"id":              chargeID,
		"object":          "charge",
		"amount":          intent["amount"],
		"amount_captured": 0,
		"amount_refunded": 0,
		"captured":        false,
		"created":         time.Now().Unix(),
		"currency":        intent["currency"],
		"customer":        intent["customer"],
		"description":     intent["description"],
		"failure_code":    nil,
		"failure_message": nil,
		"livemode":        false,
		"metadata":        intent["metadata"],
		"outcome":         map[string]any{"network_status": "approved_by_network", "reason": nil, "risk_level": "normal", "seller_message": "Payment complete.", "type": "authorized"},
		"paid":            true,
		"payment_intent":  intent["id"],
		"payment_method":  pm,
		"refunded":        false,
		"status":          "succeeded",
	}
	a.charges[chargeID] = charge
	intent["latest_charge"], intent["next_action"] = chargeID, nil

	if failed, ok := cardErrors[outcome]; ok {
		reason, seller := failed.declineCode, "The bank did not return any further details with this decline."
		if reason == "" {
			reason = failed.code
		}
		if reason != "generic_decline" {
			seller = "The bank returned the decline code `" + reason + "`."
		}
		charge["status"], charge["paid"] = "failed", false
		charge["failure_code"], charge["failure_message"] = failed.code, failed.message
		charge["outcome"] = map[string]any{"network_status": "declined_by_network", "reason": reason, "risk_level": "normal", "seller_message": seller, "type": "issuer_declined"}
		cardErr := apiError("card_error", failed.code, "", failed.message)
		cardErr["charge"], cardErr["payment_method"] = chargeID, paymentMethod(pm)
		if failed.declineCode != "" {
			cardErr["decline_code"] = failed.declineCode
		}
		// Stripe detaches the failed card; it stays on last_payment_error.
		intent["status"], intent["payment_method"], intent["last_payment_error"] = "requires_payment_method", nil, cardErr
		return []event{{"charge.failed", clone(charge)}, {"payment_intent.payment_failed", clone(intent)}}, cardErr
	}

	intent["payment_method"], intent["last_payment_error"] = pm, nil
	if intent["capture_method"] == "manual" {
		intent["status"], intent["amount_capturable"] = "requires_capture", intent["amount"]
		return []event{{"charge.succeeded", clone(charge)}, {"payment_intent.amount_capturable_updated", clone(intent)}}, nil
	}
	charge["captured"], charge["amount_captured"] = true, intent["amount"]
	intent["status"], intent["amount_received"] = "succeeded", intent["amount"]
	return []event{{"charge.succeeded", clone(charge)}, {"payment_intent.succeeded", clone(intent)}}, nil
}

// outcomeLocked is what a confirmation does: the outcome SetNext chose, used
// up here, else the first one the token or payment method names.
func (a *API) outcomeLocked(source string) string {
	if next := a.next; next != "" {
		a.next = ""
		return next
	}
	for _, o := range Outcomes {
		if strings.Contains(source, o) {
			return o
		}
	}
	return "succeed"
}

// paymentMethod is the card a confirmation used, as a card error shows it.
// Every local card is a test Visa.
func paymentMethod(id string) map[string]any {
	return map[string]any{
		"id":       id,
		"object":   "payment_method",
		"type":     "card",
		"livemode": false,
		"card":     map[string]any{"brand": "visa", "last4": "4242", "exp_month": 12, "exp_year": time.Now().Year() + 3, "country": "US"},
	}
}

// SetNext makes the next confirmation have outcome, whatever its token.
func (a *API) SetNext(outcome string) error {
	if !slices.Contains(Outcomes, outcome) {
		return fmt.Errorf("unknown outcome %q (have %s)", outcome, strings.Join(Outcomes, ", "))
	}
	a.mu.Lock()
	a.next = outcome
	a.mu.Unlock()
	logx.Printf("stripe", "the next confirmation will be %s", outcome)
	return nil
}

// Next is the outcome SetNext chose, or "" once a confirmation has used it.
func (a *API) Next() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.next
}

func (a *API) update(id string, params map[string]any) reply {
	a.mu.Lock()
	intent, ok := a.intents[id]
	if ok {
		for _, key := range []string{"description", "receipt_email", "statement_descriptor_suffix"} {
			if v, set := params[key]; set {
				intent[key] = nullable(v)
			}
		}
		if md, set := params["metadata"]; set {
			intent["metadata"] = withMetadata(intent["metadata"], md)
		}
		intent = clone(intent)
	}
	a.mu.Unlock()
	if !ok {
		return missing(id)
	}
	a.changed()
	return reply{http.StatusOK, intent}
}

func (a *API) action(id, action string, params map[string]any) reply {
	a.mu.Lock()
	intent, ok := a.intents[id]
	if !ok {
		a.mu.Unlock()
		return missing(id)
	}
	status := intent["status"]
	var (
		events  []event
		refusal string
		cardErr map[string]any
	)
	switch action {
	case "capture":
		if status != "requires_capture" {
			refusal = fmt.Sprintf("This PaymentIntent could not be captured because it has a status of %s. Only a PaymentIntent with one of the following statuses may be captured: requires_capture.", status)
			break
		}
		received := intent["amount"]
		if v := str(params["amount_to_capture"]); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				received = n
			}
		}
		intent["status"], intent["amount_capturable"], intent["amount_received"] = "succeeded", 0, received
		if charge, ok := a.charges[str(intent["latest_charge"])]; ok {
			charge["captured"], charge["amount_captured"] = true, received
			events = append(events, event{"charge.captured", clone(charge)})
		}
		events = append(events, event{"payment_intent.succeeded", clone(intent)})
	case "cancel":
		if status == "succeeded" || status == "canceled" {
			refusal = fmt.Sprintf("You cannot cancel this PaymentIntent because it has a status of %s.", status)
			break
		}
		intent["status"], intent["amount_capturable"] = "canceled", 0
		intent["cancellation_reason"] = nullable(params["cancellation_reason"])
		intent["canceled_at"] = time.Now().Unix()
		events = []event{{"payment_intent.canceled", clone(intent)}}
	case "confirm":
		if status != "requires_payment_method" && status != "requires_confirmation" && status != "requires_action" {
			refusal = fmt.Sprintf("This PaymentIntent's status is %s, so it cannot be confirmed.", status)
			break
		}
		if str(params["confirmation_token"]) == "" && str(params["payment_method"]) == "" && str(intent["payment_method"]) == "" {
			refusal = missingPaymentMethod
			break
		}
		events, cardErr = a.confirmLocked(intent, params)
	}
	a.queueLocked(events)
	intent = clone(intent)
	a.mu.Unlock()
	if refusal != "" {
		e := apiError("invalid_request_error", "payment_intent_unexpected_state", "", refusal)
		e["payment_intent"] = intent
		return failure(http.StatusBadRequest, e)
	}
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s → %s", id, action, intent["status"])
	if cardErr != nil {
		return declined(cardErr, intent)
	}
	return reply{http.StatusOK, intent}
}

// queueLocked passes events to OnEvent in a goroutine, after any still
// waiting, so a request's events never overtake an earlier request's.
func (a *API) queueLocked(events []event) {
	if a.OnEvent == nil || len(events) == 0 {
		return
	}
	a.queue = append(a.queue, events...)
	if !a.sending {
		a.sending = true
		go a.deliver()
	}
}

func (a *API) deliver() {
	for {
		a.mu.Lock()
		batch := a.queue
		a.queue = nil
		if len(batch) == 0 {
			a.sending = false
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		for _, e := range batch {
			a.OnEvent(e.kind, e.object)
		}
	}
}

// answer is the first response to an idempotency key.
type answer struct {
	fingerprint string
	at          time.Time
	done        chan struct{} // closed once status and body are set
	status      int
	body        []byte
}

// keyLifetime is how long Stripe remembers an idempotency key.
const keyLifetime = 24 * time.Hour

// idempotent runs a keyed POST once and answers repeats with the same
// parameters from that run. A repeat that arrives while the first is still
// running waits for it: Stripe answers 409 and the SDKs retry, to the same
// effect.
func (a *API) idempotent(w http.ResponseWriter, key, fingerprint string, run func() reply) {
	w.Header().Set("Idempotency-Key", key)
	a.keysMu.Lock()
	for k, ans := range a.keys {
		if time.Since(ans.at) > keyLifetime {
			delete(a.keys, k)
		}
	}
	first, seen := a.keys[key]
	if !seen {
		first = &answer{fingerprint: fingerprint, at: time.Now(), done: make(chan struct{})}
		a.keys[key] = first
	}
	a.keysMu.Unlock()
	if !seen {
		rep := run()
		first.status, first.body = rep.status, rep.encode()
		close(first.done)
		write(w, first.status, first.body)
		return
	}
	if first.fingerprint != fingerprint {
		send(w, failure(http.StatusBadRequest, apiError("idempotency_error", "", "", "Keys for idempotent requests can only be used with the same parameters they were first used with. Try using a key other than '"+key+"' if you meant to execute a different request.")))
		return
	}
	<-first.done
	w.Header().Set("Idempotent-Replayed", "true")
	write(w, first.status, first.body)
}

// Get returns one intent.
func (a *API) Get(id string) (Intent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	intent, ok := a.intents[id]
	return clone(intent), ok
}

// Latest returns the newest intent.
func (a *API) Latest() (Intent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.order) == 0 {
		return nil, false
	}
	return clone(a.intents[a.order[len(a.order)-1]]), true
}

// List returns intents newest first.
func (a *API) List() []Intent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Intent, 0, len(a.order))
	for i := len(a.order) - 1; i >= 0; i-- {
		out = append(out, clone(a.intents[a.order[i]]))
	}
	return out
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// Snapshot persists intents in creation order, then their charges. Restore
// tells them apart by "object", so files saved before charges still load.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]map[string]any, 0, len(a.order)+len(a.charges))
	for _, id := range a.order {
		out = append(out, clone(a.intents[id]))
	}
	ids := make([]string, 0, len(a.charges))
	for id := range a.charges {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, clone(a.charges[id]))
	}
	return out
}

// Restore loads intents and charges saved by Snapshot.
func (a *API) Restore(raw []byte) error {
	var saved []map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, obj := range saved {
		id := str(obj["id"])
		switch {
		case id == "":
		case obj["object"] == "charge":
			a.charges[id] = obj
		default:
			if _, exists := a.intents[id]; !exists {
				a.order = append(a.order, id)
			}
			a.intents[id] = obj
		}
	}
	return nil
}

// Reset forgets every intent, charge, idempotency key and pending outcome.
func (a *API) Reset() {
	a.mu.Lock()
	a.intents, a.charges, a.order, a.next = map[string]Intent{}, map[string]Charge{}, nil, ""
	a.mu.Unlock()
	a.keysMu.Lock()
	a.keys = map[string]*answer{}
	a.keysMu.Unlock()
	a.changed()
}

// readForm reads a request's form body and query string.
func readForm(r *http.Request) (url.Values, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range r.URL.Query() {
		values[k] = v
	}
	return values, nil
}

// nest decodes Stripe's form encoding, where metadata[k]=v and list[0]=v
// (or list[]=v) build nested values.
func nest(values url.Values) map[string]any {
	out := map[string]any{}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		for _, v := range values[key] {
			setPath(out, splitKey(key), v)
		}
	}
	return out
}

func splitKey(key string) []string {
	i := strings.Index(key, "[")
	if i < 0 {
		return []string{key}
	}
	parts := []string{key[:i]}
	for _, seg := range strings.Split(key[i+1:], "[") {
		parts = append(parts, strings.TrimSuffix(seg, "]"))
	}
	return parts
}

func setPath(node map[string]any, path []string, value string) {
	head := path[0]
	if len(path) == 1 {
		node[head] = value
		return
	}
	next := path[1]
	if next == "" || isIndex(next) {
		list, _ := node[head].([]any)
		if len(path) == 2 {
			node[head] = append(list, value)
			return
		}
		node[head] = list
		return
	}
	child, ok := node[head].(map[string]any)
	if !ok {
		child = map[string]any{}
		node[head] = child
	}
	setPath(child, path[1:], value)
}

func isIndex(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// withMetadata applies a metadata parameter to base, as Stripe does: an
// empty value unsets its key, and metadata="" unsets them all. base is
// copied, not changed, because event snapshots share it.
func withMetadata(base, changes any) map[string]any {
	out := map[string]any{}
	set, ok := changes.(map[string]any)
	if !ok {
		return out
	}
	for k, v := range mapOrEmpty(base) {
		out[k] = v
	}
	for k, v := range set {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// clone copies an object's top level, so callers never share the stored map.
func clone[M ~map[string]any](m M) M {
	if m == nil {
		return nil
	}
	out := make(M, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func nullable(v any) any {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return nil
}

func mapOrEmpty(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func missing(id string) reply {
	return failure(http.StatusNotFound, apiError("invalid_request_error", "resource_missing", "intent", "No such payment_intent: '"+id+"'"))
}

// apiError is the object inside Stripe's {"error": …} answers.
func apiError(errType, code, param, message string) map[string]any {
	e := map[string]any{"type": errType, "message": message}
	if code != "" {
		e["code"] = code
		e["doc_url"] = "https://stripe.com/docs/error-codes/" + strings.ReplaceAll(code, "_", "-")
	}
	if param != "" {
		e["param"] = param
	}
	return e
}

func failure(status int, e map[string]any) reply {
	return reply{status, map[string]any{"error": e}}
}

// declined is Stripe's 402 for a card error, with the intent it left.
func declined(cardErr map[string]any, intent Intent) reply {
	e := clone(cardErr)
	e["payment_intent"] = intent
	return failure(http.StatusPaymentRequired, e)
}

func (r reply) encode() []byte {
	raw, _ := json.Marshal(r.body)
	return raw
}

func send(w http.ResponseWriter, r reply) { write(w, r.status, r.encode()) }

func write(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Request-Id", "req_"+outbox.NewID(8))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
