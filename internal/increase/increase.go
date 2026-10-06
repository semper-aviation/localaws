// Package increase is the slice of Increase (increase.com) a banking
// integration calls: entities, accounts and their balances, account numbers,
// account, ACH, wire and Real-Time Payments transfers, inbound wire, ACH and
// RTP transfers, transactions and pending transactions, external accounts,
// routing numbers and cards, plus the sandbox simulations for money arriving
// and transfers moving on.
//
// Responses start from the example objects in Increase's published OpenAPI
// spec and requests are checked against its parameter schemas (spec.json).
// Balances, holds, statuses, idempotency and errors follow Increase's guides:
// https://increase.com/documentation.
package increase

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prefix is where the server mounts the fake; an intercepted request keeps
// its own path after it.
const Prefix = "/_increase"

// API is the fake's state and HTTP surface.
type API struct {
	mu       sync.Mutex
	s        *store
	seed     Seed
	idPrefix string
	// auto moves wires and RTP transfers on (submitted, then complete) this
	// long after they are made, as the networks do in seconds; 0 leaves them
	// for the simulations.
	auto     time.Duration
	now      func() time.Time
	timers   []*time.Timer
	OnChange func()
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// ServeHTTP answers Increase's API under Prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == "" {
		e := newError(401, "invalid_api_key_error", "Invalid API key.", "No API key was provided in the Authorization header.")
		e.body["reason"] = "no_header"
		writeError(w, e)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, newError(400, "malformed_request_error", "Your request could not be parsed.", nil))
		return
	}
	status, out, replayed, aerr := a.Do(r.Method, path, r.URL.Query(), raw, r.Header.Get("Idempotency-Key"))
	if aerr != nil {
		writeError(w, aerr)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(out, '\n'))
}

