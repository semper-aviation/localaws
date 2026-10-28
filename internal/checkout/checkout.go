// Package checkout is the slice of Checkout.com's unified payments API a card
// checkout calls: Flow payment sessions and their submit, payments (a hold or
// a charge, by session or by a saved card), their captures, incremental
// authorizations, voids and refunds, the payment search a holds report reads,
// card tokens, instruments (saved cards) and customers.
//
// Outcomes follow Checkout.com's sandbox: an amount whose last two digits are
// a decline code's (05, 12, 14, 51, 54, 59, 62) is declined with that code
// (https://www.checkout.com/docs/developer-resources/testing/simulate-response-codes).
// A card or Flow's session data can also name the outcome ("decline",
// "insufficient_funds", a response code such as 20051), and Next queues
// outcomes for the payments to come.
//
// Not covered: 3D Secure (every payment is decided at once), Estimated
// authorizations' expiry, and the webhooks the real service sends (the
// webhook simulator sends them by hand).
package checkout

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Prefix is where the server mounts the fake; an intercepted request keeps
// its own path after it.
const Prefix = "/_checkout"

// Declines are the response codes the sandbox answers for an amount ending in
// the code's last two digits, and what each one says.
var Declines = map[string]string{
	"20005": "Declined - Do not honour",
	"20012": "Invalid Transaction",
	"20014": "Invalid card number",
	"20051": "Insufficient Funds",
	"20054": "Expired Card",
	"20059": "Suspected Fraud",
	"20062": "Restricted Card",
}

// Outcomes are the names Next, a card token and session data accept besides
// a response code.
var Outcomes = map[string]string{
	"approve":            "10000",
	"decline":            "20005",
	"do_not_honor":       "20005",
	"invalid_card":       "20014",
	"insufficient_funds": "20051",
	"expired_card":       "20054",
	"fraud":              "20059",
	"restricted_card":    "20062",
}

const approved = "10000"

// authorizationLife is how long a hold stays open before the issuer lets it
// lapse, as Checkout.com reports it in expires_on.
const authorizationLife = 7 * 24 * time.Hour

// obj is a Checkout.com object as the API returns it.
type obj map[string]any

func (o obj) str(k string) string { s, _ := o[k].(string); return s }

func (o obj) num(k string) int64 {
	switch v := o[k].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return 0
}

func (o obj) child(k string) obj {
	m, _ := o[k].(map[string]any)
	if m == nil {
		if mm, ok := o[k].(obj); ok {
			return mm
		}
	}
	return obj(m)
}

// store is everything the fake remembers. Callers hold API.mu.
type store struct {
	Sessions    map[string]obj  `json:"sessions"`
	Payments    map[string]obj  `json:"payments"`
	Order       []string        `json:"order"`
	Tokens      map[string]obj  `json:"tokens"`
	Instruments map[string]obj  `json:"instruments"`
	Customers   map[string]obj  `json:"customers"`
	Keys        map[string]idem `json:"idempotencyKeys"`
	Next        []string        `json:"next"`
}

// idem is what a Cko-Idempotency-Key first answered.
type idem struct {
	Fingerprint string          `json:"fingerprint"`
	Status      int             `json:"status"`
	Body        json.RawMessage `json:"body"`
}

func newStore() *store {
	return &store{Sessions: map[string]obj{}, Payments: map[string]obj{}, Tokens: map[string]obj{}, Instruments: map[string]obj{}, Customers: map[string]obj{}, Keys: map[string]idem{}}
}

// API is the fake's state and HTTP surface.
type API struct {
	mu       sync.Mutex
	s        *store
	now      func() time.Time
	OnChange func()
}

// New starts an empty Checkout.com.
func New() *API { return &API{s: newStore(), now: time.Now} }

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// --- errors (https://api-reference.checkout.com/#section/Errors)

type apiError struct {
	status int
	body   obj
}

func (e *apiError) Error() string { return fmt.Sprint(e.body["error_type"], e.body["error_codes"]) }

func invalid(codes ...string) *apiError {
	return &apiError{422, obj{"request_id": newID(""), "error_type": "request_invalid", "error_codes": codes}}
}

func notFound() *apiError { return &apiError{404, nil} }

func notAllowed(code string) *apiError {
	return &apiError{403, obj{"request_id": newID(""), "error_type": "action_not_allowed", "error_codes": []string{code}}}
}

// ServeHTTP answers Checkout.com's API under Prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	auth := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if auth == "" || !(strings.HasPrefix(auth, "sk_") || strings.HasPrefix(auth, "pk_")) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// A public key may only make card tokens, as the real service enforces.
	if strings.HasPrefix(auth, "pk_") && !(r.Method == http.MethodPost && strings.Trim(path, "/") == "tokens") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	status, body := a.Call(r.Method, path, r.URL.Query(), raw, r.Header.Get("Cko-Idempotency-Key"))
	if body == nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// Call runs one API call without a key, as ServeHTTP and localaws's own
