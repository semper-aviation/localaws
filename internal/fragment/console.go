package fragment

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"
)

// What the dashboard, TUI, CLI and scenarios use: a summary of the
// workspace, the money that arrives from outside (what a bank integration
// records), and the Billing API without a token.

// InvoiceSummary is one invoice's line in a listing, in USD.
type InvoiceSummary struct {
	ID              string            `json:"id"`
	Version         int64             `json:"version"`
	Created         string            `json:"created"`
	Modified        string            `json:"modified,omitempty"`
	Tags            map[string]string `json:"tags"`
	LineItems       int               `json:"lineItems"`
	Payments        int               `json:"payments"`
	PayinsExpected  string            `json:"payinsExpected"`
	PayinsActual    string            `json:"payinsActual"`
	PayoutsExpected string            `json:"payoutsExpected"`
	PayoutsActual   string            `json:"payoutsActual"`
	NetActual       string            `json:"netActual"`
	Parties         []PartySummary    `json:"parties"`
}

// PartySummary is a party's USD net remaining: positive owes the invoice,
// negative is owed by it.
type PartySummary struct {
	ExternalID   string `json:"externalId"`
	NetRemaining string `json:"netRemaining"`
}

// TransactionSummary is one transaction's line in a listing.
type TransactionSummary struct {
	ID          string            `json:"id"`
	ExternalID  string            `json:"externalId"`
	Account     string            `json:"account"`
	Amount      string            `json:"amount"`
	Unallocated string            `json:"unallocated"`
	Currency    string            `json:"currency"`
	Posted      string            `json:"posted"`
	Version     int64             `json:"version"`
	Invoices    []string          `json:"invoices"`
	Tags        map[string]string `json:"tags"`
}

// EntrySummary is one ledger entry's line in a listing.
type EntrySummary struct {
	ID     string            `json:"id"`
	Type   string            `json:"type"`
	Posted string            `json:"posted"`
	Groups map[string]string `json:"groups"`
	Lines  []string          `json:"lines"`
}

// Summary is the workspace at a glance, newest first.
type Summary struct {
	Invoices      []InvoiceSummary     `json:"invoices"`
	Transactions  []TransactionSummary `json:"transactions"`
	Users         []*User              `json:"users"`
	Accounts      []*Account           `json:"accounts"`
	LedgerEntries []EntrySummary       `json:"ledgerEntries"`
}

func tagMap(tags []Tag) map[string]string {
	out := map[string]string{}
	for _, t := range tags {
		if _, ok := out[t.Key]; !ok {
			out[t.Key] = t.Value
		}
	}
	return out
}

// Summary lists the workspace.
func (a *API) Summary() Summary {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.s
	out := Summary{Invoices: []InvoiceSummary{}, Transactions: []TransactionSummary{}, Users: append([]*User{}, s.Users...), Accounts: append([]*Account{}, s.Accounts...), LedgerEntries: []EntrySummary{}}
	for i := len(s.Invoices) - 1; i >= 0; i-- {
		d := s.detail(s.Invoices[i])
		row := InvoiceSummary{
			ID: d.ID, Version: d.Version, Created: d.Created, Modified: d.Modified, Tags: tagMap(d.Tags),
			LineItems: len(d.LineItems), Payments: len(d.Payments), Parties: []PartySummary{},
			PayinsExpected: "0", PayinsActual: "0", PayoutsExpected: "0", PayoutsActual: "0", NetActual: "0",
		}
		for _, b := range d.Balances {
			if b.Currency == "USD" {
				row.PayinsExpected, row.PayinsActual = b.Payins.Expected, b.Payins.Actual
				row.PayoutsExpected, row.PayoutsActual, row.NetActual = b.Payouts.Expected, b.Payouts.Actual, b.Net.Actual
			}
		}
		for _, u := range d.Users {
			for _, b := range u.Balances {
				if b.Currency == "USD" {
					row.Parties = append(row.Parties, PartySummary{u.ExternalID, b.Net.Remaining})
				}
			}
		}
		out.Invoices = append(out.Invoices, row)
	}
	for i := len(s.Transactions) - 1; i >= 0; i-- {
		tx := s.Transactions[i]
		row := TransactionSummary{
			ID: tx.ID, ExternalID: tx.ExternalID, Account: s.accountByID[tx.AccountID].ExternalID,
			Amount: amountString(tx.Amount), Unallocated: amountString(tx.unallocated()), Currency: tx.Currency,
			Posted: tx.posted(), Version: tx.Version, Invoices: []string{}, Tags: tagMap(tx.Tags),
		}
		for _, al := range tx.Allocations {
			if al.Amount != 0 && !slices.Contains(row.Invoices, al.InvoiceID) {
				row.Invoices = append(row.Invoices, al.InvoiceID)
			}
		}
		out.Transactions = append(out.Transactions, row)
	}
	entries := append([]*LedgerEntry{}, s.Ledger.Entries...)
	sortNewest(entries)
	for _, e := range entries[:min(len(entries), 200)] {
		row := EntrySummary{ID: e.ID, Type: e.Type, Posted: stamp(e.Posted), Groups: tagMap(e.Groups)}
		for _, ln := range e.Lines {
			row.Lines = append(row.Lines, fmt.Sprintf("%s %s %s", ln.Account, amountString(ln.Amount), ln.Currency))
		}
		out.LedgerEntries = append(out.LedgerEntries, row)
	}
	return out
}

