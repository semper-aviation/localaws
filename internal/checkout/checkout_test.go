package checkout

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type client struct {
	t   *testing.T
	api *API
}

func newClient(t *testing.T) *client {
	a := New()
	a.now = func() time.Time { return time.Date(2026, 10, 28, 15, 0, 0, 0, time.UTC) }
	return &client{t, a}
}

// do calls the fake over HTTP as the SDK does: a secret key, the path after
// the mount, an optional idempotency key.
func (c *client) do(method, path string, body any, key string) (int, map[string]any) {
	c.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, Prefix+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer sk_sbox_abcdefghijklmnopqrstuvwxyz2")
	if key != "" {
		req.Header.Set("Cko-Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, req)
	var out map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			var list []any
			if json.Unmarshal(w.Body.Bytes(), &list) == nil {
				out = map[string]any{"list": list}
			}
		}
	}
	return w.Code, out
}

func session(amount int, capture bool, metadata map[string]any) map[string]any {
	return map[string]any{
		"amount": amount, "currency": "USD", "reference": "prpseed1", "payment_type": "Regular", "capture": capture,
		"processing_channel_id": "pc_local", "billing": map[string]any{"address": map[string]any{"country": "US", "zip": "10001"}},
		"customer":    map[string]any{"email": "morgan@reyes-family.test", "name": "Morgan Reyes"},
		"success_url": "http://localhost:3000/ok", "failure_url": "http://localhost:3000/ok", "metadata": metadata,
	}
}

// hold makes a session and submits it, as the API's hold path does.
func (c *client) hold(amount int, data string) string {
	c.t.Helper()
	status, s := c.do("POST", "/payment-sessions", session(amount, false, map[string]any{"proposalId": "prpseed1", "qrId": "QR-SEED01", "isAuthoritative": "true", "paymentMethod": "wire"}), "")
	if status != 201 || s["payment_session_token"] == "" {
		c.t.Fatalf("session: %d %v", status, s)
	}
	status, sub := c.do("POST", "/payment-sessions/"+s["id"].(string)+"/submit", map[string]any{"session_data": data}, "")
	if status != 201 {
		c.t.Fatalf("submit: %d %v", status, sub)
	}
	return sub["id"].(string)
}

func TestHoldIsAuthorizedWithSnakeCaseMetadataAndExpiry(t *testing.T) {
	c := newClient(t)
	id := c.hold(1250000, "flow-data")
	status, pay := c.do("GET", "/payments/"+id, nil, "")
	if status != 200 || pay["status"] != "Authorized" || pay["approved"] != true || pay["response_code"] != "10000" {
		t.Fatalf("payment: %d %v", status, pay)
	}
	meta := pay["metadata"].(map[string]any)
	if meta["proposal_id"] != "prpseed1" || meta["qr_id"] != "QR-SEED01" || meta["is_authoritative"] != "true" || meta["payment_method"] != "wire" {
		t.Fatalf("metadata %v", meta)
	}
	if pay["reference"] != "prpseed1" || pay["expires_on"] != "2026-11-04T15:00:00.000Z" {
		t.Fatalf("reference/expiry %v %v", pay["reference"], pay["expires_on"])
	}
	b := pay["balances"].(map[string]any)
	if b["available_to_capture"].(float64) != 1250000 || b["available_to_void"].(float64) != 1250000 {
		t.Fatalf("balances %v", b)
	}
	if src := pay["source"].(map[string]any); src["last4"] != "4242" || src["scheme"] != "Visa" {
		t.Fatalf("source %v", src)
	}
}

func TestSessionValidation(t *testing.T) {
	c := newClient(t)
	body := session(100, false, nil)
	delete(body, "processing_channel_id")
	status, out := c.do("POST", "/payment-sessions", body, "")
	if status != 422 || !strings.Contains(strings.Join(toStrings(out["error_codes"]), ","), "processing_channel_id_required") {
		t.Fatalf("%d %v", status, out)
	}
}

