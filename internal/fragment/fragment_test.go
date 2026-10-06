package fragment

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type harness struct {
	t     *testing.T
	api   *API
	token string
	clock time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, clock: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	api, err := New(Seed{
		Users:    []SeedUser{{ExternalID: "goodwin_reserve", Tags: map[string]string{"role": "goodwin_reserve"}}, {ExternalID: "goodwin_platform", Tags: map[string]string{"role": "goodwin_platform"}}},
		Accounts: []SeedAccount{{ExternalID: "shared_flyer_sweep_acct1", Name: "Shared sweep"}},
		Ledger:   testLedger,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	h.api = api
	h.api.now = func() time.Time { h.clock = h.clock.Add(time.Second); return h.clock }
	req := httptest.NewRequest(http.MethodPost, Prefix+"/oauth2/token", strings.NewReader("grant_type=client_credentials"))
	req.Header.Set("Authorization", basicAuth("id", "secret"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.api.ServeHTTP(rec, req)
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &tok) != nil || tok.ExpiresIn != 3600 {
		t.Fatalf("token: %d %s", rec.Code, rec.Body)
	}
	h.token = tok.AccessToken
	return h
}

// do sends a Billing API request and decodes the reply into a map.
func (h *harness) do(method, path string, body any) (int, map[string]any) {
	h.t.Helper()
	var reader *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = strings.NewReader(string(raw))
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, Prefix+"/billing"+path, reader)
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.api.ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		h.t.Fatalf("%s %s: content type %q", method, path, ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
	}
	return rec.Code, out
}

func (h *harness) ok(method, path string, body any, want int) map[string]any {
	h.t.Helper()
	code, out := h.do(method, path, body)
	if code != want {
		h.t.Fatalf("%s %s: status %d, want %d: %v", method, path, code, want, out)
	}
	return out
}

func (h *harness) fails(method, path string, body any, want int, text string) {
	h.t.Helper()
	code, out := h.do(method, path, body)
	if code != want {
		h.t.Fatalf("%s %s: status %d, want %d: %v", method, path, code, want, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, text) {
		h.t.Fatalf("%s %s: error %q does not contain %q", method, path, msg, text)
	}
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			s, _ := v.([]any)
			if k >= len(s) {
				return nil
			}
			v = s[k]
		}
	}
	return v
}

func tag(k, v string) map[string]string { return map[string]string{"key": k, "value": v} }

func lineItem(typ, product, user, amount string) map[string]any {
	return map[string]any{
		"type": typ, "product_id": product, "description": "", "currency_code": "USD",
		"user": map[string]string{"external_id": user}, "price": map[string]string{"amount": amount},
		"tags": []any{tag("group_id", "grp000000000001")},
	}
}

// trip seeds a client, an operator and QR-100001: the client owes 100000,
// the operator is owed 90000, and the platform's fee is $0.
func (h *harness) trip() {
	h.ok("POST", "/users", map[string]any{"external_id": "usr_client", "tags": []any{tag("role", "client")}}, 201)
	h.ok("POST", "/users", map[string]any{"external_id": "opr_operator", "tags": []any{tag("role", "operator")}}, 201)
	h.ok("POST", "/external-accounts", map[string]string{"external_id": "flyer_sweep_usr_client", "name": "usr_client - Flyer Sweep Account"}, 201)
	h.ok("POST", "/invoices", map[string]any{
		"invoice_id": "QR-100001",
		"tags":       []any{tag("client_id", "usr_client"), tag("brokerage_id", "cmp_brokerage")},
		"line_items": []any{
			lineItem("payin", "operator_net_price", "usr_client", "100000"),
			lineItem("payout", "operator_net_price", "opr_operator", "90000"),
			lineItem("payout", "goodwin_service_fee", "goodwin_platform", "0"),
		},
	}, 201)
}

func TestTokenAndAuth(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		name, body, auth string
		want             int
	}{
		{"wrong grant", "grant_type=password", basicAuth("id", "secret"), 400},
		{"no credentials", "grant_type=client_credentials", "", 401},
		{"credentials in the form", "grant_type=client_credentials&client_id=a&client_secret=b&scope=x", "", 200},
	} {
		req := httptest.NewRequest(http.MethodPost, Prefix+"/oauth2/token", strings.NewReader(c.body))
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		rec := httptest.NewRecorder()
		h.api.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.want)
		}
	}
	h.token = "not-ours"
	code, out := h.do("GET", "/users", nil)
	if code != 401 || out["message"] != "Unauthorized" {
		t.Fatalf("unauthenticated: %d %v", code, out)
	}
}

