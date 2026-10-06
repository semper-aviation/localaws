package fragment

import (
	"sort"
	"strings"
)

// The JSON Fragment returns. Invoice users and line items name a user by its
// external_id; payments and allocations give both ids
// (https://fragment.dev/api-reference, Invoice, InvoiceDetail, Transaction).

type priceJSON struct {
	Amount    string `json:"amount"`
	UnitPrice string `json:"unit_price"`
	Quantity  int64  `json:"quantity"`
}

type lineItemJSON struct {
	ID          string    `json:"id"`
	Type        string    `json:"type"`
	ProductID   string    `json:"product_id"`
	Amount      string    `json:"amount"`
	Price       priceJSON `json:"price"`
	Currency    string    `json:"currency_code"`
	Description string    `json:"description"`
	UserID      string    `json:"user_id"`
	Tags        []Tag     `json:"tags"`
}

type invoiceJSON struct {
	ID          string         `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	Status      string         `json:"status"`
	LineItems   []lineItemJSON `json:"line_items"`
	Created     string         `json:"created"`
	Modified    string         `json:"modified,omitempty"`
	Version     int64          `json:"version"`
	Tags        []Tag          `json:"tags"`
}

type bucket struct {
	Expected  string `json:"expected"`
	Actual    string `json:"actual"`
	Remaining string `json:"remaining"`
}

type balanceJSON struct {
	Currency string `json:"currency"`
	Payins   bucket `json:"payins"`
	Payouts  bucket `json:"payouts"`
	Net      bucket `json:"net"`
}

type invoiceUserJSON struct {
	ID         string        `json:"id"`
	ExternalID string        `json:"external_id"`
	Balances   []balanceJSON `json:"balances"`
}

type refJSON struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
}

type paymentTxJSON struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	Tags       []Tag  `json:"tags"`
}

type paymentJSON struct {
	Amount      string        `json:"amount"`
	Currency    string        `json:"currency"`
	Transaction paymentTxJSON `json:"transaction"`
	Type        string        `json:"type"`
	Posted      string        `json:"posted"`
	User        refJSON       `json:"user"`
}

type invoiceDetailJSON struct {
	invoiceJSON
	Users    []invoiceUserJSON `json:"users"`
	Balances []balanceJSON     `json:"balances"`
	Payments []paymentJSON     `json:"payments"`
}

type allocationJSON struct {
	InvoiceID string  `json:"invoice_id"`
	Amount    string  `json:"amount"`
	Type      string  `json:"type"`
	User      refJSON `json:"user"`
}

type transactionJSON struct {
	ID          string           `json:"id"`
	ExternalID  string           `json:"external_id"`
	Account     refJSON          `json:"account"`
	Posted      string           `json:"posted"`
	Currency    string           `json:"currency"`
	Amount      string           `json:"amount"`
	Allocations []allocationJSON `json:"allocations"`
	Tags        []Tag            `json:"tags"`
	Unallocated string           `json:"unallocated_amount"`
	Created     string           `json:"created"`
	Modified    string           `json:"modified,omitempty"`
	Version     int64            `json:"version"`
}

type allocationSearchJSON struct {
	ID          string  `json:"id"`
	InvoiceID   string  `json:"invoice_id"`
	Amount      string  `json:"amount"`
	Type        string  `json:"type"`
	User        refJSON `json:"user"`
	Posted      string  `json:"posted"`
	Transaction refJSON `json:"transaction"`
}

func tagsOrEmpty(tags []Tag) []Tag {
	if tags == nil {
		return []Tag{}
	}
	return tags
}

func (s *store) renderInvoice(inv *Invoice) invoiceJSON {
	out := invoiceJSON{
		ID: inv.ID, WorkspaceID: s.Workspace, Status: "active",
		LineItems: make([]lineItemJSON, 0, len(inv.LineItems)),
		Created:   stamp(inv.Created), Version: inv.Version, Tags: tagsOrEmpty(inv.Tags),
	}
	if inv.Modified != nil {
		out.Modified = stamp(*inv.Modified)
	}
	for _, li := range inv.LineItems {
		amount := amountString(li.Amount)
		out.LineItems = append(out.LineItems, lineItemJSON{
			ID: li.ID, Type: li.Type, ProductID: li.ProductID, Amount: amount,
			Price:    priceJSON{Amount: amount, UnitPrice: amountString(li.UnitPrice), Quantity: li.Quantity},
			Currency: li.Currency, Description: li.Description, UserID: s.externalID(li.UserID),
			Tags: tagsOrEmpty(li.Tags),
		})
	}
	return out
}

// totals is one party's (or the invoice's) sums in one currency.
type totals struct{ payinsExpected, payinsActual, payoutsExpected, payoutsActual int64 }

func (t totals) json(currency string) balanceJSON {
	b := func(expected, actual int64) bucket {
		return bucket{amountString(expected), amountString(actual), amountString(expected - actual)}
	}
	return balanceJSON{
		Currency: currency,
		Payins:   b(t.payinsExpected, t.payinsActual),
		Payouts:  b(t.payoutsExpected, t.payoutsActual),
		// Net is payins less payouts: positive means the party owes the invoice.
		Net: b(t.payinsExpected-t.payoutsExpected, t.payinsActual-t.payoutsActual),
	}
}

// byCurrency renders USD first, then the rest alphabetically.
func byCurrency(m map[string]*totals) []balanceJSON {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if (keys[i] == "USD") != (keys[j] == "USD") {
			return keys[i] == "USD"
		}
		return keys[i] < keys[j]
	})
	out := make([]balanceJSON, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k].json(k))
	}
	return out
}

// detail adds the parties, balances and allocated payments: expected amounts
// come from line items, actual ones from allocations.
func (s *store) detail(inv *Invoice) invoiceDetailJSON {
	out := invoiceDetailJSON{invoiceJSON: s.renderInvoice(inv), Payments: []paymentJSON{}}
	invoiceTotals := map[string]*totals{}
	userTotals := map[string]map[string]*totals{}
	var userOrder []string
	at := func(userID, currency string) (*totals, *totals) {
		if _, ok := userTotals[userID]; !ok {
			userTotals[userID] = map[string]*totals{}
			userOrder = append(userOrder, userID)
		}
		if userTotals[userID][currency] == nil {
			userTotals[userID][currency] = &totals{}
		}
		if invoiceTotals[currency] == nil {
			invoiceTotals[currency] = &totals{}
		}
		return userTotals[userID][currency], invoiceTotals[currency]
	}
	for _, li := range inv.LineItems {
		u, all := at(li.UserID, li.Currency)
		if li.Type == "payin" {
			u.payinsExpected += li.Amount
			all.payinsExpected += li.Amount
		} else {
			u.payoutsExpected += li.Amount
			all.payoutsExpected += li.Amount
		}
	}
	for _, tx := range s.Transactions {
		for _, a := range tx.Allocations {
			if a.InvoiceID != inv.ID {
				continue
			}
			u, all := at(a.UserID, tx.Currency)
			kind := strings.TrimPrefix(a.Type, "invoice_")
			if kind == "payin" {
				u.payinsActual += a.Amount
				all.payinsActual += a.Amount
			} else {
				u.payoutsActual += a.Amount
				all.payoutsActual += a.Amount
			}
			user := s.userByID[a.UserID]
			out.Payments = append(out.Payments, paymentJSON{
				Amount: amountString(a.Amount), Currency: tx.Currency, Type: kind, Posted: tx.posted(),
				Transaction: paymentTxJSON{ID: tx.ID, ExternalID: tx.ExternalID, Tags: tagsOrEmpty(tx.Tags)},
				User:        refJSON{ID: user.ID, ExternalID: user.ExternalID},
			})
		}
	}
	out.Users = make([]invoiceUserJSON, 0, len(userOrder))
	for _, id := range userOrder {
		ext := s.externalID(id)
		out.Users = append(out.Users, invoiceUserJSON{ID: ext, ExternalID: ext, Balances: byCurrency(userTotals[id])})
	}
	out.Balances = byCurrency(invoiceTotals)
	return out
}

// userBalances is each party's net remaining per currency, for the
// user_tag_and_balance search.
func (s *store) userBalances(inv *Invoice) map[string][]int64 {
	d := s.detail(inv)
	out := map[string][]int64{}
	for _, u := range d.Users {
		for _, b := range u.Balances {
			n, _ := parseAmount("", b.Net.Remaining)
			out[u.ExternalID] = append(out[u.ExternalID], n)
		}
	}
	return out
}

func (s *store) renderTransaction(tx *Transaction) transactionJSON {
	acct := s.accountByID[tx.AccountID]
	out := transactionJSON{
		ID: tx.ID, ExternalID: tx.ExternalID, Account: refJSON{ID: acct.ID, ExternalID: acct.ExternalID},
		Posted: tx.posted(), Currency: tx.Currency, Amount: amountString(tx.Amount),
		Allocations: make([]allocationJSON, 0, len(tx.Allocations)), Tags: tagsOrEmpty(tx.Tags),
		Unallocated: amountString(tx.unallocated()), Created: stamp(tx.Created), Version: tx.Version,
	}
	if tx.Modified != nil {
		out.Modified = stamp(*tx.Modified)
	}
	for _, a := range tx.Allocations {
		u := s.userByID[a.UserID]
		out.Allocations = append(out.Allocations, allocationJSON{
			InvoiceID: a.InvoiceID, Amount: amountString(a.Amount), Type: a.Type,
			User: refJSON{ID: u.ID, ExternalID: u.ExternalID},
		})
	}
	return out
}

func (s *store) externalID(userID string) string {
	if u := s.userByID[userID]; u != nil {
		return u.ExternalID
	}
	return userID
}

func (t *Transaction) posted() string {
	if t.PostedText != "" {
		return t.PostedText
	}
	return stamp(t.Posted)
}