func TestDeclines(t *testing.T) {
	c := newClient(t)
	// Named in the session data.
	id := c.hold(100000, "insufficient_funds")
	_, pay := c.do("GET", "/payments/"+id, nil, "")
	if pay["status"] != "Declined" || pay["approved"] != false || pay["response_code"] != "20051" {
		t.Fatalf("named: %v", pay)
	}
	// The sandbox's amount rule: ending 05 declines with 20005.
	id = c.hold(100005, "flow-data")
	_, pay = c.do("GET", "/payments/"+id, nil, "")
	if pay["response_code"] != "20005" {
		t.Fatalf("amount: %v", pay)
	}
	// Queued, ahead of both.
	if err := c.api.Next("expired_card"); err != nil {
		t.Fatal(err)
	}
	id = c.hold(100000, "approve")
	_, pay = c.do("GET", "/payments/"+id, nil, "")
	if pay["response_code"] != "20054" {
		t.Fatalf("next: %v", pay)
	}
	if err := c.api.Next("nonsense"); err == nil {
		t.Fatal("unknown outcome accepted")
	}
}

func TestCaptureVoidRefund(t *testing.T) {
	c := newClient(t)
	id := c.hold(50000, "x")
	if status, out := c.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 60000, "capture_type": "Final"}, "k1"); status != 422 {
		t.Fatalf("over-capture: %d %v", status, out)
	}
	status, out := c.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 40000, "capture_type": "Final"}, "k2")
	if status != 202 || !strings.HasPrefix(out["action_id"].(string), "act_") {
		t.Fatalf("capture: %d %v", status, out)
	}
	_, pay := c.do("GET", "/payments/"+id, nil, "")
	b := pay["balances"].(map[string]any)
	if pay["status"] != "Captured" || b["total_captured"].(float64) != 40000 || b["available_to_capture"].(float64) != 0 || pay["expires_on"] != nil {
		t.Fatalf("after capture %v", pay)
	}
	if status, _ := c.do("POST", "/payments/"+id+"/voids", map[string]any{}, ""); status != 403 {
		t.Fatalf("void after capture: %d", status)
	}
	if status, _ := c.do("POST", "/payments/"+id+"/refunds", map[string]any{"amount": 10000}, ""); status != 202 {
		t.Fatalf("refund: %d", status)
	}
	_, pay = c.do("GET", "/payments/"+id, nil, "")
	if pay["status"] != "Partially Refunded" {
		t.Fatalf("after refund %v", pay["status"])
	}
	_, actions := c.do("GET", "/payments/"+id+"/actions", nil, "")
	if len(actions["list"].([]any)) != 3 {
		t.Fatalf("actions %v", actions)
	}

	other := c.hold(30000, "x")
	if status, _ := c.do("POST", "/payments/"+other+"/voids", map[string]any{"metadata": map[string]any{"releasedBy": "a@b"}}, "cko-void-"+other); status != 202 {
		t.Fatalf("void: %d", status)
	}
	_, pay = c.do("GET", "/payments/"+other, nil, "")
	if pay["status"] != "Voided" {
		t.Fatalf("voided %v", pay["status"])
	}
}

func TestIdempotencyReplaysAndRefusesAnotherBody(t *testing.T) {
	c := newClient(t)
	id := c.hold(50000, "x")
	s1, a1 := c.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 1000}, "same")
	s2, a2 := c.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 1000}, "same")
	if s1 != 202 || s2 != 202 || a1["action_id"] != a2["action_id"] {
		t.Fatalf("replay %v %v", a1, a2)
	}
	if status, _ := c.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 2000}, "same"); status != 409 {
		t.Fatalf("reuse: %d", status)
	}
}

func TestIncrementNeedsEstimated(t *testing.T) {
	c := newClient(t)
	id := c.hold(50000, "x")
	if status, _ := c.do("POST", "/payments/"+id+"/authorizations", map[string]any{"amount": 1000}, ""); status != 422 {
		t.Fatalf("final hold raised: %d", status)
	}
	c.api.s.Payments[id]["authorization_type"] = "Estimated"
	status, out := c.do("POST", "/payments/"+id+"/authorizations", map[string]any{"amount": 1000}, "")
	if status != 201 || out["approved"] != true || out["balances"].(map[string]any)["available_to_capture"].(float64) != 51000 {
		t.Fatalf("increment: %d %v", status, out)
	}
}