func TestUsersAndAccounts(t *testing.T) {
	h := newHarness(t)
	h.ok("POST", "/users", map[string]any{"external_id": "usr_a"}, 201)
	h.fails("POST", "/users", map[string]any{"external_id": "usr_a"}, 409, "User with external_id usr_a already exists")
	h.ok("POST", "/external-accounts", map[string]string{"external_id": "flyer_sweep_usr_a", "name": "a"}, 201)
	h.fails("POST", "/external-accounts", map[string]string{"external_id": "flyer_sweep_usr_a", "name": "a"}, 409, "already exists")
	users := dig(h.ok("GET", "/users", nil, 200), "data").([]any)
	if len(users) != 3 || dig(users, 2, "external_id") != "usr_a" || dig(users, 0, "external_id") != "goodwin_reserve" {
		t.Fatalf("users: %v", users)
	}
	updated := h.ok("PATCH", "/users/usr_a", map[string]any{"tags": map[string]any{"set": []any{tag("role", "client")}}}, 200)
	if dig(updated, "data", "tags", 0, "value") != "client" {
		t.Fatalf("user update: %v", updated)
	}
}

func TestInvoiceCreateAndRetrieve(t *testing.T) {
	h := newHarness(t)
	h.fails("POST", "/invoices", map[string]any{"invoice_id": "QR-1", "line_items": []any{lineItem("payin", "p", "usr_nobody", "1")}}, 404, "user usr_nobody not found")
	h.trip()
	h.fails("POST", "/invoices", map[string]any{"invoice_id": "QR-100001", "line_items": []any{}}, 409, "already exists")

	created := h.ok("GET", "/invoices/QR-100001", nil, 200)["data"]
	if dig(created, "version") != 1.0 || dig(created, "status") != "active" || dig(created, "created") != "2026-10-05T12:00:05.000Z" {
		t.Fatalf("invoice: %v", created)
	}
	if dig(created, "modified") != dig(created, "created") {
		t.Fatalf("a new invoice's modified is its created: %v", created)
	}
	li := dig(created, "line_items", 1)
	if dig(li, "user_id") != "opr_operator" || dig(li, "amount") != "90000" || dig(li, "price", "amount") != "90000" || dig(li, "price", "quantity") != 1.0 {
		t.Fatalf("line item: %v", li)
	}
	// Invoice users carry the external id in both fields.
	if dig(created, "users", 1, "id") != "opr_operator" || dig(created, "users", 1, "external_id") != "opr_operator" {
		t.Fatalf("users: %v", dig(created, "users"))
	}
	want := map[string]string{"payins.expected": "100000", "payouts.expected": "90000", "net.expected": "10000", "net.actual": "0", "net.remaining": "10000"}
	for path, v := range want {
		k := strings.Split(path, ".")
		if got := dig(created, "balances", 0, k[0], k[1]); got != v {
			t.Errorf("invoice balance %s = %v, want %s", path, got, v)
		}
	}
	if got := dig(created, "users", 1, "balances", 0, "net", "remaining"); got != "-90000" {
		t.Errorf("operator net remaining = %v, want -90000", got)
	}
	if dig(created, "users", 2, "balances", 0, "currency") != "USD" {
		t.Errorf("a $0 party still has a USD balance: %v", dig(created, "users", 2))
	}
	h.fails("GET", "/invoices/QR-404", nil, 404, "QR-404")
}