// Payin is money arriving at a bank account the workspace books: the
// transaction a bank integration records when a wire, ACH or RTP lands.
type Payin struct {
	// Account is the external account's external_id; it is created if the
	// workspace lacks it.
	Account string `json:"account"`
	// Amount is in cents.
	Amount int64 `json:"amount"`
	// Method is Wire (the default), ACH or RTP.
	Method string `json:"method"`
	// ExternalID defaults to a sandbox Increase inbound transfer id for the
	// method.
	ExternalID   string `json:"externalId"`
	ReceivedFrom string `json:"receivedFrom"`
	Memo         string `json:"memo"`
	// Tags are added as given (brokerage_id, broker_id, client_id...).
	Tags map[string]string `json:"tags"`
	// InvoiceID and User allocate the payment on arrival; without an
	// invoice it arrives unallocated (unrecognized) and User is ignored.
	InvoiceID string `json:"invoiceId"`
	User      string `json:"user"`
	Posted    string `json:"posted"`
}

var inboundPrefix = map[string]string{
	"Wire": "sandbox_inbound_wire_transfer_",
	"ACH":  "sandbox_inbound_ach_transfer_",
	"RTP":  "sandbox_inbound_real_time_payments_transfer_",
}

// PaymentArrives records an inbound payment.
func (a *API) PaymentArrives(p Payin) (map[string]any, error) {
	if p.Method == "" {
		p.Method = "Wire"
	}
	prefix, ok := inboundPrefix[p.Method]
	if !ok {
		return nil, fmt.Errorf("method %q must be Wire, ACH or RTP", p.Method)
	}
	if p.Account == "" || p.Amount <= 0 {
		return nil, fmt.Errorf("a payment needs an account and a positive amount in cents")
	}
	if p.InvoiceID != "" && p.User == "" {
		return nil, fmt.Errorf("allocating to invoice %s needs the user paying it", p.InvoiceID)
	}
	if p.ExternalID == "" {
		// Increase's ids end in 20 lowercase letters and digits.
		p.ExternalID = prefix + randomFrom("0123456789abcdefghijklmnopqrstuvwxyz", 20)
	}
	if p.Posted == "" {
		p.Posted = stamp(a.now())
	}
	tags := []Tag{{"payment_method", p.Method}}
	if p.ReceivedFrom != "" {
		tags = append(tags, Tag{"received_from", p.ReceivedFrom})
	}
	if p.Memo != "" {
		tags = append(tags, Tag{"memo", p.Memo})
	}
	extra := make([]Tag, 0, len(p.Tags))
	for k, v := range p.Tags {
		extra = append(extra, Tag{k, v})
	}
	sortTags(extra)
	tags = append(tags, extra...)
	allocations := []any{}
	if p.InvoiceID != "" {
		allocations = append(allocations, map[string]any{"invoice_id": p.InvoiceID, "type": "invoice_payin", "amount": amountString(p.Amount), "user": map[string]string{"external_id": p.User}})
	}
	if status, body := a.Billing(http.MethodPost, "/external-accounts", map[string]string{"external_id": p.Account, "name": p.Account}); status != 201 && status != 409 {
		return nil, fmt.Errorf("creating account %s: %s", p.Account, body)
	}
	status, body := a.Billing(http.MethodPost, "/transactions", map[string]any{
		"external_id": p.ExternalID, "account": map[string]string{"external_id": p.Account}, "posted": p.Posted,
		"currency": "USD", "amount": amountString(p.Amount), "allocations": allocations, "tags": tags,
	})
	if status != 201 {
		return nil, fmt.Errorf("%s", body)
	}
	var out struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Data, nil
}