func TestSearchPagesAuthorizedHolds(t *testing.T) {
	c := newClient(t)
	for range 3 {
		c.hold(10000, "x")
	}
	captured := c.hold(10000, "x")
	c.do("POST", "/payments/"+captured+"/captures", map[string]any{}, "")
	status, page := c.do("POST", "/payments/search", map[string]any{"query": "status:'Authorized'", "limit": 2}, "")
	if status != 200 || len(page["data"].([]any)) != 2 {
		t.Fatalf("page 1: %d %v", status, page)
	}
	next := page["_links"].(map[string]any)["next"].(map[string]any)["href"].(string)
	if !strings.Contains(next, "offset=2") {
		t.Fatalf("next %s", next)
	}
	// The API forwards the next link's query params into the body.
	_, page = c.do("POST", "/payments/search", map[string]any{"query": "status:'Authorized'", "limit": 2, "offset": "2"}, "")
	if len(page["data"].([]any)) != 1 || page["_links"] != nil {
		t.Fatalf("page 2: %v", page)
	}
	if status, _ := c.do("POST", "/payments/search", map[string]any{"query": "nonsense"}, ""); status != 422 {
		t.Fatalf("bad query: %d", status)
	}
}

func TestSessionCompleteFindsThePayment(t *testing.T) {
	c := newClient(t)
	status, s := c.do("POST", "/payment-sessions", session(1000, true, nil), "")
	if status != 201 {
		t.Fatal(s)
	}
	_, sub := c.do("POST", "/payment-sessions/"+s["id"].(string)+"/submit", map[string]any{"session_data": "x"}, "")
	_, done := c.do("POST", "/payment-sessions/complete", map[string]any{"session_id": s["id"]}, "")
	if done["payment_id"] != sub["id"] || done["status"] != "Captured" {
		t.Fatalf("complete %v", done)
	}
}

func TestSavedCardChargeAndCustomer(t *testing.T) {
	c := newClient(t)
	tok := c.api.MintToken("amex", "")
	status, in := c.do("POST", "/instruments", map[string]any{"type": "token", "token": tok["token"], "customer": map[string]any{"email": "usrseedclient1@teamgoodwin.com", "default": true}}, "")
	if status != 201 || in["last4"] != "4564" || in["customer"].(map[string]any)["default"] != true {
		t.Fatalf("instrument: %d %v", status, in)
	}
	// A token is single use.
	if status, _ := c.do("POST", "/instruments", map[string]any{"type": "token", "token": tok["token"], "customer": map[string]any{"email": "x@y"}}, ""); status != 422 {
		t.Fatalf("token reused: %d", status)
	}
	status, pay := c.do("POST", "/payments", map[string]any{"source": map[string]any{"type": "id", "id": in["id"]}, "amount": 20000, "currency": "USD", "reference": "CC-HOLD-r1", "capture": false,
		"metadata": map[string]any{"paymentInstrumentId": "cpi1"}}, "cko-hold-r1")
	if status != 201 || pay["status"] != "Authorized" || pay["customer"].(map[string]any)["email"] != "usrseedclient1@teamgoodwin.com" {
		t.Fatalf("charge: %d %v", status, pay)
	}
	_, list := c.do("GET", "/payments?reference=CC-HOLD-r1", nil, "")
	if list["total_count"].(float64) != 1 {
		t.Fatalf("by reference %v", list)
	}
	status, cust := c.do("GET", "/customers/usrseedclient1@teamgoodwin.com", nil, "")
	if status != 200 || len(cust["instruments"].([]any)) != 1 || cust["default"] != in["id"] {
		t.Fatalf("customer %d %v", status, cust)
	}
	if status, _ := c.do("DELETE", "/instruments/"+in["id"].(string), nil, ""); status != 204 {
		t.Fatalf("delete %d", status)
	}
	if status, _ := c.do("DELETE", "/instruments/"+in["id"].(string), nil, ""); status != 404 {
		t.Fatalf("delete twice %d", status)
	}
}

func TestPublicKeyOnlyMakesTokens(t *testing.T) {
	c := newClient(t)
	req := httptest.NewRequest("GET", Prefix+"/payments/pay_x", nil)
	req.Header.Set("Authorization", "Bearer pk_sbox_abcdefghijklmnopqrstuvwxyz2")
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("pk read a payment: %d", w.Code)
	}
}

func TestSnapshotRestore(t *testing.T) {
	c := newClient(t)
	id := c.hold(10000, "x")
	raw, _ := json.Marshal(c.api.Snapshot())
	other := newClient(t)
	if err := other.api.Restore(raw); err != nil {
		t.Fatal(err)
	}
	if status, _ := other.do("POST", "/payments/"+id+"/captures", map[string]any{"amount": 5000}, ""); status != 202 {
		t.Fatalf("capture after restore: %d", status)
	}
	_, pay := other.do("GET", "/payments/"+id, nil, "")
	if pay["status"] != "Partially Captured" {
		t.Fatalf("%v", pay["status"])
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}