func TestLineItemAmountForms(t *testing.T) {
	h := newHarness(t)
	h.ok("POST", "/users", map[string]any{"external_id": "usr_c"}, 201)
	for _, c := range []struct {
		name                 string
		item                 map[string]any
		amount, unit, status string
		qty                  float64
	}{
		{"deprecated amount", map[string]any{"amount": "-2500"}, "-2500", "-2500", "", 1},
		{"unit price and quantity", map[string]any{"price": map[string]any{"unit_price": "300", "quantity": 3}}, "900", "300", "", 3},
		{"amount disagreeing with unit price", map[string]any{"price": map[string]any{"amount": "1", "unit_price": "300", "quantity": 3}}, "", "", "400", 0},
		{"no price", map[string]any{}, "", "", "400", 0},
	} {
		item := map[string]any{"type": "payin", "product_id": "p", "description": "d", "user": map[string]string{"external_id": "usr_c"}}
		for k, v := range c.item {
			item[k] = v
		}
		id := "QR-" + strings.ReplaceAll(c.name, " ", "-")
		code, out := h.do("POST", "/invoices", map[string]any{"invoice_id": id, "line_items": []any{item}})
		if c.status == "400" {
			if code != 400 {
				t.Errorf("%s: status %d", c.name, code)
			}
			continue
		}
		li := dig(out, "data", "line_items", 0)
		if code != 201 || dig(li, "amount") != c.amount || dig(li, "price", "amount") != c.amount || dig(li, "price", "unit_price") != c.unit || dig(li, "price", "quantity") != c.qty || dig(li, "currency_code") != "USD" {
			t.Errorf("%s: %d %v", c.name, code, li)
		}
	}
}

func TestInvoiceUpdate(t *testing.T) {
	h := newHarness(t)
	h.trip()
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 7, "tags": map[string]any{"set": []any{tag("a", "b")}}}, 409, "version 1, not 7")
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "tags": map[string]any{"create": []any{tag("client_id", "x")}}}, 400, `"client_id" already exists`)
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "tags": map[string]any{"update": []any{tag("updated_by", "x")}}}, 400, `"updated_by" does not exist`)
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "tags": map[string]any{"set": []any{tag("note", "a:b")}}}, 400, "must not contain #, / or :")
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "tags": map[string]any{"set": []any{tag(strings.Repeat("k", 51), "v")}}}, 400, "longer than 50")

	creates := []any{}
	for range 26 {
		creates = append(creates, lineItem("payin", "p", "usr_client", "0"))
	}
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "line_items": map[string]any{"create": creates}}, 400, "line_items create/update/delete combined may not exceed 25 operations")

	var many []any
	for i := range 9 {
		id := "usr_extra" + string(rune('a'+i))
		h.ok("POST", "/users", map[string]any{"external_id": id}, 201)
		many = append(many, lineItem("payin", "p", id, "0"))
	}
	h.fails("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 1, "line_items": map[string]any{"create": many}}, 400, "Invoice has too many distinct users. You can have up to 10 distinct users. Found 12.")

	before := h.ok("GET", "/invoices/QR-100001", nil, 200)
	itemID := dig(before, "data", "line_items", 0, "id").(string)
	updated := h.ok("PATCH", "/invoices/QR-100001", map[string]any{
		"current_invoice_version": 1,
		"tags":                    map[string]any{"create": []any{tag("updated_by", "ops@example.com")}},
		"line_items": map[string]any{
			"update": []any{map[string]any{"id": itemID, "price": map[string]any{"amount": "120000", "unit_price": "120000", "quantity": 1}, "tags": map[string]any{"set": []any{tag("note", "repriced")}}}},
		},
	}, 200)["data"]
	if dig(updated, "version") != 2.0 || dig(updated, "modified") != "2026-10-05T12:00:22.000Z" || dig(updated, "line_items", 0, "id") != itemID || dig(updated, "line_items", 0, "amount") != "120000" {
		t.Fatalf("update: %v", updated)
	}
	if dig(updated, "users") != nil {
		t.Fatalf("an update returns the plain invoice, without balances: %v", updated)
	}
	history := h.ok("GET", "/invoices/QR-100001/history", nil, 200)["data"].([]any)
	if len(history) != 2 || dig(history, 0, "version") != 1.0 || dig(history, 0, "line_items", 0, "amount") != "100000" || dig(history, 1, "version") != 2.0 {
		t.Fatalf("history: %v", history)
	}
	h.ok("PATCH", "/invoices/QR-100001", map[string]any{"current_invoice_version": 2, "line_items": map[string]any{"delete": []any{map[string]string{"id": itemID}}}}, 200)
	if n := len(dig(h.ok("GET", "/invoices/QR-100001", nil, 200), "data", "line_items").([]any)); n != 2 {
		t.Fatalf("after delete: %d line items", n)
	}
}