// Do runs one API call, as the HTTP surface and localaws's own tools do. The
// answer is encoded before the lock is released: a transfer completing in
// the background must not change it mid-write.
func (a *API) Do(method, path string, query url.Values, body []byte, key string) (int, json.RawMessage, bool, *apiError) {
	if query == nil {
		query = url.Values{}
	}
	var params map[string]any
	if method == http.MethodPost || method == http.MethodPatch {
		if len(strings.TrimSpace(string(body))) == 0 {
			params = map[string]any{}
		} else if err := json.Unmarshal(body, &params); err != nil {
			return 0, nil, false, newError(400, "malformed_request_error", "Your request could not be parsed.", "The request body is not a JSON object.")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// Idempotency-Key: the same key and request replay the first answer; the
	// same key with another request is refused
	// (https://increase.com/documentation/idempotency-keys).
	var fp string
	if key != "" && method == http.MethodPost {
		fp = fingerprint(method, path, body)
		if prev, ok := a.s.Keys[key]; ok {
			if prev.Fingerprint != fp {
				e := newError(409, "idempotency_key_already_used_error", "The idempotency key submitted has already been used. Fetch the created object or use a different idempotency key.", nil)
				e.body["resource_id"] = prev.ID
				return 0, nil, false, e
			}
			if o := a.s.Objects[prev.ID]; o != nil {
				return 200, mustJSON(o), true, nil
			}
		}
	}
	out, mutated, err := a.route(method, path, query, params, key)
	if err != nil {
		return 0, nil, false, err
	}
	if fp != "" {
		if o, ok := out.(obj); ok && o.str("id") != "" {
			a.s.Keys[key] = idem{Fingerprint: fp, ID: o.str("id")}
			mutated = true
		}
	}
	if mutated {
		a.changed()
	}
	return 200, mustJSON(out), false, nil
}

func (a *API) route(method, path string, q url.Values, p map[string]any, key string) (any, bool, *apiError) {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range seg {
		if dec, err := url.PathUnescape(s); err == nil {
			seg[i] = dec
		}
	}
	get, post, patch := method == http.MethodGet, method == http.MethodPost, method == http.MethodPatch
	now := a.now().UTC()
	n := len(seg)
	is := func(parts ...string) bool {
		if len(parts) != n {
			return false
		}
		for i, p := range parts {
			if p != "*" && p != seg[i] {
				return false
			}
		}
		return true
	}
	switch {
	case post && is("entities"):
		return a.createEntity(p, key, now)
	case get && is("entities", "*"):
		return a.find("entity", seg[1])
	case get && is("entities"):
		return a.list("entity", q, nil)

	case post && is("accounts"):
		return a.createAccount(p, key, now)
	case get && is("accounts", "*"):
		return a.find("account", seg[1])
	case get && is("accounts"):
		return a.list("account", q, nil)
	case patch && is("accounts", "*"):
		return a.updateAccount(seg[1], p)
	case get && is("accounts", "*", "balance"):
		return a.balanceLookup(seg[1], q)
	case post && is("accounts", "*", "close"):
		return a.closeAccount(seg[1], now)

	case post && is("account_numbers"):
		return a.createAccountNumber(p, key, now)
	case get && is("account_numbers", "*"):
		return a.find("account_number", seg[1])
	case get && is("account_numbers"):
		return a.list("account_number", q, func(o obj, f filters) bool {
			return f.in("ach_debit_status", o.child("inbound_ach").str("debit_status"))
		})
	case patch && is("account_numbers", "*"):
		return a.updateAccountNumber(seg[1], p)

	case post && is("account_transfers"):
		return a.createAccountTransfer(p, key, now)
	case get && is("account_transfers", "*"):
		return a.find("account_transfer", seg[1])
	case get && is("account_transfers"):
		return a.list("account_transfer", q, nil)
	case post && is("account_transfers", "*", "approve"):
		return a.approve("account_transfer", seg[1], now)
	case post && is("account_transfers", "*", "cancel"):
		return a.cancel("account_transfer", seg[1], now)

	case post && is("ach_transfers"):
		return a.createACHTransfer(p, key, now)
	case get && is("ach_transfers", "*"):
		return a.find("ach_transfer", seg[1])
	case get && is("ach_transfers"):
		return a.list("ach_transfer", q, nil)
	case post && is("ach_transfers", "*", "approve"):
		return a.approve("ach_transfer", seg[1], now)
	case post && is("ach_transfers", "*", "cancel"):
		return a.cancel("ach_transfer", seg[1], now)

	case post && is("wire_transfers"):
		return a.createWireTransfer(p, key, now)
	case get && is("wire_transfers", "*"):
		return a.find("wire_transfer", seg[1])
	case get && is("wire_transfers"):
		return a.list("wire_transfer", q, nil)
	case post && is("wire_transfers", "*", "approve"):
		return a.approve("wire_transfer", seg[1], now)
	case post && is("wire_transfers", "*", "cancel"):
		return a.cancel("wire_transfer", seg[1], now)

	case post && is("real_time_payments_transfers"):
		return a.createRTPTransfer(p, key, now)
	case get && is("real_time_payments_transfers", "*"):
		return a.find("real_time_payments_transfer", seg[1])
	case get && is("real_time_payments_transfers"):
		return a.list("real_time_payments_transfer", q, nil)
	case post && is("real_time_payments_transfers", "*", "approve"):
		return a.approve("real_time_payments_transfer", seg[1], now)
	case post && is("real_time_payments_transfers", "*", "cancel"):
		return a.cancel("real_time_payments_transfer", seg[1], now)

	case get && is("inbound_wire_transfers", "*"):
		return a.find("inbound_wire_transfer", seg[1])
	case get && is("inbound_wire_transfers"):
		return a.list("inbound_wire_transfer", q, nil)
	case post && is("inbound_wire_transfers", "*", "reverse"):
		return a.reverseInboundWire(seg[1], p, now)
	case get && is("inbound_ach_transfers", "*"):
		return a.find("inbound_ach_transfer", seg[1])
	case get && is("inbound_ach_transfers"):
		return a.list("inbound_ach_transfer", q, nil)
	case get && is("inbound_real_time_payments_transfers", "*"):
		return a.find("inbound_real_time_payments_transfer", seg[1])
	case get && is("inbound_real_time_payments_transfers"):
		return a.list("inbound_real_time_payments_transfer", q, nil)

	case get && is("transactions", "*"):
		return a.find("transaction", seg[1])
	case get && is("transactions"):
		return a.list("transaction", q, func(o obj, f filters) bool {
			return f.in("category", o.child("source").str("category")) && f.eq("route_id", o.str("route_id"))
		})
	case get && is("pending_transactions", "*"):
		return a.find("pending_transaction", seg[1])
	case get && is("pending_transactions"):
		if _, ok := q["status.in"]; !ok {
			if _, ok := q["status[in]"]; !ok {
				q.Set("status.in", "pending")
			}
		}
		return a.list("pending_transaction", q, func(o obj, f filters) bool {
			return f.in("category", o.child("source").str("category")) && f.eq("route_id", o.str("route_id"))
		})

	case post && is("external_accounts"):
		return a.createExternalAccount(p, key, now)
	case get && is("external_accounts", "*"):
		return a.find("external_account", seg[1])
	case get && is("external_accounts"):
		return a.list("external_account", q, nil)

	case get && is("routing_numbers"):
		return a.routingNumbers(q)

	case post && is("cards"):
		return a.createCard(p, key, now)
	case get && is("cards", "*"):
		return a.find("card", seg[1])
	case get && is("cards"):
		return a.list("card", q, nil)
	case patch && is("cards", "*"):
		return a.updateCard(seg[1], p)
	case post && is("cards", "*", "create_details_iframe"):
		return a.cardIframe(seg[1], now)

	case get && is("programs", "*"):
		return a.find("program", seg[1])
	case get && is("programs"):
		return a.list("program", q, nil)

	// Sandbox simulations (https://increase.com/documentation/sandbox).
	case post && is("simulations", "inbound_wire_transfers"):
		return a.simulateInbound("inbound_wire_transfer", p, now)
	case post && is("simulations", "inbound_ach_transfers"):
		return a.simulateInbound("inbound_ach_transfer", p, now)
	case post && is("simulations", "inbound_real_time_payments_transfers"):
		return a.simulateInbound("inbound_real_time_payments_transfer", p, now)
	case post && is("simulations", "ach_transfers", "*", "submit"):
		return a.achSubmit(seg[2], now)
	case post && is("simulations", "ach_transfers", "*", "settle"):
		return a.achSettle(seg[2], now)
	case post && is("simulations", "ach_transfers", "*", "return"):
		return a.achReturn(seg[2], p, now)
	case post && is("simulations", "wire_transfers", "*", "submit"):
		return a.wireSubmit(seg[2], now)
	case post && is("simulations", "real_time_payments_transfers", "*", "complete"):
		return a.rtpComplete(seg[2], p, now)
	}
	return nil, false, newError(404, "api_method_not_found_error", "API method not found.", "No API method exists at "+method+" "+path+" on localaws's Increase.")
}

func (a *API) find(typ, id string) (any, bool, *apiError) {
	if o := a.s.get(typ, id); o != nil {
		return o, false, nil
	}
	return nil, false, notFound(strings.ReplaceAll(typ, "_", " "), id)
}

// filters reads list query parameters in either form the SDKs send:
// created_at.after or created_at[after], and comma-joined status.in.
type filters struct{ q url.Values }

func (f filters) get(name string) string {
	if v := f.q.Get(name); v != "" {
		return v
	}
	if base, sub, ok := strings.Cut(name, "."); ok {
		return f.q.Get(base + "[" + sub + "]")
	}
	return ""
}

func (f filters) eq(name, value string) bool {
	want := f.get(name)
	return want == "" || want == value
}

func (f filters) in(name, value string) bool {
	raw := f.get(name + ".in")
	if raw == "" {
		raw = f.get(name)
	}
	if raw == "" {
		return true
	}
	for _, v := range strings.Split(raw, ",") {
		if strings.TrimSpace(v) == value {
			return true
		}
	}
	return false
}

func (f filters) createdAt(o obj) bool {
	created, err := time.Parse(time.RFC3339, o.str("created_at"))
	if err != nil {
		return true
	}
	for op, test := range map[string]func(t time.Time) bool{
		"after": created.After, "before": created.Before,
		"on_or_after":  func(t time.Time) bool { return !created.Before(t) },
		"on_or_before": func(t time.Time) bool { return !created.After(t) },
	} {
		if s := f.get("created_at." + op); s != "" {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil && !test(t) {
				return false
			}
		}
	}
	return true
}

// list answers {data, next_cursor}, newest first, filtered by the
// parameters every list takes and the type's own.
func (a *API) list(typ string, q url.Values, extra func(obj, filters) bool) (any, bool, *apiError) {
	f := filters{q}
	limit := 100
	if s := f.get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			return nil, false, invalidParameter("limit", "must be between 1 and 100")
		}
		limit = n
	}
	var matched []obj
	for _, o := range a.s.all(typ) {
		if !f.eq("account_id", o.str("account_id")) || !f.eq("entity_id", o.str("entity_id")) ||
			!f.eq("idempotency_key", o.str("idempotency_key")) || !f.eq("external_account_id", o.str("external_account_id")) ||
			!f.in("status", o.str("status")) || !f.createdAt(o) {
			continue
		}
		if extra != nil && !extra(o, f) {
			continue
		}
		matched = append(matched, o)
	}
	start := 0
	if c := f.get("cursor"); c != "" {
		raw, err := base64.RawURLEncoding.DecodeString(c)
		at := slices.IndexFunc(matched, func(o obj) bool { return o.str("id") == string(raw) })
		if err != nil || at < 0 {
			return nil, false, invalidParameter("cursor", "is not a cursor this API returned")
		}
		start = at + 1
	}
	end := min(start+limit, len(matched))
	data := matched[start:end]
	var next any
	if end < len(matched) {
		next = base64.RawURLEncoding.EncodeToString([]byte(matched[end-1].str("id")))
	}
	if data == nil {
		data = []obj{}
	}
	return map[string]any{"data": data, "next_cursor": next}, false, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Errors are RFC 9457 problem documents.
func writeError(w http.ResponseWriter, e *apiError) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(e.body)
}