// Billing calls the Billing API (path relative to /billing) without a
// token, as a bank integration or a test would; body is JSON-encoded.
func (a *API) Billing(method, path string, body any) (int, []byte) {
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case []byte:
		reader = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, Prefix+"/billing"+path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	parts, ok := segments(strings.SplitN(req.URL.EscapedPath(), "/billing", 2)[1])
	if !ok {
		return 400, []byte(`{"error":"path is not valid","code":"validation_error"}`)
	}
	a.mu.Lock()
	status, out, mutated, err := a.dispatch(req, parts)
	a.mu.Unlock()
	if err != nil {
		writeError(rec, err)
		return rec.Code, rec.Body.Bytes()
	}
	if mutated {
		a.changed()
	}
	writeJSON(rec, status, out)
	return rec.Code, rec.Body.Bytes()
}

// LedgerEntryRequest posts a ledger entry by type, as the systems that
// write a ledger do.
type LedgerEntryRequest struct {
	Type        string         `json:"type"`
	TypeVersion int            `json:"typeVersion"`
	Parameters  map[string]any `json:"parameters"`
	Posted      string         `json:"posted"`
}

// PostEntry posts r.
func (a *API) PostEntry(r LedgerEntryRequest) (EntrySummary, error) {
	var posted *time.Time
	if r.Posted != "" {
		t, err := time.Parse(time.RFC3339Nano, r.Posted)
		if err != nil {
			return EntrySummary{}, fmt.Errorf("posted %q is not an ISO 8601 date-time", r.Posted)
		}
		posted = &t
	}
	e, err := a.AddEntry(r.Type, r.TypeVersion, r.Parameters, posted)
	if err != nil {
		return EntrySummary{}, err
	}
	row := EntrySummary{ID: e.ID, Type: e.Type, Posted: stamp(e.Posted), Groups: tagMap(e.Groups)}
	for _, ln := range e.Lines {
		row.Lines = append(row.Lines, fmt.Sprintf("%s %s %s", ln.Account, amountString(ln.Amount), ln.Currency))
	}
	return row, nil
}

// SeedRequest is Billing objects in the API's own create shapes; what
// already exists (by external_id or invoice_id) is left as it is, so a seed
// can run again.
type SeedRequest struct {
	Users        []createUserBody        `json:"users"`
	Accounts     []createAccountBody     `json:"accounts"`
	Invoices     []createInvoiceBody     `json:"invoices"`
	Transactions []createTransactionBody `json:"transactions"`
}

// SeedResult names what a seed created and what was already there.
type SeedResult struct {
	Created  []string `json:"created"`
	Existing []string `json:"existing"`
}

// Seed creates what req names and the workspace lacks: users and accounts
// first, so invoices and transactions can name them.
func (a *API) Seed(req SeedRequest) (SeedResult, error) {
	a.mu.Lock()
	out := SeedResult{Created: []string{}, Existing: []string{}}
	now := a.now().UTC()
	err := func() error {
		for _, u := range req.Users {
			if a.s.userByExt[u.ExternalID] != nil {
				out.Existing = append(out.Existing, "user "+u.ExternalID)
				continue
			}
			if _, err := a.s.createUser(u); err != nil {
				return err
			}
			out.Created = append(out.Created, "user "+u.ExternalID)
		}
		for _, acct := range req.Accounts {
			if a.s.accountByExt[acct.ExternalID] != nil {
				out.Existing = append(out.Existing, "account "+acct.ExternalID)
				continue
			}
			if acct.Name == "" {
				acct.Name = acct.ExternalID
			}
			if _, err := a.s.createAccount(acct); err != nil {
				return err
			}
			out.Created = append(out.Created, "account "+acct.ExternalID)
		}
		for _, inv := range req.Invoices {
			if a.s.invoiceByID[inv.InvoiceID] != nil {
				out.Existing = append(out.Existing, "invoice "+inv.InvoiceID)
				continue
			}
			if _, err := a.s.createInvoice(inv, now); err != nil {
				return fmt.Errorf("invoice %s: %w", inv.InvoiceID, err)
			}
			out.Created = append(out.Created, "invoice "+inv.InvoiceID)
		}
		for _, tx := range req.Transactions {
			if a.s.txByExt[tx.ExternalID] != nil {
				out.Existing = append(out.Existing, "transaction "+tx.ExternalID)
				continue
			}
			if _, err := a.s.createTransaction(tx, now); err != nil {
				return fmt.Errorf("transaction %s: %w", tx.ExternalID, err)
			}
			out.Created = append(out.Created, "transaction "+tx.ExternalID)
		}
		return nil
	}()
	a.mu.Unlock()
	if len(out.Created) > 0 {
		a.changed()
	}
	return out, err
}