func TestPaymentsAndAllocations(t *testing.T) {
	h := newHarness(t)
	h.trip()
	payin := func(ext, invoice, user, amount string) map[string]any {
		allocations := []any{}
		if invoice != "" {
			allocations = append(allocations, map[string]any{"invoice_id": invoice, "type": "invoice_payin", "amount": amount, "user": map[string]string{"external_id": user}})
		}
		return map[string]any{
			"external_id": ext, "account": map[string]string{"external_id": "flyer_sweep_usr_client"},
			"posted": "2026-10-05T09:30:00Z", "currency": "USD", "amount": amount, "allocations": allocations,
			"tags": []any{tag("payment_method", "Wire")},
		}
	}
	h.fails("POST", "/transactions", map[string]any{"external_id": "x", "account": map[string]string{"external_id": "flyer_sweep_nobody"}, "posted": "2026-10-05T09:30:00Z", "currency": "USD", "amount": "1", "allocations": []any{}}, 404, "External account flyer_sweep_nobody not found")
	h.fails("POST", "/transactions", payin("inbound_wire_transfer_1", "QR-404", "usr_client", "100"), 404, "Invoice QR-404 not found")
	h.fails("POST", "/transactions", payin("inbound_wire_transfer_1", "QR-100001", "opr_operator", "100"), 400, "No matching line item found on invoice for user opr_operator with type payin and currency USD")

	tx := h.ok("POST", "/transactions", payin("inbound_wire_transfer_1", "QR-100001", "usr_client", "60000"), 201)["data"]
	if dig(tx, "unallocated_amount") != "0" || dig(tx, "version") != 1.0 || dig(tx, "posted") != "2026-10-05T09:30:00Z" || dig(tx, "account", "external_id") != "flyer_sweep_usr_client" || !strings.HasPrefix(dig(tx, "id").(string), "txn_") || len(dig(tx, "id").(string)) != 32 {
		t.Fatalf("payin: %v", tx)
	}
	h.fails("POST", "/transactions", payin("inbound_wire_transfer_1", "", "", "5"), 409, "already exists")

	inv := h.ok("GET", "/invoices/QR-100001", nil, 200)["data"]
	if dig(inv, "version") != 1.0 || dig(inv, "modified") == dig(inv, "created") {
		t.Fatalf("allocating moves the invoice's modified time and leaves its version: %v", inv)
	}
	if dig(inv, "payments", 0, "amount") != "60000" || dig(inv, "payments", 0, "type") != "payin" || dig(inv, "payments", 0, "user", "external_id") != "usr_client" || dig(inv, "payments", 0, "transaction", "external_id") != "inbound_wire_transfer_1" || dig(inv, "payments", 0, "transaction", "tags", 0, "value") != "Wire" {
		t.Fatalf("payments: %v", dig(inv, "payments"))
	}
	if got := dig(inv, "users", 0, "balances", 0, "net", "remaining"); got != "40000" {
		t.Fatalf("client still owes %v, want 40000", got)
	}

	// An unrecognised wire, then allocated by its external id.
	un := h.ok("POST", "/transactions", payin("inbound_wire_transfer_2", "", "", "40000"), 201)["data"]
	if dig(un, "unallocated_amount") != "40000" {
		t.Fatalf("unallocated: %v", un)
	}
	search := h.ok("POST", "/transactions/search", map[string]any{"filter": map[string]any{"reconciliation_status": "unreconciled", "tags": map[string]any{"all": []any{tag("payment_method", "W*")}}}, "page_info": map[string]any{"limit": 200}}, 200)
	if n := len(dig(search, "data_v2", "transactions").([]any)); n != 1 || dig(search, "data_v2", "transactions", 0, "external_id") != "inbound_wire_transfer_2" || len(dig(search, "data").([]any)) != 1 {
		t.Fatalf("unreconciled search: %v", search)
	}
	h.fails("PATCH", "/transactions/inbound_wire_transfer_2", map[string]any{"current_transaction_version": 3}, 409, "not 3")
	allocated := h.ok("PATCH", "/transactions/inbound_wire_transfer_2", map[string]any{
		"current_transaction_version": 1,
		"allocations":                 map[string]any{"create": []any{map[string]any{"invoice_id": "QR-100001", "type": "invoice_payin", "amount": "40000", "user": map[string]string{"external_id": "usr_client"}}}},
		"tags":                        map[string]any{"set": []any{tag("payment_id", "pym_1")}},
	}, 200)["data"]
	if dig(allocated, "version") != 2.0 || dig(allocated, "unallocated_amount") != "0" || dig(allocated, "tags", 1, "value") != "pym_1" {
		t.Fatalf("allocate: %v", allocated)
	}
	h.fails("PATCH", "/transactions/inbound_wire_transfer_2", map[string]any{"current_transaction_version": 2, "allocations": map[string]any{"create": []any{map[string]any{"invoice_id": "QR-100001", "type": "invoice_payin", "amount": "1", "user": map[string]string{"external_id": "usr_client"}}}}}, 400, "more than the transaction's amount")

	// Allocation ids come only from the allocation search; zeroing one keeps it.
	allocs := h.ok("POST", "/transactions/allocations/search", map[string]any{"filter": map[string]any{"invoice_id": map[string]any{"any": []string{"QR-100001"}}}}, 200)["data"].([]any)
	if len(allocs) != 2 || dig(allocs, 1, "transaction", "external_id") != "inbound_wire_transfer_2" || dig(allocs, 1, "posted") != "2026-10-05T09:30:00Z" {
		t.Fatalf("allocations: %v", allocs)
	}
	h.ok("PATCH", "/transactions/inbound_wire_transfer_2", map[string]any{"current_transaction_version": 2, "allocations": map[string]any{"update": []any{map[string]any{"id": dig(allocs, 1, "id"), "amount": "0"}}}}, 200)
	inv = h.ok("GET", "/invoices/QR-100001", nil, 200)["data"]
	if n := len(dig(inv, "payments").([]any)); n != 2 || dig(inv, "payments", 1, "amount") != "0" || dig(inv, "users", 0, "balances", 0, "payins", "actual") != "60000" {
		t.Fatalf("after unallocating: %v", inv)
	}
	history := h.ok("GET", "/transactions/inbound_wire_transfer_2/history", nil, 200)["data"].([]any)
	if len(history) != 3 || dig(history, 0, "unallocated_amount") != "40000" {
		t.Fatalf("transaction history: %v", history)
	}
}

