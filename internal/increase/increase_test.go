package increase

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

type harness struct {
	t     *testing.T
	api   *API
	clock time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	zero := 0.0
	h := &harness{t: t, clock: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	h.api = New(Seed{
		AutoCompleteSeconds: &zero,
		Programs:            []SeedProgram{{ID: "sandbox_program_brokerflyers0000001", Name: "Broker flyer accounts"}},
		Entities:            []SeedEntity{{ID: "sandbox_entity_goodwin00000000001", Name: "Goodwin Inc"}},
		Accounts: []SeedAccount{
			{ID: "sandbox_account_reserve000000000001", Name: "Goodwin Reserve", EntityID: "sandbox_entity_goodwin00000000001", Balance: 1_000_000,
				AccountNumbers: []SeedAccountNumber{{ID: "sandbox_account_number_reserve00000001"}}},
			{ID: "sandbox_account_sweep00000000000001", Name: "Flyer Sweep Account", EntityID: "sandbox_entity_goodwin00000000001",
				AccountNumbers: []SeedAccountNumber{{ID: "sandbox_account_number_sweep000000001", AccountNumber: "100200300"}}},
		},
		ExternalAccounts: []SeedExternalAccount{{ID: "sandbox_external_account_operator0001", Description: "Operator", AccountNumber: "555000111", RoutingNumber: "021000021"}},
	})
	h.api.now = func() time.Time { h.clock = h.clock.Add(time.Second); return h.clock }
	return h
}

func (h *harness) req(method, path string, body any, key string) (int, map[string]any, http.Header) {
	h.t.Helper()
	raw := ""
	if body != nil {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	r := httptest.NewRequest(method, Prefix+path, strings.NewReader(raw))
	r.Header.Set("Authorization", "Bearer secret_sandbox_localaws")
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.api.ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("%s %s: %v: %s", method, path, err, w.Body)
	}
	return w.Code, out, w.Header()
}

func (h *harness) ok(method, path string, body any) map[string]any {
	h.t.Helper()
	code, out, _ := h.req(method, path, body, "")
	if code != 200 {
		h.t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	return out
}

func (h *harness) fails(method, path string, body any, status int, typ, detail string) map[string]any {
	h.t.Helper()
	code, out, hdr := h.req(method, path, body, "")
	if code != status || out["type"] != typ || out["status"] != float64(status) || hdr.Get("Content-Type") != "application/problem+json" {
		h.t.Fatalf("%s %s: %d %v, want %d %s", method, path, code, out, status, typ)
	}
	if d, _ := out["detail"].(string); !strings.Contains(d, detail) {
		h.t.Fatalf("%s %s: detail %q does not contain %q", method, path, d, detail)
	}
	return out
}

func (h *harness) balance(account string) (float64, float64) {
	h.t.Helper()
	b := h.ok("GET", "/accounts/"+account+"/balance", nil)
	return b["current_balance"].(float64), b["available_balance"].(float64)
}

const (
	reserve = "sandbox_account_reserve000000000001"
	sweep   = "sandbox_account_sweep00000000000001"
)

func TestAuthAndIDs(t *testing.T) {
	h := newHarness(t)
	r := httptest.NewRequest("GET", Prefix+"/accounts", nil)
	w := httptest.NewRecorder()
	h.api.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 401 || out["type"] != "invalid_api_key_error" || out["reason"] != "no_header" {
		t.Fatalf("no key: %d %v", w.Code, out)
	}
	h.fails("GET", "/no_such_thing", nil, 404, "api_method_not_found_error", "")
	acct := h.ok("POST", "/accounts", map[string]any{"name": "Draw Account", "entity_id": "sandbox_entity_goodwin00000000001", "program_id": "sandbox_program_brokerflyers0000001"})
	if !regexp.MustCompile(`^sandbox_account_[a-z0-9]{20}$`).MatchString(acct["id"].(string)) || acct["status"] != "open" || acct["created_at"] != "2026-10-05T12:00:02Z" {
		t.Fatalf("account: %v", acct)
	}
	h.fails("POST", "/accounts", map[string]any{"name": "X", "program_id": "sandbox_program_nope"}, 404, "object_not_found_error", "sandbox_program_nope")
	bad := h.fails("POST", "/accounts", map[string]any{}, 400, "invalid_parameters_error", "name: is required")
	if bad["errors"].([]any)[0].(map[string]any)["field"] != "name" {
		t.Fatalf("errors: %v", bad)
	}
}

func TestAccountTransfers(t *testing.T) {
	h := newHarness(t)
	out := h.ok("POST", "/account_transfers", map[string]any{"account_id": reserve, "destination_account_id": sweep, "amount": 25_000, "description": "QR-100001 - Transfer from Goodwin Reserve"})
	if out["status"] != "complete" || out["transaction_id"] == nil || out["destination_transaction_id"] == nil {
		t.Fatalf("transfer: %v", out)
	}
	if cur, avail := h.balance(reserve); cur != 975_000 || avail != 975_000 {
		t.Fatalf("reserve %v/%v", cur, avail)
	}
	in := h.ok("GET", "/transactions/"+out["destination_transaction_id"].(string), nil)
	src := in["source"].(map[string]any)
	if in["amount"] != 25_000.0 || src["category"] != "account_transfer_intention" || src["account_transfer_intention"].(map[string]any)["transfer_id"] != out["id"] || in["description"] != "QR-100001 - Transfer from Goodwin Reserve" {
		t.Fatalf("destination transaction: %v", in)
	}
	if len(src) != 2 {
		t.Fatalf("a source carries only its own category: %v", src)
	}

	// Goodwin matches err.status === 409 and "insufficient balance" in detail.
	e := h.fails("POST", "/account_transfers", map[string]any{"account_id": sweep, "destination_account_id": reserve, "amount": 25_001, "description": "too much"}, 409, "invalid_operation_error", "There's an insufficient balance in the account.")
	if e["title"] != "The action you specified can't be performed on the object in its current state." {
		t.Fatalf("title: %v", e)
	}
	h.fails("POST", "/account_transfers", map[string]any{"account_id": sweep, "destination_account_id": sweep, "amount": 1, "description": "x"}, 409, "invalid_operation_error", "two different accounts")
	h.fails("POST", "/account_transfers", map[string]any{"account_id": sweep, "destination_account_id": "sandbox_account_missing", "amount": 1, "description": "x"}, 404, "object_not_found_error", "sandbox_account_missing")
	h.fails("POST", "/account_transfers", map[string]any{"account_id": sweep, "destination_account_id": reserve, "amount": 0, "description": "x"}, 400, "invalid_parameters_error", "amount: must be at least 1")

	held := h.ok("POST", "/account_transfers", map[string]any{"account_id": reserve, "destination_account_id": sweep, "amount": 5_000, "description": "needs approval", "require_approval": true})
	if cur, avail := h.balance(reserve); held["status"] != "pending_approval" || cur != 975_000 || avail != 970_000 {
		t.Fatalf("approval hold: %v %v/%v", held["status"], cur, avail)
	}
	h.ok("POST", "/account_transfers/"+held["id"].(string)+"/cancel", nil)
	if _, avail := h.balance(reserve); avail != 975_000 {
		t.Fatalf("a canceled transfer releases its hold: %v", avail)
	}
}

func TestIdempotency(t *testing.T) {
	h := newHarness(t)
	body := map[string]any{"account_id": reserve, "destination_account_id": sweep, "amount": 100, "description": "pdp-goodwin-company-transfer"}
	code, first, hdr := h.req("POST", "/account_transfers", body, "pdp-goodwin-company-transfer-abc")
	if code != 200 || hdr.Get("Idempotent-Replayed") != "" || first["idempotency_key"] != "pdp-goodwin-company-transfer-abc" {
		t.Fatalf("first: %d %v", code, first)
	}
	code, again, hdr := h.req("POST", "/account_transfers", body, "pdp-goodwin-company-transfer-abc")
	if code != 200 || hdr.Get("Idempotent-Replayed") != "true" || again["id"] != first["id"] {
		t.Fatalf("replay: %d %v %v", code, hdr, again)
	}
	if cur, _ := h.balance(reserve); cur != 999_900 {
		t.Fatalf("a replay moves no money: %v", cur)
	}
	body["amount"] = 200.0
	code, conflict, _ := h.req("POST", "/account_transfers", body, "pdp-goodwin-company-transfer-abc")
	if code != 409 || conflict["type"] != "idempotency_key_already_used_error" || conflict["resource_id"] != first["id"] {
		t.Fatalf("conflict: %d %v", code, conflict)
	}
	list := h.ok("GET", "/account_transfers?idempotency_key=pdp-goodwin-company-transfer-abc&limit=1", nil)
	if len(list["data"].([]any)) != 1 || list["next_cursor"] != nil {
		t.Fatalf("by idempotency key: %v", list)
	}
}

func TestACH(t *testing.T) {
	h := newHarness(t)
	credit := h.ok("POST", "/ach_transfers", map[string]any{"account_id": reserve, "amount": 40_000, "statement_descriptor": "Operator payout", "external_account_id": "sandbox_external_account_operator0001"})
	if credit["status"] != "pending_submission" || credit["account_number"] != "555000111" || credit["settlement"] != nil || credit["pending_transaction_id"] == nil {
		t.Fatalf("credit: %v", credit)
	}
	if cur, avail := h.balance(reserve); cur != 1_000_000 || avail != 960_000 {
		t.Fatalf("held: %v/%v", cur, avail)
	}
	id := credit["id"].(string)
	h.fails("POST", "/simulations/ach_transfers/"+id+"/return", map[string]any{}, 409, "invalid_operation_error", "must be submitted")
	settled := h.ok("POST", "/simulations/ach_transfers/"+id+"/settle", map[string]any{})
	if settled["status"] != "submitted" || settled["settlement"] == nil || settled["submission"] == nil {
		t.Fatalf("settled: %v", settled)
	}
	if cur, avail := h.balance(reserve); cur != 960_000 || avail != 960_000 {
		t.Fatalf("after settling: %v/%v", cur, avail)
	}
	returned := h.ok("POST", "/simulations/ach_transfers/"+id+"/return", map[string]any{"reason": "insufficient_fund"})
	if returned["status"] != "returned" || returned["return"].(map[string]any)["return_reason_code"] != "insufficient_fund" {
		t.Fatalf("returned: %v", returned)
	}
	if cur, _ := h.balance(reserve); cur != 1_000_000 {
		t.Fatalf("a return gives the money back: %v", cur)
	}
	debit := h.ok("POST", "/ach_transfers", map[string]any{"account_id": sweep, "amount": -70_000, "statement_descriptor": "Direct wire pull", "account_number": "9876543", "routing_number": "021000021"})
	if debit["pending_transaction_id"] != nil {
		t.Fatalf("a debit holds nothing: %v", debit)
	}
	h.ok("POST", "/simulations/ach_transfers/"+debit["id"].(string)+"/settle", map[string]any{})
	if cur, _ := h.balance(sweep); cur != 70_000 {
		t.Fatalf("a settled debit pulls money in: %v", cur)
	}
	h.fails("POST", "/ach_transfers", map[string]any{"account_id": sweep, "amount": 70_001, "statement_descriptor": "x", "account_number": "1", "routing_number": "021000021"}, 409, "invalid_operation_error", "insufficient balance")
}

func TestWiresAndRTP(t *testing.T) {
	h := newHarness(t)
	wire := h.ok("POST", "/wire_transfers", map[string]any{
		"account_id": reserve, "amount": 300_000, "external_account_id": "sandbox_external_account_operator0001",
		"creditor": map[string]any{"name": "Northstar Jet Charter"}, "remittance": map[string]any{"category": "unstructured", "unstructured": map[string]any{"message": "QR-100001"}},
	})
	if wire["status"] != "pending_creating" || wire["routing_number"] != "021000021" {
		t.Fatalf("wire: %v", wire)
	}
	if cur, _ := h.balance(reserve); cur != 700_000 {
		t.Fatalf("a wire's money leaves at once: %v", cur)
	}
	if done := h.ok("POST", "/simulations/wire_transfers/"+wire["id"].(string)+"/submit", map[string]any{}); done["status"] != "complete" || done["submission"] == nil {
		t.Fatalf("submitted: %v", done)
	}
	rtpBody := func(routing string, amount int) map[string]any {
		return map[string]any{"source_account_number_id": "sandbox_account_number_reserve00000001", "amount": amount, "creditor_name": "Northstar",
			"unstructured_remittance_information": "QR-100001", "account_number": "555000111", "routing_number": routing}
	}
	rtp := h.ok("POST", "/real_time_payments_transfers", rtpBody("021000021", 100_000))
	if rtp["status"] != "pending_submission" || rtp["account_id"] != reserve || rtp["debtor_name"] != "Goodwin Inc" {
		t.Fatalf("rtp: %v", rtp)
	}
	if cur, avail := h.balance(reserve); cur != 700_000 || avail != 600_000 {
		t.Fatalf("rtp hold: %v/%v", cur, avail)
	}
	h.ok("POST", "/simulations/real_time_payments_transfers/"+rtp["id"].(string)+"/complete", map[string]any{})
	if cur, avail := h.balance(reserve); cur != 600_000 || avail != 600_000 {
		t.Fatalf("rtp complete: %v/%v", cur, avail)
	}
	rejected := h.ok("POST", "/real_time_payments_transfers", rtpBody("021000021", 1_000))
	if out := h.ok("POST", "/simulations/real_time_payments_transfers/"+rejected["id"].(string)+"/complete", map[string]any{"rejection": map[string]any{"reject_reason_code": "account_closed"}}); out["status"] != "rejected" {
		t.Fatalf("rejected: %v", out)
	}
	if cur, avail := h.balance(reserve); cur != 600_000 || avail != 600_000 {
		t.Fatalf("a rejection moves nothing: %v/%v", cur, avail)
	}
	h.fails("POST", "/real_time_payments_transfers", rtpBody("790000064", 1), 409, "invalid_operation_error", "does not support Real-Time Payments")
}

func TestAutoComplete(t *testing.T) {
	h := newHarness(t)
	h.api.auto = 10 * time.Millisecond
	wire := h.ok("POST", "/wire_transfers", map[string]any{"account_id": reserve, "amount": 1, "account_number": "1", "routing_number": "021000021",
		"creditor": map[string]any{"name": "X"}, "remittance": map[string]any{"category": "unstructured", "unstructured": map[string]any{"message": "m"}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.ok("GET", "/wire_transfers/"+wire["id"].(string), nil)["status"] == "complete" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the wire never completed on its own")
}

func TestInboundTransfers(t *testing.T) {
	h := newHarness(t)
	wire := h.ok("POST", "/simulations/inbound_wire_transfers", map[string]any{"account_number_id": "sandbox_account_number_sweep000000001", "amount": 250_000, "debtor_name": "ACME HOLDINGS LLC"})
	if !strings.HasPrefix(wire["id"].(string), "sandbox_inbound_wire_transfer_") || wire["status"] != "accepted" || wire["account_id"] != sweep || wire["debtor_name"] != "ACME HOLDINGS LLC" {
		t.Fatalf("inbound wire: %v", wire)
	}
	tx := h.ok("GET", "/transactions/"+wire["acceptance"].(map[string]any)["transaction_id"].(string), nil)
	if tx["amount"] != 250_000.0 || tx["route_type"] != "account_number" || tx["source"].(map[string]any)["category"] != "inbound_wire_transfer" || tx["source"].(map[string]any)["inbound_wire_transfer"].(map[string]any)["transfer_id"] != wire["id"] {
		t.Fatalf("its transaction: %v", tx)
	}
	if got := h.ok("GET", "/inbound_wire_transfers/"+wire["id"].(string), nil); got["account_id"] != sweep {
		t.Fatalf("retrieve: %v", got)
	}
	reversed := h.ok("POST", "/inbound_wire_transfers/"+wire["id"].(string)+"/reverse", map[string]any{"reason": "creditor_request"})
	if reversed["status"] != "reversed" || reversed["reversal"].(map[string]any)["reason"] != "creditor_request" {
		t.Fatalf("reversed: %v", reversed)
	}
	if cur, _ := h.balance(sweep); cur != 0 {
		t.Fatalf("a reversal sends the money back: %v", cur)
	}
	h.fails("POST", "/inbound_wire_transfers/"+wire["id"].(string)+"/reverse", map[string]any{"reason": "duplicate"}, 409, "invalid_operation_error", "is reversed")

	h.ok("POST", "/simulations/inbound_ach_transfers", map[string]any{"account_number_id": "sandbox_account_number_sweep000000001", "amount": 10_000})
	h.ok("POST", "/simulations/inbound_real_time_payments_transfers", map[string]any{"account_number_id": "sandbox_account_number_sweep000000001", "amount": 5_000})
	if cur, _ := h.balance(sweep); cur != 15_000 {
		t.Fatalf("after ACH and RTP: %v", cur)
	}
	h.ok("PATCH", "/account_numbers/sandbox_account_number_sweep000000001", map[string]any{"inbound_ach": map[string]any{"debit_status": "blocked"}})
	if out := h.ok("POST", "/simulations/inbound_ach_transfers", map[string]any{"account_number_id": "sandbox_account_number_sweep000000001", "amount": -1_000}); out["status"] != "declined" {
		t.Fatalf("a blocked debit is declined: %v", out)
	}

	// Lists filter the way the SDK writes filters: dotted or bracketed.
	for _, q := range []string{"category.in=inbound_wire_transfer,inbound_ach_transfer", "category[in]=inbound_wire_transfer,inbound_ach_transfer"} {
		list := h.ok("GET", "/transactions?account_id="+sweep+"&"+q, nil)
		if n := len(list["data"].([]any)); n != 2 {
			t.Fatalf("%s: %d transactions", q, n)
		}
	}
	first := h.ok("GET", "/transactions?account_id="+sweep+"&limit=2", nil)
	if first["next_cursor"] == nil || first["data"].([]any)[0].(map[string]any)["source"].(map[string]any)["category"] != "inbound_real_time_payments_transfer_confirmation" {
		t.Fatalf("newest first, paged: %v", first)
	}
	rest := h.ok("GET", "/transactions?account_id="+sweep+"&limit=2&cursor="+first["next_cursor"].(string), nil)
	if len(rest["data"].([]any)) != 2 || rest["next_cursor"] != nil {
		t.Fatalf("second page: %v", rest)
	}
}

func TestRoutingNumbersCardsAndEntities(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		number string
		found  bool
		rtp    string
	}{{"021000021", true, "supported"}, {"021000022", false, ""}, {"790000051", true, "not_supported"}, {"790000064", true, "not_supported"}} {
		out := h.ok("GET", "/routing_numbers?routing_number="+c.number, nil)
		data := out["data"].([]any)
		if (len(data) == 1) != c.found || (c.found && data[0].(map[string]any)["real_time_payments_transfers"] != c.rtp) {
			t.Errorf("%s: %v", c.number, out)
		}
	}
	h.fails("GET", "/routing_numbers?routing_number=12", nil, 400, "invalid_parameters_error", "9 digits")

	card := h.ok("POST", "/cards", map[string]any{"account_id": reserve, "description": "GP Wallet"})
	frame := h.ok("POST", "/cards/"+card["id"].(string)+"/create_details_iframe", map[string]any{})
	exp, _ := time.Parse(time.RFC3339, frame["expires_at"].(string))
	if !strings.HasPrefix(frame["iframe_url"].(string), "https://") || !exp.After(h.clock) || !regexp.MustCompile(`^\d{4}$`).MatchString(card["last4"].(string)) {
		t.Fatalf("card: %v %v", card, frame)
	}
	// The provisioning Lambda still sends the deprecated tax_identifier.
	ent := h.ok("POST", "/entities", map[string]any{"structure": "corporation", "corporation": map[string]any{"name": "Acme Jets LLC", "tax_identifier": "602214076",
		"address": map[string]any{"line1": "1 Ramp Rd", "city": "Teterboro", "state": "NJ", "zip": "07608"}, "beneficial_owners": []any{}}})
	if ent["structure"] != "corporation" || ent["corporation"].(map[string]any)["name"] != "Acme Jets LLC" || ent["natural_person"] != nil {
		t.Fatalf("entity: %v", ent)
	}
}

func TestArriveFundAndPersistence(t *testing.T) {
	h := newHarness(t)
	got, err := h.api.Arrive(Inbound{AccountID: sweep, Amount: 120_000, Sender: "WHITFIELD FAMILY TRUST"})
	if err != nil {
		t.Fatal(err)
	}
	transfer := got["transfer"].(obj)
	if transfer.str("account_number_id") != "sandbox_account_number_sweep000000001" || got["transaction"].(obj).num("amount") != 120_000 {
		t.Fatalf("arrive: %v", got)
	}
	if _, err := h.api.Fund(sweep, 5_000); err != nil {
		t.Fatal(err)
	}
	s := h.api.Summary()
	if s.Accounts[0].ID != sweep || s.Accounts[0].Current != 125_000 || s.Accounts[1].Current != 1_000_000 || s.Transfers[0].Counterparty != "WHITFIELD FAMILY TRUST" {
		t.Fatalf("summary: %+v", s)
	}
	raw, _ := json.Marshal(h.api.Snapshot())
	restored := New(Seed{})
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	h.api = restored
	if cur, _ := h.balance(sweep); cur != 125_000 {
		t.Fatalf("restored balance: %v", cur)
	}
	restored.Reset()
	h.fails("GET", "/accounts/"+sweep, nil, 404, "object_not_found_error", sweep)
}
