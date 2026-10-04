// Package stripe is the slice of Stripe the code uses: PaymentIntents. It
// keeps intents across restarts and, like Stripe, reports their changes as
// events (sent to the local stripe-webhook-callback function).
//
// A confirmation token or payment method containing "decline" fails like a
// declined card; one containing "3ds" needs authentication (requires_action).
package stripe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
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

// API serves /v1/payment_intents.
type API struct {
	mu      sync.Mutex
	intents map[string]Intent
	order   []string
	// OnEvent is called (in a goroutine) for each event Stripe would send.
	OnEvent  func(eventType string, object Intent)
	OnChange func()
}

// New returns an empty Stripe.
func New() *API { return &API{intents: map[string]Intent{}} }

var (
	intentPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)$`)
	actionPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)/(capture|cancel|confirm)$`)
)

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	params, err := parseForm(r)
	if err != nil {
		stripeError(w, http.StatusBadRequest, "invalid_request_error", "", "Invalid request body", nil)
		return
	}
	switch {
	case r.URL.Path == "/v1/payment_intents" && r.Method == http.MethodPost:
		a.create(w, params)
	case r.URL.Path == "/v1/payment_intents" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": a.List(), "has_more": false, "url": "/v1/payment_intents"})
	case intentPath.MatchString(r.URL.Path):
		id := intentPath.FindStringSubmatch(r.URL.Path)[1]
		if r.Method == http.MethodPost {
			a.update(w, id, params)
			return
		}
		intent, ok := a.Get(id)
		if !ok {
			missing(w, id)
			return
		}
		writeJSON(w, http.StatusOK, intent)
	case actionPath.MatchString(r.URL.Path) && r.Method == http.MethodPost:
		m := actionPath.FindStringSubmatch(r.URL.Path)
		a.action(w, m[1], m[2], params)
	default:
		stripeError(w, http.StatusNotFound, "invalid_request_error", "", "Unrecognized request URL ("+r.Method+": "+r.URL.Path+"). localaws emulates PaymentIntents only.", nil)
	}
}

func (a *API) create(w http.ResponseWriter, params map[string]any) {
	amount, err := strconv.ParseInt(str(params["amount"]), 10, 64)
	if err != nil || amount <= 0 {
		stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: amount.", nil)
		return
	}
	currency := str(params["currency"])
	if currency == "" {
		stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing", "Missing required param: currency.", nil)
		return
	}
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
		"metadata":                    mapOrEmpty(params["metadata"]),
		"next_action":                 nil,
		"payment_method":              nullable(params["payment_method"]),
		"payment_method_types":        []string{"card"},
		"receipt_email":               nullable(params["receipt_email"]),
		"return_url":                  nullable(params["return_url"]),
		"statement_descriptor_suffix": nullable(params["statement_descriptor_suffix"]),
		"status":                      "requires_payment_method",
	}
	events := []string{"payment_intent.created"}
	confirm := str(params["confirm"]) == "true"
	source := str(params["confirmation_token"]) + str(params["payment_method"])
	if confirm {
		events = append(events, a.confirmLocked(intent, source)...)
	} else if str(params["payment_method"]) != "" {
		intent["status"] = "requires_confirmation"
	}
	a.mu.Lock()
	a.intents[id] = intent
	a.order = append(a.order, id)
	intent = clone(intent)
	a.mu.Unlock()
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s %d %s → %s", id, captureMethod, amount, currency, intent["status"])
	a.emit(events, intent)
	if intent["status"] == "requires_payment_method" && confirm {
		stripeError(w, http.StatusPaymentRequired, "card_error", "card_declined", "Your card was declined.", intent)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

// confirmLocked applies a confirmation and returns the events it causes.
func (a *API) confirmLocked(intent Intent, source string) []string {
	intent["payment_method"] = "pm_" + outbox.NewID(12)
	amount := intent["amount"]
	switch {
	case strings.Contains(source, "decline"):
		intent["status"] = "requires_payment_method"
		intent["last_payment_error"] = map[string]any{"type": "card_error", "code": "card_declined", "decline_code": "generic_decline", "message": "Your card was declined."}
		return []string{"payment_intent.payment_failed"}
	case strings.Contains(source, "3ds"):
		intent["status"] = "requires_action"
		intent["next_action"] = map[string]any{"type": "redirect_to_url", "redirect_to_url": map[string]any{"url": "https://hooks.stripe.com/localaws/3ds", "return_url": intent["return_url"]}}
		return []string{"payment_intent.requires_action"}
	case intent["capture_method"] == "manual":
		intent["status"] = "requires_capture"
		intent["amount_capturable"] = amount
		intent["latest_charge"] = "ch_" + outbox.NewID(12)
		return []string{"payment_intent.amount_capturable_updated"}
	default:
		intent["status"] = "succeeded"
		intent["amount_received"] = amount
		intent["latest_charge"] = "ch_" + outbox.NewID(12)
		return []string{"payment_intent.succeeded"}
	}
}

func (a *API) update(w http.ResponseWriter, id string, params map[string]any) {
	a.mu.Lock()
	intent, ok := a.intents[id]
	if ok {
		for _, key := range []string{"description", "receipt_email", "statement_descriptor_suffix"} {
			if v, set := params[key]; set {
				intent[key] = v
			}
		}
		if md, set := params["metadata"].(map[string]any); set {
			merged := mapOrEmpty(intent["metadata"])
			for k, v := range md {
				merged[k] = v
			}
			intent["metadata"] = merged
		}
		intent = clone(intent)
	}
	a.mu.Unlock()
	if !ok {
		missing(w, id)
		return
	}
	a.changed()
	writeJSON(w, http.StatusOK, intent)
}

func (a *API) action(w http.ResponseWriter, id, action string, params map[string]any) {
	a.mu.Lock()
	intent, ok := a.intents[id]
	if !ok {
		a.mu.Unlock()
		missing(w, id)
		return
	}
	status := intent["status"]
	var events []string
	var failure string
	switch action {
	case "capture":
		if status != "requires_capture" {
			failure = fmt.Sprintf("This PaymentIntent could not be captured because it has a status of %s. Only a PaymentIntent with one of the following statuses may be captured: requires_capture.", status)
			break
		}
		received := intent["amount"]
		if v := str(params["amount_to_capture"]); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				received = n
			}
		}
		intent["status"], intent["amount_capturable"], intent["amount_received"] = "succeeded", 0, received
		events = []string{"payment_intent.succeeded"}
	case "cancel":
		if status == "succeeded" || status == "canceled" {
			failure = fmt.Sprintf("You cannot cancel this PaymentIntent because it has a status of %s.", status)
			break
		}
		intent["status"], intent["amount_capturable"] = "canceled", 0
		intent["cancellation_reason"] = nullable(params["cancellation_reason"])
		intent["canceled_at"] = time.Now().Unix()
		events = []string{"payment_intent.canceled"}
	case "confirm":
		if status != "requires_payment_method" && status != "requires_confirmation" && status != "requires_action" {
			failure = fmt.Sprintf("This PaymentIntent's status is %s, so it cannot be confirmed.", status)
			break
		}
		events = a.confirmLocked(intent, str(params["confirmation_token"])+str(params["payment_method"]))
	}
	intent = clone(intent)
	a.mu.Unlock()
	if failure != "" {
		stripeError(w, http.StatusBadRequest, "invalid_request_error", "payment_intent_unexpected_state", failure, intent)
		return
	}
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s → %s", id, action, intent["status"])
	a.emit(events, intent)
	writeJSON(w, http.StatusOK, intent)
}