func TestPayoutsAndOverPaidInvoices(t *testing.T) {
	h := newHarness(t)
	h.trip()
	payout := func(ext, amount string) map[string]any {
		return map[string]any{
			"external_id": ext, "account": map[string]string{"external_id": "flyer_sweep_usr_client"},
			"posted": "2026-10-05T10:00:00.000Z", "currency": "USD", "amount": "-" + amount,
			"allocations": []any{map[string]any{"invoice_id": "QR-100001", "type": "invoice_payout", "amount": amount, "user": map[string]string{"external_id": "goodwin_platform"}}},
		}
	}
	// A refund-style payout against a $0 payout line leaves the invoice over
	// its expected payouts; creating is allowed, updating is not.
	tx := h.ok("POST", "/transactions", payout("refund_QR-100001_rp1", "500"), 201)["data"]
	if dig(tx, "amount") != "-500" || dig(tx, "unallocated_amount") != "0" {
		t.Fatalf("payout: %v", tx)
	}
	allocs := h.ok("POST", "/transactions/allocations/search", map[string]any{"filter": map[string]any{"invoice_id": map[string]any{"any": []string{"QR-100001"}}}}, 200)["data"].([]any)
	h.fails("PATCH", "/transactions/refund_QR-100001_rp1", map[string]any{"current_transaction_version": 1, "allocations": map[string]any{"update": []any{map[string]any{"id": dig(allocs, 0, "id"), "amount": "0"}}}}, 400, "payouts exceed their expected amount")
	h.ok("POST", "/transactions", payout("refund_QR-100001_rp2", "1"), 201)
}

