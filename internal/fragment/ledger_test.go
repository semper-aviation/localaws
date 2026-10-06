package fragment

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// testLedger is two entry types in Fragment's schema format: a client's wire
// landing in a brokerage's flyer sweep, and a reserve top-up of it.
var testLedger = func() LedgerConfig {
	var c LedgerConfig
	if err := json.Unmarshal([]byte(`{
	  "accounts": ["assets/cash/increase/brokerage:cmpB/flyer-sweep:usrSeeded"],
	  "entryTypes": [
	    {"type": "client-wire-received", "typeVersion": 2,
	     "lines": [
	       {"key": "sweep", "account": {"path": "assets/cash/increase/brokerage:{{brokerage_id}}/flyer-sweep:{{flyer_id}}"}, "amount": "{{amount}}", "tx": {"externalId": "{{tx_id}}"}},
	       {"key": "receivable", "account": {"path": "assets/Receivables/brokerage:{{brokerage_id}}/flyer:{{flyer_id}}"}, "amount": "-{{amount}}"}],
	     "groups": [{"key": "trip_id", "value": "{{trip_id}}"}, {"key": "payment_id", "value": "{{payment_id}}"}],
	     "tags": [{"key": "brokerage_id", "value": "{{brokerage_id}}"}]},
	    {"type": "jit-reserve-to-flyer-sweep", "typeVersion": 4,
	     "lines": [
	       {"key": "sweep", "account": {"path": "assets/cash/increase/brokerage:{{brokerage_id}}/flyer-sweep:{{flyer_sweep_id}}"}, "amount": "{{amount}}", "tx": {"externalId": "{{tx_id_1}}"}},
	       {"key": "reserve", "account": {"path": "assets/cash/increase/goodwin-reserve"}, "amount": "0 - {{amount}}", "tx": {"externalId": "{{tx_id}}"}}],
	     "groups": [{"key": "trip_id", "value": "{{trip_id}}"}]}
	  ]}`), &c); err != nil {
		panic(err)
	}
	return c
}()

func documents(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/ledger-documents.graphql")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, block := range strings.Split(string(raw), "# ===== ")[1:] {
		name, body, _ := strings.Cut(block, "\n")
		out[name] = body
	}
	return out
}

func (h *harness) gql(doc string, vars map[string]any) map[string]any {
	h.t.Helper()
	raw, _ := json.Marshal(map[string]any{"query": doc, "variables": vars})
	req := httptest.NewRequest(http.MethodPost, Prefix+"/graphql", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.api.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		h.t.Fatalf("graphql: %d %s", rec.Code, rec.Body)
	}
	return out
}

var ledgerVar = map[string]any{"ik": "goodwin-ledger"}

func (h *harness) wire(trip, payment, tx, amount string, posted time.Time) {
	h.t.Helper()
	if _, err := h.api.AddEntry("client-wire-received", 2, map[string]any{
		"brokerage_id": "cmpB", "flyer_id": "usrC", "amount": amount, "tx_id": tx, "trip_id": trip, "payment_id": payment,
	}, &posted); err != nil {
		h.t.Fatal(err)
	}
}