func (a *API) emit(events []string, intent Intent) {
	if a.OnEvent == nil {
		return
	}
	snapshot := clone(intent)
	go func() {
		for _, e := range events {
			a.OnEvent(e, snapshot)
		}
	}()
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

// Snapshot persists intents in creation order.
func (a *API) Snapshot() any { return a.listOldestFirst() }

func (a *API) listOldestFirst() []Intent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Intent, 0, len(a.order))
	for _, id := range a.order {
		out = append(out, clone(a.intents[id]))
	}
	return out
}

// Restore loads intents saved by Snapshot.
func (a *API) Restore(raw []byte) error {
	var saved []Intent
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, intent := range saved {
		id := str(intent["id"])
		if id == "" {
			continue
		}
		if _, exists := a.intents[id]; !exists {
			a.order = append(a.order, id)
		}
		a.intents[id] = intent
	}
	return nil
}

// Reset forgets every intent.
func (a *API) Reset() {
	a.mu.Lock()
	a.intents, a.order = map[string]Intent{}, nil
	a.mu.Unlock()
	a.changed()
}

// parseForm decodes Stripe's form encoding, where metadata[k]=v and
// list[0]=v (or list[]=v) build nested values.
func parseForm(r *http.Request) (map[string]any, error) {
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
	return out, nil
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

// clone copies an intent's top level, so callers never share the stored map.
func clone(intent Intent) Intent {
	if intent == nil {
		return nil
	}
	out := Intent{}
	for k, v := range intent {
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

func missing(w http.ResponseWriter, id string) {
	stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "No such payment_intent: '"+id+"'", nil)
}

func stripeError(w http.ResponseWriter, status int, errType, code, message string, intent Intent) {
	body := map[string]any{"type": errType, "message": message}
	if code != "" {
		body["code"] = code
	}
	if intent != nil {
		body["payment_intent"] = intent
		if code == "card_declined" {
			body["decline_code"] = "generic_decline"
		}
	}
	w.Header().Set("Request-Id", "req_"+outbox.NewID(8))
	writeJSON(w, status, map[string]any{"error": body})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