// tools do. A nil body is an empty answer.
func (a *API) Call(method, path string, query url.Values, body []byte, key string) (int, []byte) {
	if query == nil {
		query = url.Values{}
	}
	var params obj
	if method == http.MethodPost || method == http.MethodPatch || method == http.MethodPut {
		if strings.TrimSpace(string(body)) == "" {
			params = obj{}
		} else if err := json.Unmarshal(body, &params); err != nil || params == nil {
			return 422, mustJSON(invalid("request_body_malformed").body)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var fp string
	if key != "" && method == http.MethodPost {
		fp = fingerprint(path, body)
		if prev, ok := a.s.Keys[key]; ok {
			if prev.Fingerprint != fp {
				return 409, mustJSON(obj{"request_id": newID(""), "error_type": "request_invalid", "error_codes": []string{"idempotency_key_reused"}})
			}
			return prev.Status, prev.Body
		}
	}
	status, out, mutated, aerr := a.route(method, path, query, params)
	if aerr != nil {
		if aerr.body == nil {
			return aerr.status, nil
		}
		return aerr.status, mustJSON(aerr.body)
	}
	var encoded []byte
	if out != nil {
		encoded = mustJSON(out)
	}
	if fp != "" {
		a.s.Keys[key] = idem{Fingerprint: fp, Status: status, Body: encoded}
		mutated = true
	}
	if mutated {
		a.changed()
	}
	return status, encoded
}

func (a *API) route(method, path string, q url.Values, p obj) (int, any, bool, *apiError) {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	n := len(seg)
	is := func(parts ...string) bool {
		if len(parts) != n {
			return false
		}
		for i, part := range parts {
			if part != "*" && part != seg[i] {
				return false
			}
		}
		return true
	}
	get, post, patch, del := method == http.MethodGet, method == http.MethodPost, method == http.MethodPatch, method == http.MethodDelete
	now := a.now().UTC()
	switch {
	case post && is("payment-sessions", "complete"):
		return a.completeSession(p)
	case post && is("payment-sessions"):
		return a.createSession(p, now)
	case post && is("payment-sessions", "*", "submit"):
		return a.submitSession(seg[1], p, now)

	case post && is("payments", "search"):
		return a.search(p)
	case post && is("payments"):
		return a.requestPayment(p, now)
	case get && is("payments"):
		return a.listByReference(q)
	case get && is("payments", "*"):
		if pay := a.s.Payments[seg[1]]; pay != nil {
			return 200, a.view(pay, now), false, nil
		}
		return 0, nil, false, notFound()
	case get && is("payments", "*", "actions"):
		if pay := a.s.Payments[seg[1]]; pay != nil {
			return 200, pay["actions"], false, nil
		}
		return 0, nil, false, notFound()
	case post && is("payments", "*", "authorizations"):
		return a.increment(seg[1], p, now)
	case post && is("payments", "*", "captures"):
		return a.capture(seg[1], p, now)
	case post && is("payments", "*", "voids"):
		return a.void(seg[1], p, now)
	case post && is("payments", "*", "refunds"):
		return a.refund(seg[1], p, now)

	case post && is("tokens"):
		return a.createToken(p, now)
	case post && is("instruments"):
		return a.createInstrument(p, now)
	case get && is("instruments", "*"):
		if in := a.s.Instruments[seg[1]]; in != nil {
			return 200, a.instrumentView(in), false, nil
		}
		return 0, nil, false, notFound()
	case patch && is("instruments", "*"):
		return a.updateInstrument(seg[1], p)
	case del && is("instruments", "*"):
		return a.deleteInstrument(seg[1])
	case get && is("customers", "*"):
		if c := a.customer(seg[1]); c != nil {
			return 200, a.customerView(c), false, nil
		}
		return 0, nil, false, notFound()
	}
	return 0, nil, false, notFound()
}

// --- payment sessions (Flow)

func (a *API) createSession(p obj, now time.Time) (int, any, bool, *apiError) {
	var codes []string
	if _, ok := p["amount"].(float64); !ok {
		codes = append(codes, "amount_required")
	} else if p.num("amount") < 0 {
		codes = append(codes, "amount_invalid")
	}
	if p.str("currency") == "" {
		codes = append(codes, "currency_required")
	}
	if p.child("billing").child("address").str("country") == "" {
		codes = append(codes, "billing_address_country_required")
	}
	if p.str("success_url") == "" {
		codes = append(codes, "success_url_required")
	}
	if p.str("failure_url") == "" {
		codes = append(codes, "failure_url_required")
	}
	if p.str("processing_channel_id") == "" {
		codes = append(codes, "processing_channel_id_required")
	}
	if len(codes) > 0 {
		return 0, nil, false, invalid(codes...)
	}
	id := "ps_" + newID("")
	session := obj{"id": id, "created_on": stamp(now), "request": p}
	a.s.Sessions[id] = session
	return 201, obj{
		"id":                     id,
		"payment_session_token":  randomFrom(alphanumeric, 120),
		"payment_session_secret": "pss_" + newUUID(),
		"_links":                 obj{"self": obj{"href": "https://api.sandbox.checkout.com/payment-sessions/" + id}},
	}, true, nil
}

// submitSession is Flow's submit: it authorizes (or charges) the card the
// session data carries, for the amount and on the terms the session was made
// with. The data is opaque from the real Flow; here it can name an outcome.
func (a *API) submitSession(id string, p obj, now time.Time) (int, any, bool, *apiError) {
	session := a.s.Sessions[id]
	if session == nil {
		return 0, nil, false, notFound()
	}
	data := p.str("session_data")
	if data == "" {
		return 0, nil, false, invalid("session_data_required")
	}
	if session.str("payment_id") != "" {
		return 0, nil, false, invalid("payment_session_already_submitted")
	}
	req := session.child("request")
	card := cardFrom(data)
	pay := a.newPayment(req, card, a.outcome(data, req.num("amount")), now)
	pay["payment_session_id"] = id
	session["payment_id"] = pay.str("id")
	status := "Approved"
	if !pay["approved"].(bool) {
		status = "Declined"
	}
	return 201, obj{"id": pay.str("id"), "status": status, "type": "card"}, true, nil
}

// completeSession answers the payment a submitted session made.
func (a *API) completeSession(p obj) (int, any, bool, *apiError) {
	session := a.s.Sessions[p.str("session_id")]
	if session == nil {
		return 0, nil, false, invalid("payment_session_id_invalid")
	}
	pay := a.s.Payments[session.str("payment_id")]
	if pay == nil {
		return 0, nil, false, invalid("payment_session_not_submitted")
	}
	return 201, obj{"id": pay.str("id"), "payment_id": pay.str("id"), "status": pay.str("status")}, false, nil
}

// --- payments

// requestPayment is POST /payments: a saved card (source id), a card token or
// a customer's default card, charged or held.
func (a *API) requestPayment(p obj, now time.Time) (int, any, bool, *apiError) {
	source := p.child("source")
	var card obj
	switch source.str("type") {
	case "id":
		in := a.s.Instruments[source.str("id")]
		if in == nil {
			return 0, nil, false, invalid("source_id_invalid")
		}
		card = in
	case "token":
		tok := a.s.Tokens[source.str("token")]
		if tok == nil || tok["used"] == true {
			return 0, nil, false, invalid("token_invalid")
		}
		tok["used"] = true
		card = tok
	case "customer":
		c := a.customer(source.str("id"))
		if c == nil || a.s.Instruments[c.str("default")] == nil {
			return 0, nil, false, invalid("customer_source_invalid")
		}
		card = a.s.Instruments[c.str("default")]
	default:
		return 0, nil, false, invalid("source_type_required")
	}
	if _, ok := p["amount"].(float64); !ok || p.num("amount") < 0 {
		return 0, nil, false, invalid("amount_invalid")
	}
	if p.str("currency") == "" {
		return 0, nil, false, invalid("currency_required")
	}
	pay := a.newPayment(p, card, a.outcome(card.str("outcome"), p.num("amount")), now)
	return 201, a.view(pay, now), true, nil
}

// newPayment authorizes, and when the request asks to capture, captures.
func (a *API) newPayment(req, card obj, code string, now time.Time) obj {
	id := "pay_" + newID("")
	ok := code == approved
	capture := true
	if c, set := req["capture"].(bool); set {
		capture = c
	}
	authType := req.str("authorization_type")
	if authType == "" {
		authType = "Final"
	}
	pay := obj{
		"id": id, "requested_on": stamp(now), "amount": req.num("amount"), "currency": req.str("currency"),
		"reference": req["reference"], "description": req["description"], "payment_type": orDefault(req.str("payment_type"), "Regular"),
		"authorization_type": authType, "approved": ok, "response_code": code, "response_summary": summary(code),
		"source": obj{"id": card.str("instrument"), "type": "card", "scheme": card.str("scheme"), "last4": card.str("last4"), "bin": card.str("bin"),
			"expiry_month": card.num("expiry_month"), "expiry_year": card.num("expiry_year"), "card_type": "CREDIT", "issuer_country": "US"},
		"customer":              a.customerFor(customerRef(req, card)),
		"metadata":              snakeKeys(req.child("metadata")),
		"processing_channel_id": req["processing_channel_id"],
		"authorized":            int64(0), "captured": int64(0), "refunded": int64(0), "voided": int64(0),
		"actions": []any{},
	}
	if src := pay.child("source"); src.str("id") == "" {
		src["id"] = "src_" + newID("")
	}
	a.s.Payments[id] = pay
	a.s.Order = append(a.s.Order, id)
	if !ok {
		pay["status"] = "Declined"
		a.action(pay, "Authorization", req.num("amount"), code, req["reference"], nil, now)
		return pay
	}
	pay["status"] = "Authorized"
	pay["authorized"] = req.num("amount")
	pay["expires_on"] = stamp(now.Add(authorizationLife))
	a.action(pay, "Authorization", req.num("amount"), code, req["reference"], nil, now)
	if capture {
		pay["captured"] = req.num("amount")
		pay["status"] = "Captured"
		delete(pay, "expires_on")
		a.action(pay, "Capture", req.num("amount"), approved, req["reference"], nil, now)
	}
	return pay
}

func (a *API) action(pay obj, typ string, amount int64, code string, ref any, metadata obj, now time.Time) string {
	id := "act_" + newID("")
	act := obj{"id": id, "type": typ, "processed_on": stamp(now), "amount": amount, "approved": code == approved, "response_code": code, "response_summary": summary(code), "reference": ref}
	if len(metadata) > 0 {
		act["metadata"] = metadata
	}
	// Newest first, as GET /payments/{id}/actions lists them.
	pay["actions"] = append([]any{act}, pay["actions"].([]any)...)
	return id
}

// view is a payment as GET /payments/{id} returns it.
func (a *API) view(pay obj, now time.Time) obj {
	out := obj{}
	for k, v := range pay {
		switch k {
		case "authorized", "captured", "refunded", "voided", "actions", "payment_session_id", "final":
			continue
		}
		out[k] = v
	}
	out["balances"] = balances(pay)
	out["_links"] = obj{"self": obj{"href": "https://api.sandbox.checkout.com/payments/" + pay.str("id")}, "actions": obj{"href": "https://api.sandbox.checkout.com/payments/" + pay.str("id") + "/actions"}}
	return out
}

func balances(pay obj) obj {
	auth, capt, ref, void := pay.num("authorized"), pay.num("captured"), pay.num("refunded"), pay.num("voided")
	open := auth - capt - void
	if pay["final"] == true || open < 0 {
		open = 0
	}
	toVoid := int64(0)
	if capt == 0 {
		toVoid = open
	}
	return obj{"total_authorized": auth, "total_captured": capt, "total_refunded": ref, "total_voided": void,
		"available_to_capture": open, "available_to_refund": capt - ref, "available_to_void": toVoid}
}

func (a *API) increment(id string, p obj, now time.Time) (int, any, bool, *apiError) {
	pay := a.s.Payments[id]
	if pay == nil {
		return 0, nil, false, notFound()
	}
	if pay.str("status") != "Authorized" {
		return 0, nil, false, notAllowed("payment_status_invalid")
	}
	if pay.str("authorization_type") != "Estimated" {
		return 0, nil, false, invalid("incremental_authorization_not_supported")
	}
	amount := p.num("amount")
	if amount <= 0 {
		return 0, nil, false, invalid("amount_invalid")
	}
	code := a.outcome("", amount)
	if code == approved {
		pay["authorized"] = pay.num("authorized") + amount
		pay["amount"] = pay.num("authorized")
		pay["expires_on"] = stamp(now.Add(authorizationLife))
	}
	actionID := a.action(pay, "Authorization", amount, code, p["reference"], nil, now)
	return 201, obj{"action_id": actionID, "amount": pay.num("authorized"), "approved": code == approved, "status": "Authorized",
		"response_code": code, "response_summary": summary(code), "expires_on": pay["expires_on"], "balances": balances(pay), "reference": pay["reference"]}, true, nil
}

func (a *API) capture(id string, p obj, now time.Time) (int, any, bool, *apiError) {
	pay := a.s.Payments[id]
	if pay == nil {
		return 0, nil, false, notFound()
	}
	open := balances(pay).num("available_to_capture")
	if (pay.str("status") != "Authorized" && pay.str("status") != "Partially Captured") || open == 0 {
		return 0, nil, false, notAllowed("capture_not_allowed")
	}
	amount := open
	if _, set := p["amount"]; set {
		amount = p.num("amount")
	}
	if amount <= 0 || amount > open {
		return 0, nil, false, invalid("amount_exceeds_balance")
	}
	pay["captured"] = pay.num("captured") + amount
	if p.str("capture_type") == "Final" || amount == open {
		pay["final"] = true
		pay["status"] = "Captured"
		delete(pay, "expires_on")
	} else {
		pay["status"] = "Partially Captured"
	}
	actionID := a.action(pay, "Capture", amount, approved, p["reference"], p.child("metadata"), now)
	return 202, actionAccepted(actionID, p["reference"], id), true, nil
}

func (a *API) void(id string, p obj, now time.Time) (int, any, bool, *apiError) {
	pay := a.s.Payments[id]
	if pay == nil {
		return 0, nil, false, notFound()
	}
	if pay.str("status") != "Authorized" {
		return 0, nil, false, notAllowed("void_not_allowed")
	}
	amount := balances(pay).num("available_to_void")
	pay["voided"] = pay.num("voided") + amount
	pay["status"] = "Voided"
	delete(pay, "expires_on")
	actionID := a.action(pay, "Void", amount, approved, p["reference"], p.child("metadata"), now)
	return 202, actionAccepted(actionID, p["reference"], id), true, nil
}

func (a *API) refund(id string, p obj, now time.Time) (int, any, bool, *apiError) {
	pay := a.s.Payments[id]
	if pay == nil {
		return 0, nil, false, notFound()
	}
	refundable := balances(pay).num("available_to_refund")
	if refundable == 0 {
		return 0, nil, false, notAllowed("refund_not_allowed")
	}
	amount := refundable
	if _, set := p["amount"]; set {
		amount = p.num("amount")
	}
	if amount <= 0 || amount > refundable {
		return 0, nil, false, invalid("refund_amount_exceeds_balance")
	}
	pay["refunded"] = pay.num("refunded") + amount
	if amount == refundable && pay.num("captured") == pay.num("refunded") {
		pay["status"] = "Refunded"
	} else {
		pay["status"] = "Partially Refunded"
	}
	actionID := a.action(pay, "Refund", amount, approved, p["reference"], p.child("metadata"), now)
	return 202, actionAccepted(actionID, p["reference"], id), true, nil
}

func actionAccepted(actionID string, ref any, payID string) obj {
	out := obj{"action_id": actionID, "_links": obj{"payment": obj{"href": "https://api.sandbox.checkout.com/payments/" + payID}}}
	if ref != nil {
		out["reference"] = ref
	}
	return out
}

// listByReference is GET /payments?reference=…, newest first.
func (a *API) listByReference(q url.Values) (int, any, bool, *apiError) {
	ref := q.Get("reference")
	if ref == "" {
		return 0, nil, false, invalid("reference_required")
	}
	limit, skip := atoiOr(q.Get("limit"), 10), atoiOr(q.Get("skip"), 0)
	var all []any
	now := a.now().UTC()
	for i := len(a.s.Order) - 1; i >= 0; i-- {
		if pay := a.s.Payments[a.s.Order[i]]; pay.str("reference") == ref {
			all = append(all, a.view(pay, now))
		}
	}
	return 200, obj{"limit": limit, "skip": skip, "total_count": len(all), "data": window(all, skip, limit)}, false, nil
}

// searchTerm is one field:'value' of a search query.
var searchTerm = regexp.MustCompile(`^\s*([a-z_]+)\s*:\s*(?:'([^']*)'|"([^"]*)"|(\S+))\s*$`)

// search is POST /payments/search: AND-joined field:'value' terms over id,
// status, reference, currency and amount, newest first, paged by a next link.
func (a *API) search(p obj) (int, any, bool, *apiError) {
	query := p.str("query")
	type term struct{ field, value string }
	var terms []term
	if strings.TrimSpace(query) != "" {
		for _, part := range regexp.MustCompile(`(?i)\s+AND\s+`).Split(query, -1) {
			m := searchTerm.FindStringSubmatch(part)
			if m == nil {
				return 0, nil, false, invalid("query_invalid")
			}
			value := m[2] + m[3] + m[4]
			switch m[1] {
			case "id", "status", "reference", "currency", "amount":
			default:
				return 0, nil, false, invalid("query_invalid")
			}
			terms = append(terms, term{m[1], value})
		}
	}
	limit := int(p.num("limit"))
	if limit <= 0 {
		limit = 10
	}
	offset := atoiOr(fmt.Sprint(p["offset"]), 0)
	now := a.now().UTC()
	var all []any
	for i := len(a.s.Order) - 1; i >= 0; i-- {
		pay := a.s.Payments[a.s.Order[i]]
		match := true
		for _, t := range terms {
			if fmt.Sprint(pay[t.field]) != t.value {
				match = false
			}
		}
		if match {
			v := a.view(pay, now)
			delete(v, "balances")
			all = append(all, v)
		}
	}
	out := obj{"data": window(all, offset, limit)}
	if offset+limit < len(all) {
		out["_links"] = obj{"next": obj{"href": fmt.Sprintf("https://api.sandbox.checkout.com/payments/search?offset=%d", offset+limit)}}
	}
	return 200, out, false, nil
}

// --- cards: tokens, instruments, customers

// Test cards by number, as Checkout.com's sandbox lists them; any other
// number of 12 to 19 digits is a Visa.
var schemes = []struct{ prefix, scheme string }{{"34", "Amex"}, {"37", "Amex"}, {"5", "Mastercard"}, {"2", "Mastercard"}, {"6", "Discover"}, {"4", "Visa"}}

// createToken is POST /tokens with a card, as Flow does in the browser. The
// card's name can name an outcome every payment with it gets.
func (a *API) createToken(p obj, now time.Time) (int, any, bool, *apiError) {
	if p.str("type") != "card" {
		return 0, nil, false, invalid("token_type_required")
	}
	number := strings.ReplaceAll(p.str("number"), " ", "")
	if len(number) < 12 || len(number) > 19 || strings.Trim(number, "0123456789") != "" {
		return 0, nil, false, invalid("card_number_invalid")
	}
	if p.num("expiry_month") < 1 || p.num("expiry_month") > 12 || p.num("expiry_year") < int64(now.Year()) {
		return 0, nil, false, invalid("card_expiry_invalid")
	}
	scheme := "Visa"
	for _, s := range schemes {
		if strings.HasPrefix(number, s.prefix) {
			scheme = s.scheme
			break
		}
	}
	tok := obj{"token": "tok_" + newID(""), "type": "card", "expires_on": stamp(now.Add(15 * time.Minute)), "expiry_month": p.num("expiry_month"), "expiry_year": p.num("expiry_year"),
		"scheme": scheme, "last4": number[len(number)-4:], "bin": number[:6], "card_type": "CREDIT", "issuer_country": "US", "outcome": p.str("name")}
	a.s.Tokens[tok.str("token")] = tok
	out := obj{}
	for k, v := range tok {
		if k != "outcome" {
			out[k] = v
		}
	}
	return 201, out, true, nil
}

// MintToken makes a card token without the HTTP surface, for the e2e
// harness standing in for Flow. card is "visa", "mastercard" or "amex"
// (default visa); outcome is any Outcomes name or response code.
func (a *API) MintToken(card, outcome string) obj {
	numbers := map[string]string{"visa": "4242424242424242", "mastercard": "5436031030606378", "amex": "345678901234564"}
	number := numbers[strings.ToLower(card)]
	if number == "" {
		number = numbers["visa"]
	}
	body, _ := json.Marshal(obj{"type": "card", "number": number, "expiry_month": 12, "expiry_year": a.now().Year() + 3, "name": outcome})
	_, out := a.Call(http.MethodPost, "/tokens", nil, body, "")
	var tok obj
	_ = json.Unmarshal(out, &tok)
	return tok
}

func (a *API) createInstrument(p obj, now time.Time) (int, any, bool, *apiError) {
	if p.str("type") != "token" {
		return 0, nil, false, invalid("instrument_type_invalid")
	}
	tok := a.s.Tokens[p.str("token")]
	if tok == nil || tok["used"] == true {
		return 0, nil, false, invalid("token_invalid")
	}
	tok["used"] = true
	c := a.customerFor(p.child("customer"))
	if c == nil {
		return 0, nil, false, invalid("customer_required")
	}
	cust := a.s.Customers[c.str("id")]
	id := "src_" + newID("")
	in := obj{"id": id, "instrument": id, "type": "card", "fingerprint": hex.EncodeToString(sha(tok.str("bin") + tok.str("last4")))[:32], "customer_id": cust.str("id"),
		"expiry_month": tok["expiry_month"], "expiry_year": tok["expiry_year"], "scheme": tok["scheme"], "last4": tok["last4"], "bin": tok["bin"],
		"card_type": tok["card_type"], "issuer_country": tok["issuer_country"], "outcome": tok["outcome"], "created_on": stamp(now)}
	if ah := p.child("account_holder"); len(ah) > 0 {
		in["account_holder"] = ah
	}
	a.s.Instruments[id] = in
	cust["instruments"] = append(asList(cust["instruments"]), id)
	if p.child("customer")["default"] == true || cust.str("default") == "" {
		cust["default"] = id
	}
	return 201, a.instrumentView(in), true, nil
}

func (a *API) updateInstrument(id string, p obj) (int, any, bool, *apiError) {
	in := a.s.Instruments[id]
	if in == nil {
		return 0, nil, false, notFound()
	}
	for _, k := range []string{"expiry_month", "expiry_year", "name"} {
		if v, ok := p[k]; ok {
			in[k] = v
		}
	}
	if ah := p.child("account_holder"); len(ah) > 0 {
		merged := in.child("account_holder")
		if merged == nil {
			merged = obj{}
		}
		for k, v := range ah {
			merged[k] = v
		}
		in["account_holder"] = merged
	}
	if c := p.child("customer"); len(c) > 0 && c["default"] == true {
		if cust := a.s.Customers[in.str("customer_id")]; cust != nil {
			cust["default"] = id
		}
	}
	return 200, obj{"type": "card", "fingerprint": in["fingerprint"]}, true, nil
}

func (a *API) deleteInstrument(id string) (int, any, bool, *apiError) {
	in := a.s.Instruments[id]
	if in == nil {
		return 0, nil, false, notFound()
	}
	delete(a.s.Instruments, id)
	if cust := a.s.Customers[in.str("customer_id")]; cust != nil {
		var keep []any
		for _, other := range asList(cust["instruments"]) {
			if other != id {
				keep = append(keep, other)
			}
		}
		cust["instruments"] = keep
		if cust.str("default") == id {
			cust["default"] = ""
			if len(keep) > 0 {
				cust["default"] = keep[0]
			}
		}
	}
	return 204, nil, true, nil
}

// customerRef is the customer a payment names, or else its saved card's.
func customerRef(req, card obj) obj {
	if c := req.child("customer"); len(c) > 0 {
		return c
	}
	if id := card.str("customer_id"); id != "" {
		return obj{"id": id}
	}
	return obj{}
}

// customer finds a customer by id or email.
func (a *API) customer(idOrEmail string) obj {
	if c := a.s.Customers[idOrEmail]; c != nil {
		return c
	}
	for _, c := range a.s.Customers {
		if strings.EqualFold(c.str("email"), idOrEmail) {
			return c
		}
	}
	return nil
}

// customerFor finds or makes the customer a request names by id or email,
// and returns it as a payment or instrument shows it.
func (a *API) customerFor(req obj) obj {
	var c obj
	if id := req.str("id"); id != "" {
		c = a.s.Customers[id]
	}
	if c == nil && req.str("email") != "" {
		c = a.customer(req.str("email"))
		if c == nil {
			c = obj{"id": "cus_" + newID(""), "email": req.str("email"), "name": req["name"], "instruments": []any{}, "default": ""}
			a.s.Customers[c.str("id")] = c
		}
	}
	if c == nil {
		return nil
	}
	out := obj{"id": c.str("id"), "email": c["email"]}
	if c["name"] != nil {
		out["name"] = c["name"]
	}
	return out
}

func (a *API) customerView(c obj) obj {
	var instruments []any
	for _, id := range asList(c["instruments"]) {
		if in := a.s.Instruments[fmt.Sprint(id)]; in != nil {
			instruments = append(instruments, a.instrumentView(in))
		}
	}
	out := obj{"id": c.str("id"), "email": c["email"], "instruments": instruments}
	if c["name"] != nil {
		out["name"] = c["name"]
	}
	if c.str("default") != "" {
		out["default"] = c["default"]
	}
	return out
}

func (a *API) instrumentView(in obj) obj {
	out := obj{}
	for k, v := range in {
		switch k {
		case "instrument", "outcome", "customer_id", "created_on":
			continue
		}
		out[k] = v
	}
	if c := a.s.Customers[in.str("customer_id")]; c != nil {
		out["customer"] = obj{"id": c.str("id"), "email": c["email"], "name": c["name"], "default": c.str("default") == in.str("id")}
	}
	return out
}

// --- outcomes

// Next queues outcomes (Outcomes names or response codes) for the next
// payments, ahead of anything a card or the amount says.
func (a *API) Next(outcomes ...string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range outcomes {
		if codeFor(o) == "" {
			return fmt.Errorf("outcome %q is not one of approve, %s or a response code (%s)", o, strings.Join(sortedKeys(Outcomes), ", "), strings.Join(sortedKeys(Declines), ", "))
		}
		a.s.Next = append(a.s.Next, o)
	}
	a.changed()
	return nil
}

// outcome decides a payment: a queued outcome first, then what the card or
// session data names, then the sandbox's amount rule.
func (a *API) outcome(named string, amount int64) string {
	if len(a.s.Next) > 0 {
		o := a.s.Next[0]
		a.s.Next = a.s.Next[1:]
		return codeFor(o)
	}
	for _, word := range strings.FieldsFunc(strings.ToLower(named), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) {
		if code := codeFor(word); code != "" {
			return code
		}
	}
	tail := fmt.Sprintf("%02d", amount%100)
	for code := range Declines {
		if strings.HasSuffix(code, tail) && amount%100 != 0 {
			return code
		}
	}
	return approved
}

func codeFor(name string) string {
	if code, ok := Outcomes[name]; ok {
		return code
	}
	if _, ok := Declines[name]; ok || name == approved {
		return name
	}
	return ""
}

func summary(code string) string {
	if code == approved {
		return "Approved"
	}
	return Declines[code]
}

// cardFrom reads a scheme out of Flow's session data, so a test can pick the
// card: "amex", "mastercard"; anything else is a Visa ending 4242.
func cardFrom(data string) obj {
	lower := strings.ToLower(data)
	card := obj{"scheme": "Visa", "last4": "4242", "bin": "424242", "expiry_month": int64(12), "expiry_year": int64(time.Now().Year() + 3)}
	switch {
	case strings.Contains(lower, "amex"):
		card["scheme"], card["last4"], card["bin"] = "Amex", "4564", "345678"
	case strings.Contains(lower, "mastercard"):
		card["scheme"], card["last4"], card["bin"] = "Mastercard", "6378", "543603"
	}
	return card
}

// --- localaws's own surface

// Summary lists the payments, newest first, as the dashboard and the CLI
// show them.
func (a *API) Summary() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []map[string]any{}
	for i := len(a.s.Order) - 1; i >= 0; i-- {
		pay := a.s.Payments[a.s.Order[i]]
		out = append(out, map[string]any{"id": pay.str("id"), "status": pay.str("status"), "amount": pay.num("amount"), "currency": pay.str("currency"),
			"reference": pay["reference"], "response_code": pay.str("response_code"), "requested_on": pay.str("requested_on"), "expires_on": pay["expires_on"], "balances": balances(pay)})
	}
	return out
}

// Expire moves an open hold's expiry, as time passing would; the API's
// holds report reads expires_on.
func (a *API) Expire(id string, at time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	pay := a.s.Payments[id]
	if pay == nil || pay.str("status") != "Authorized" {
		return fmt.Errorf("no open hold %s", id)
	}
	pay["expires_on"] = stamp(at)
	a.changed()
	return nil
}

// Snapshot is the fake's saved state.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(a.s)
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	s := newStore()
	if err := json.Unmarshal(raw, s); err != nil {
		return err
	}
	for _, m := range []*map[string]obj{&s.Sessions, &s.Payments, &s.Tokens, &s.Instruments, &s.Customers} {
		if *m == nil {
			*m = map[string]obj{}
		}
	}
	if s.Keys == nil {
		s.Keys = map[string]idem{}
	}
	for _, pay := range s.Payments {
		if _, ok := pay["actions"].([]any); !ok {
			pay["actions"] = []any{}
		}
	}
	a.mu.Lock()
	a.s = s
	a.mu.Unlock()
	return nil
}