func TestInvoiceSearch(t *testing.T) {
	h := newHarness(t)
	h.trip()
	for _, id := range []string{"QR-100002", "QR-100003"} {
		h.ok("POST", "/invoices", map[string]any{"invoice_id": id, "tags": []any{tag("brokerage_id", "cmp_other")}, "line_items": []any{lineItem("payin", "p", "usr_client", "5")}}, 201)
	}
	ids := func(out map[string]any) []string {
		var got []string
		for _, inv := range dig(out, "data", "invoices").([]any) {
			got = append(got, dig(inv, "id").(string))
		}
		return got
	}
	all := h.ok("POST", "/invoices/search", map[string]any{"filter": map[string]any{"tags": map[string]any{"all": []any{}}}, "page_info": map[string]any{"limit": 2}}, 200)
	cursor, _ := dig(all, "data", "page_info", "next_cursor").(string)
	if strings.Join(ids(all), ",") != "QR-100001,QR-100002" || cursor == "" {
		t.Fatalf("first page: %v", all)
	}
	last := h.ok("POST", "/invoices/search", map[string]any{"filter": map[string]any{}, "page_info": map[string]any{"limit": 2, "after": cursor}}, 200)
	if strings.Join(ids(last), ",") != "QR-100003" || dig(last, "data", "page_info", "next_cursor") != nil {
		t.Fatalf("last page: %v", last)
	}
	h.fails("POST", "/invoices/search", map[string]any{"filter": map[string]any{}, "page_info": map[string]any{"after": "bogus"}}, 400, "cursor")

	for _, c := range []struct {
		name   string
		filter map[string]any
		want   string
	}{
		{"by brokerage tag", map[string]any{"tags": map[string]any{"all": []any{tag("brokerage_id", "cmp_other")}}}, "QR-100002,QR-100003"},
		{"client owes, wildcard role", map[string]any{"user_tag_and_balance": map[string]any{"net_remaining_balance": map[string]string{"gt": "10"}, "user_tags": map[string]any{"any": []any{tag("role", "*client*")}}}}, "QR-100001"},
		{"operators owed", map[string]any{"user_tag_and_balance": map[string]any{"net_remaining_balance": map[string]string{"lt": "0"}, "user_tags": map[string]any{"any": []any{tag("role", "operator")}}}}, "QR-100001"},
		{"non-clients owed", map[string]any{"user_tag_and_balance": map[string]any{"net_remaining_balance": map[string]string{"lt": "0"}, "user_tags": map[string]any{"not_any": []any{tag("role", "*client*")}}}}, "QR-100001"},
		{"created before the trip", map[string]any{"created": map[string]string{"before": "2026-10-05T12:00:03Z"}}, ""},
		{"open, before money arrives", map[string]any{"status": "open"}, ""},
		{"by party", map[string]any{"users": map[string]any{"any": []any{map[string]string{"external_id": "opr_operator"}}}}, "QR-100001"},
	} {
		out := h.ok("POST", "/invoices/search", map[string]any{"filter": c.filter, "page_info": map[string]any{"limit": 1}}, 200)
		if got := strings.Join(ids(out), ","); got != c.want && !(c.name == "by brokerage tag" && got == "QR-100002") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}

	batch := h.ok("POST", "/invoices/batch-get", map[string]any{"ids": []string{"QR-100003", "QR-999", "QR-100001"}}, 200)
	if strings.Join(ids(batch), ",") != "QR-100003,QR-100001" || dig(batch, "data", "not_found", 0) != "QR-999" {
		t.Fatalf("batch get: %v", batch)
	}
}

func TestPersistence(t *testing.T) {
	h := newHarness(t)
	h.trip()
	raw, _ := json.Marshal(h.api.Snapshot())
	restored, _ := New(Seed{Users: []SeedUser{{ExternalID: "stripe"}}}, "")
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	h.api = restored
	inv := h.ok("GET", "/invoices/QR-100001", nil, 200)["data"]
	if dig(inv, "users", 0, "external_id") != "usr_client" {
		t.Fatalf("restored invoice: %v", inv)
	}
	users := dig(h.ok("GET", "/users", nil, 200), "data").([]any)
	if dig(users, len(users)-1, "external_id") != "stripe" {
		t.Fatalf("seed users missing after restore: %v", users)
	}
	restored.Reset()
	h.fails("GET", "/invoices/QR-100001", nil, 404, "not found")
}

func TestMatchWildcard(t *testing.T) {
	for _, c := range []struct {
		pattern, value string
		want           bool
	}{
		{"*client*", "client", true},
		{"*client*", "flyer_client_x", true},
		{"client", "clients", false},
		{"c?ient", "client", true},
		{`a\*`, "a*", true},
		{`a\*`, "ab", false},
		{"*", "", true},
	} {
		if got := matchWildcard(c.pattern, c.value); got != c.want {
			t.Errorf("%q vs %q = %v", c.pattern, c.value, got)
		}
	}
}