func TestLedgerAccounts(t *testing.T) {
	h, docs := newHarness(t), documents(t)
	sweep := "assets/cash/increase/brokerage:cmpB/flyer-sweep:usrC"
	out := h.gql(docs["GetAggregatedLedgerAccountBalance"], map[string]any{"ledgerAccount": map[string]any{"path": sweep, "ledger": ledgerVar}})
	if msg, _ := dig(out, "errors", 0, "message").(string); !strings.Contains(msg, "Not found") {
		t.Fatalf("an account nothing posted to: %v", out)
	}
	seeded := h.gql(docs["GetAggregatedLedgerAccountBalance"], map[string]any{"ledgerAccount": map[string]any{"path": "assets/cash/increase/brokerage:cmpB/flyer-sweep:usrSeeded", "ledger": ledgerVar}})
	if dig(seeded, "data", "ledgerAccount", "balance") != "0" {
		t.Fatalf("a configured account: %v", seeded)
	}

	h.wire("QR-100001", "inbound_wire_transfer_1", "transaction_1", "25000", time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))
	h.wire("QR-100002", "inbound_wire_transfer_2", "transaction_2", "5000", time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC))
	out = h.gql(docs["GetAggregatedLedgerAccountBalance"], map[string]any{"ledgerAccount": map[string]any{"path": sweep, "ledger": ledgerVar}})
	if dig(out, "data", "ledgerAccount", "balance") != "30000" || dig(out, "errors") != nil {
		t.Fatalf("balance: %v", out)
	}
	// A parent's balance includes its children's.
	out = h.gql(docs["GetAggregatedLedgerAccountBalance"], map[string]any{"ledgerAccount": map[string]any{"path": "assets/Receivables", "ledger": ledgerVar}})
	if dig(out, "data", "ledgerAccount", "balance") != "-30000" {
		t.Fatalf("aggregated: %v", out)
	}

	vars := map[string]any{"ledgerAccount": map[string]any{"path": "assets/cash/increase/brokerage:cmpB", "ledger": ledgerVar}, "first": 1}
	first := h.gql(docs["GetChildAccountBalances"], vars)
	kids := dig(first, "data", "ledgerAccount", "childLedgerAccounts")
	if dig(kids, "nodes", 0, "path") != sweep || dig(kids, "nodes", 0, "ownBalance") != "30000" || dig(kids, "pageInfo", "hasNextPage") != true {
		t.Fatalf("first child page: %v", kids)
	}
	vars["after"] = dig(kids, "pageInfo", "endCursor")
	second := dig(h.gql(docs["GetChildAccountBalances"], vars), "data", "ledgerAccount", "childLedgerAccounts")
	if dig(second, "nodes", 0, "path") != "assets/cash/increase/brokerage:cmpB/flyer-sweep:usrSeeded" || dig(second, "pageInfo", "hasNextPage") != false {
		t.Fatalf("second child page: %v", second)
	}
}

func TestLedgerGroupsAndEntries(t *testing.T) {
	h, docs := newHarness(t), documents(t)
	h.wire("QR-100001", "inbound_wire_transfer_1", "transaction_1", "25000", time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC))
	h.wire("QR-100001", "inbound_wire_transfer_2", "transaction_2", "5000", time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC))

	out := h.gql(docs["ListLedgerEntryGroupsWithBalances"], map[string]any{
		"ledger": ledgerVar,
		"filter": map[string]any{"key": map[string]any{"equalTo": "trip_id"}, "balance": map[string]any{
			"account": map[string]any{"path": map[string]any{"matches": "assets/Receivables/brokerage:cmpB/flyer:*"}}, "currency": map[string]any{"equalTo": map[string]any{"code": "USD"}}, "ownBalance": map[string]any{"lte": -1}}},
		"balanceFilter": map[string]any{"account": map[string]any{"path": map[string]any{"matches": "assets/cash/increase/brokerage:cmpB/flyer-sweep:*"}}},
		"first":         200, "after": nil, "before": nil,
	})
	groups := dig(out, "data", "ledger", "ledgerEntryGroups")
	if dig(groups, "nodes", 0, "value") != "QR-100001" || dig(groups, "nodes", 0, "balances", "nodes", 0, "ownBalance") != "30000" || dig(groups, "nodes", 1) != nil {
		t.Fatalf("trip groups: %v", groups)
	}
	if dig(groups, "nodes", 0, "balances", "nodes", 1) != nil {
		t.Fatalf("the balance filter keeps only flyer-sweep rows: %v", dig(groups, "nodes", 0, "balances"))
	}

	out = h.gql(docs["ListLedgerEntryGroupsWithLedgerEntries"], map[string]any{
		"ledger":            ledgerVar,
		"groupFilter":       map[string]any{"key": map[string]any{"equalTo": "payment_id"}, "value": map[string]any{"equalTo": "inbound_wire_transfer_2"}},
		"ledgerEntryFilter": map[string]any{"type": map[string]any{"in": []string{"client-wire-received"}}},
		"first":             200,
	})
	entry := dig(out, "data", "ledger", "ledgerEntryGroups", "nodes", 0, "ledgerEntries", "nodes", 0)
	if dig(entry, "parameters", "amount") != "5000" || dig(entry, "posted") != "2026-10-03T09:00:00.000Z" || dig(entry, "groups", 0, "value") != "QR-100001" {
		t.Fatalf("payment group entry: %v", entry)
	}

	out = h.gql(docs["ListLedgerEntries"], map[string]any{
		"ledger":            ledgerVar,
		"ledgerEntryFilter": map[string]any{"type": map[string]any{"equalTo": "client-wire-received"}, "tag": map[string]any{"equalTo": map[string]any{"key": "brokerage_id", "value": "cmpB"}}},
		"first":             1,
	})
	entries := dig(out, "data", "ledger", "ledgerEntries")
	if dig(entries, "nodes", 0, "parameters", "tx_id") != "transaction_2" || dig(entries, "pageInfo", "hasNextPage") != true {
		t.Fatalf("newest entry first: %v", entries)
	}
}