// Reset empties Checkout.com.
func (a *API) Reset() {
	a.mu.Lock()
	a.s = newStore()
	a.mu.Unlock()
	a.changed()
}

// --- helpers

const alphanumeric = "abcdefghijklmnopqrstuvwxyz0123456789"

// newID is 26 lowercase base32 characters, as Checkout.com's ids are after
// their prefix (pay_, act_, src_, cus_, tok_, ps_).
func newID(string) string { return randomFrom("abcdefghijklmnopqrstuvwxyz234567", 26) }

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func randomFrom(alphabet string, n int) string {
	var b strings.Builder
	for range n {
		i, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b.WriteByte(alphabet[i.Int64()])
	}
	return b.String()
}

func sha(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

func fingerprint(path string, body []byte) string {
	return hex.EncodeToString(sha(path + "\n" + string(body)))
}

// Timestamps are ISO 8601 UTC with milliseconds, as Checkout.com writes them.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func atoiOr(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil && n >= 0 {
		return n
	}
	return d
}

func window(all []any, skip, limit int) []any {
	if skip >= len(all) {
		return []any{}
	}
	end := min(skip+limit, len(all))
	return all[skip:end]
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// snakeKeys writes metadata keys in snake_case, as Checkout.com returns a
// payment's metadata (proposalId -> proposal_id).
func snakeKeys(m obj) obj {
	out := obj{}
	for k, v := range m {
		var b strings.Builder
		for i, r := range k {
			if unicode.IsUpper(r) {
				if i > 0 {
					b.WriteByte('_')
				}
				r = unicode.ToLower(r)
			}
			b.WriteRune(r)
		}
		out[b.String()] = v
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