func TestPaymentArrives(t *testing.T) {
	h := newHarness(t)
	h.trip()
	unrecognized, err := h.api.PaymentArrives(Payin{Account: "shared_flyer_sweep_acct9", Amount: 250000, ReceivedFrom: "ACME HOLDINGS LLC", Tags: map[string]string{"brokerage_id": "cmp_brokerage"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(unrecognized["external_id"].(string), "sandbox_inbound_wire_transfer_") || unrecognized["unallocated_amount"] != "250000" || dig(unrecognized, "tags", 0, "value") != "Wire" || dig(unrecognized, "tags", 1, "value") != "ACME HOLDINGS LLC" || dig(unrecognized, "tags", 2, "key") != "brokerage_id" {
		t.Fatalf("unrecognized wire: %v", unrecognized)
	}
	listed := h.ok("POST", "/transactions/search", map[string]any{"filter": map[string]any{"reconciliation_status": "unreconciled", "tags": map[string]any{"all": []any{tag("brokerage_id", "cmp_brokerage")}}}}, 200)
	if dig(listed, "data_v2", "transactions", 0, "id") != unrecognized["id"] {
		t.Fatalf("the unrecognized wire is listed for its brokerage: %v", listed)
	}

	if _, err := h.api.PaymentArrives(Payin{Account: "flyer_sweep_usr_client", Amount: 100000, Method: "ACH", InvoiceID: "QR-100001", User: "usr_client", ExternalID: "sandbox_inbound_ach_transfer_1"}); err != nil {
		t.Fatal(err)
	}
	summary := h.api.Summary()
	if summary.Invoices[0].ID != "QR-100001" || summary.Invoices[0].PayinsActual != "100000" || summary.Invoices[0].Parties[0] != (PartySummary{"usr_client", "0"}) {
		t.Fatalf("summary: %+v", summary.Invoices[0])
	}
	if summary.Transactions[0].ExternalID != "sandbox_inbound_ach_transfer_1" || summary.Transactions[0].Invoices[0] != "QR-100001" || summary.Transactions[1].Account != "shared_flyer_sweep_acct9" {
		t.Fatalf("transactions: %+v", summary.Transactions)
	}
	for _, bad := range []Payin{
		{Account: "flyer_sweep_usr_client", Amount: 1, Method: "Cheque"},
		{Account: "flyer_sweep_usr_client", Amount: 0},
		{Account: "flyer_sweep_usr_client", Amount: 1, InvoiceID: "QR-100001"},
	} {
		if _, err := h.api.PaymentArrives(bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	if status, body := h.api.Billing("GET", "/invoices/QR-100001", nil); status != 200 || !strings.Contains(string(body), `"payins"`) {
		t.Fatalf("billing without a token: %d %s", status, body)
	}
}

func TestSeedCreatesOnlyWhatIsMissing(t *testing.T) {
	h := newHarness(t)
	req := SeedRequest{
		Users:    []createUserBody{{ExternalID: "usr_client", Tags: []Tag{{"role", "client"}}}, {ExternalID: "goodwin_reserve"}},
		Accounts: []createAccountBody{{ExternalID: "flyer_sweep_usr_client"}},
	}
	var raw []byte
	raw, _ = json.Marshal(map[string]any{"invoice_id": "QR-1", "line_items": []any{lineItem("payin", "operator_net_price", "usr_client", "500")}})
	var inv createInvoiceBody
	_ = json.Unmarshal(raw, &inv)
	req.Invoices = []createInvoiceBody{inv}
	first, err := h.api.Seed(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(first.Created, ",") != "user usr_client,account flyer_sweep_usr_client,invoice QR-1" || strings.Join(first.Existing, ",") != "user goodwin_reserve" {
		t.Fatalf("first seed: %+v", first)
	}
	again, err := h.api.Seed(req)
	if err != nil || len(again.Created) != 0 || len(again.Existing) != 4 {
		t.Fatalf("second seed: %+v %v", again, err)
	}
	req.Invoices[0].InvoiceID = "QR-2"
	req.Invoices[0].LineItems[0].User = userRef{ExternalID: "usr_unknown"}
	if _, err := h.api.Seed(req); err == nil || !strings.Contains(err.Error(), "invoice QR-2: user usr_unknown not found") {
		t.Fatalf("a seed naming an unknown user: %v", err)
	}
}