func TestReconcileTx(t *testing.T) {
	h, docs := newHarness(t), documents(t)
	vars := map[string]any{
		"ledgerIk": "goodwin-ledger", "ik": "ignored", "increase_goodwin_aog_reserve_external_id": "account_reserve", "link_id": "link_1",
		"increase_flyer_sweep_external_id": "account_sweep", "description": "ops@example.com: QR-100001 - Transfer from Goodwin Reserve to flyer sweep account",
		"amount": "7000", "tx_id": "transaction_from_reserve", "brokerage_id": "cmpB", "flyer_sweep_id": "usrC",
		"tx_id_1": "transaction_into_sweep", "trip_id": "QR-100001", "executor_user_id": "usrAdmin",
	}
	out := h.gql(docs["ReconcileJitReserveToFlyerSweep_V4"], vars)
	result := dig(out, "data", "reconcileTx")
	if dig(result, "__typename") != "ReconcileTxResult" || dig(result, "isIkReplay") != false || dig(result, "entry", "type") != "jit-reserve-to-flyer-sweep" || dig(result, "entry", "description") != vars["description"] {
		t.Fatalf("reconcile: %v", out)
	}
	if dig(result, "lines", 1, "amount") != "-7000" || dig(result, "lines", 1, "account", "path") != "assets/cash/increase/goodwin-reserve" || dig(result, "lines", 0, "tx", "externalId") != "transaction_into_sweep" {
		t.Fatalf("lines: %v", dig(result, "lines"))
	}
	again := dig(h.gql(docs["ReconcileJitReserveToFlyerSweep_V4"], vars), "data", "reconcileTx")
	if dig(again, "isIkReplay") != true || dig(again, "entry", "id") != dig(result, "entry", "id") {
		t.Fatalf("a second reconcile of the same transactions replays: %v", again)
	}
	balance := h.gql(docs["GetAggregatedLedgerAccountBalance"], map[string]any{"ledgerAccount": map[string]any{"path": "assets/cash/increase/brokerage:cmpB/flyer-sweep:usrC", "ledger": ledgerVar}})
	if dig(balance, "data", "ledgerAccount", "balance") != "7000" {
		t.Fatalf("posted once: %v", balance)
	}

	delete(vars, "amount")
	vars["tx_id"], vars["tx_id_1"] = "transaction_3", "transaction_4"
	missing := dig(h.gql(docs["ReconcileJitReserveToFlyerSweep_V4"], vars), "data", "reconcileTx")
	if dig(missing, "__typename") != "BadRequestError" || dig(missing, "message") != "parameter amount is missing" || dig(missing, "retryable") != false {
		t.Fatalf("missing parameter: %v", missing)
	}
	unknown := dig(h.gql(strings.Replace(docs["ReconcileJitReserveToFlyerSweep_V4"], `"jit-reserve-to-flyer-sweep"`, `"no-such-type"`, 1), vars), "data", "reconcileTx")
	if dig(unknown, "__typename") != "BadRequestError" || !strings.Contains(dig(unknown, "message").(string), "no-such-type") {
		t.Fatalf("unknown type: %v", unknown)
	}
}

func TestLedgerSchemaFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/schema.jsonc", []byte(`{
	  // a Fragment schema
	  "key": "test",
	  "ledgerEntries": {"types": [{"type": "fee", "lines": [{"key": "a", "account": {"path": "income/fees"}, "amount": "{{a}} + {{b}} - 1"}]}]}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	types, err := LedgerConfig{Schema: "schema.jsonc"}.LoadEntryTypes(dir)
	if err != nil || len(types) != 1 {
		t.Fatalf("%v %v", types, err)
	}
	e, aerr := post(types[0], map[string]any{"a": "10", "b": 5}, time.Now(), time.Now())
	if aerr != nil || e.Lines[0].Amount != 14 {
		t.Fatalf("%+v %v", e, aerr)
	}
}
