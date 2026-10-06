package fragment

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// store is the workspace: users, external accounts, invoices with their
// version history, and transactions with theirs. Callers hold API.mu.
type store struct {
	Workspace    string                   `json:"workspace"`
	Users        []*User                  `json:"users"`
	Accounts     []*Account               `json:"accounts"`
	Invoices     []*Invoice               `json:"invoices"`
	InvoiceLog   map[string][]Invoice     `json:"invoiceHistory"`
	Transactions []*Transaction           `json:"transactions"`
	TxLog        map[string][]Transaction `json:"transactionHistory"`
	Ledger       ledger                   `json:"ledger"`

	userByID, userByExt       map[string]*User
	accountByID, accountByExt map[string]*Account
	invoiceByID               map[string]*Invoice
	txByID, txByExt           map[string]*Transaction
}

func newStore() *store {
	s := &store{Workspace: randomString(21), InvoiceLog: map[string][]Invoice{}, TxLog: map[string][]Transaction{}}
	s.index()
	return s
}

func (s *store) index() {
	s.userByID, s.userByExt = map[string]*User{}, map[string]*User{}
	for _, u := range s.Users {
		s.userByID[u.ID], s.userByExt[u.ExternalID] = u, u
	}
	s.accountByID, s.accountByExt = map[string]*Account{}, map[string]*Account{}
	for _, a := range s.Accounts {
		s.accountByID[a.ID], s.accountByExt[a.ExternalID] = a, a
	}
	s.invoiceByID = map[string]*Invoice{}
	for _, inv := range s.Invoices {
		s.invoiceByID[inv.ID] = inv
	}
	s.txByID, s.txByExt = map[string]*Transaction{}, map[string]*Transaction{}
	for _, tx := range s.Transactions {
		s.txByID[tx.ID], s.txByExt[tx.ExternalID] = tx, tx
	}
	if s.InvoiceLog == nil {
		s.InvoiceLog = map[string][]Invoice{}
	}
	if s.TxLog == nil {
		s.TxLog = map[string][]Transaction{}
	}
}

// userRef is { id } or { external_id }.
type userRef struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
}

func (r userRef) String() string {
	if r.ID != "" {
		return r.ID
	}
	return r.ExternalID
}

func (s *store) resolveUser(r userRef) (*User, *apiError) {
	switch {
	case r.ID != "" && r.ExternalID != "":
		return nil, badRequest("user: give id or external_id, not both")
	case r.ID != "":
		if u := s.userByID[r.ID]; u != nil {
			return u, nil
		}
	case r.ExternalID != "":
		if u := s.userByExt[r.ExternalID]; u != nil {
			return u, nil
		}
	default:
		return nil, badRequest("user: id or external_id is required")
	}
	return nil, notFound("user %s not found", r)
}

// userByRef finds a user by id or external_id, as /users/{user_ref} does.
func (s *store) userByRef(ref string) *User {
	if u := s.userByID[ref]; u != nil {
		return u
	}
	return s.userByExt[ref]
}

// txByRef finds a transaction by Fragment id or external_id.
func (s *store) txByRef(ref string) *Transaction {
	if tx := s.txByID[ref]; tx != nil {
		return tx
	}
	return s.txByExt[ref]
}

// --- users and accounts

type createUserBody struct {
	ExternalID string `json:"external_id"`
	Tags       []Tag  `json:"tags"`
}

func (s *store) createUser(b createUserBody) (*User, *apiError) {
	if b.ExternalID == "" {
		return nil, badRequest("external_id is required")
	}
	if err := checkTags("tags", b.Tags); err != nil {
		return nil, err
	}
	if s.userByExt[b.ExternalID] != nil {
		// Goodwin treats a create as idempotent only when the conflict says so
		// in these words.
		return nil, conflict("User with external_id %s already exists", b.ExternalID)
	}
	u := &User{ID: newID("user_"), ExternalID: b.ExternalID, Tags: tagsOrEmpty(b.Tags)}
	s.Users = append(s.Users, u)
	s.userByID[u.ID], s.userByExt[u.ExternalID] = u, u
	return u, nil
}

func (s *store) updateUser(ref string, ops *tagOps) (*User, *apiError) {
	u := s.userByRef(ref)
	if u == nil {
		return nil, notFound("user %s not found", ref)
	}
	if ops == nil {
		return nil, badRequest("tags is required")
	}
	tags, err := ops.apply("tags", u.Tags)
	if err != nil {
		return nil, err
	}
	u.Tags = tags
	return u, nil
}

type createAccountBody struct {
	ExternalID string `json:"external_id"`
	Name       string `json:"name"`
}

func (s *store) createAccount(b createAccountBody) (*Account, *apiError) {
	if b.ExternalID == "" {
		return nil, badRequest("external_id is required")
	}
	if b.Name == "" {
		return nil, badRequest("name is required")
	}
	if s.accountByExt[b.ExternalID] != nil {
		return nil, conflict("External account with external_id %s already exists", b.ExternalID)
	}
	a := &Account{ID: newID(""), ExternalID: b.ExternalID, Name: b.Name}
	s.Accounts = append(s.Accounts, a)
	s.accountByID[a.ID], s.accountByExt[a.ExternalID] = a, a
	return a, nil
}

// --- invoices

type priceBody struct {
	Amount    *string `json:"amount"`
	UnitPrice *string `json:"unit_price"`
	Quantity  *int64  `json:"quantity"`
}

type lineItemCreate struct {
	Type        string     `json:"type"`
	ProductID   string     `json:"product_id"`
	Amount      *string    `json:"amount"`
	Price       *priceBody `json:"price"`
	Currency    string     `json:"currency_code"`
	Description *string    `json:"description"`
	User        userRef    `json:"user"`
	Tags        []Tag      `json:"tags"`
}

type lineItemUpdate struct {
	ID          string     `json:"id"`
	Price       *priceBody `json:"price"`
	Description *string    `json:"description"`
	Tags        *tagOps    `json:"tags"`
}

type createInvoiceBody struct {
	InvoiceID string           `json:"invoice_id"`
	LineItems []lineItemCreate `json:"line_items"`
	Tags      []Tag            `json:"tags"`
}

type updateInvoiceBody struct {
	Version   *int64  `json:"current_invoice_version"`
	Tags      *tagOps `json:"tags"`
	LineItems *struct {
		Create []lineItemCreate `json:"create"`
		Update []lineItemUpdate `json:"update"`
		Delete []struct {
			ID string `json:"id"`
		} `json:"delete"`
	} `json:"line_items"`
}

// price resolves amount, unit_price and quantity: amount alone is one unit;
// all three must agree.
func resolvePrice(where string, p *priceBody, deprecated *string) (amount, unit, qty int64, err *apiError) {
	if p == nil {
		if deprecated == nil {
			return 0, 0, 0, badRequest("%s: price is required", where)
		}
		amount, err = parseAmount(where+".amount", *deprecated)
		return amount, amount, 1, err
	}
	if p.UnitPrice != nil || p.Quantity != nil {
		if p.UnitPrice == nil || p.Quantity == nil {
			return 0, 0, 0, badRequest("%s.price: unit_price and quantity go together", where)
		}
		if *p.Quantity < 1 {
			return 0, 0, 0, badRequest("%s.price.quantity must be at least 1", where)
		}
		if unit, err = parseAmount(where+".price.unit_price", *p.UnitPrice); err != nil {
			return 0, 0, 0, err
		}
		qty, amount = *p.Quantity, unit**p.Quantity
		if p.Amount != nil {
			given, err := parseAmount(where+".price.amount", *p.Amount)
			if err != nil {
				return 0, 0, 0, err
			}
			if given != amount {
				return 0, 0, 0, badRequest("%s.price.amount %d is not unit_price %d times quantity %d", where, given, unit, qty)
			}
		}
		return amount, unit, qty, nil
	}
	if p.Amount == nil {
		return 0, 0, 0, badRequest("%s.price: give amount, or unit_price and quantity", where)
	}
	amount, err = parseAmount(where+".price.amount", *p.Amount)
	return amount, amount, 1, err
}

func (s *store) newLineItem(where string, c lineItemCreate) (LineItem, *apiError) {
	if c.Type != "payin" && c.Type != "payout" {
		return LineItem{}, badRequest("%s.type must be payin or payout", where)
	}
	if c.ProductID == "" {
		return LineItem{}, badRequest("%s.product_id is required", where)
	}
	if c.Description == nil {
		return LineItem{}, badRequest("%s.description is required", where)
	}
	if err := checkTags(where+".tags", c.Tags); err != nil {
		return LineItem{}, err
	}
	amount, unit, qty, err := resolvePrice(where, c.Price, c.Amount)
	if err != nil {
		return LineItem{}, err
	}
	u, err := s.resolveUser(c.User)
	if err != nil {
		return LineItem{}, err
	}
	currency := c.Currency
	if currency == "" {
		currency = "USD"
	}
	return LineItem{
		ID: newID(""), Type: c.Type, ProductID: c.ProductID, Description: *c.Description,
		Currency: currency, Amount: amount, UnitPrice: unit, Quantity: qty, UserID: u.ID, Tags: tagsOrEmpty(c.Tags),
	}, nil
}

func distinctUsers(items []LineItem) int {
	seen := map[string]bool{}
	for _, li := range items {
		seen[li.UserID] = true
	}
	return len(seen)
}

func checkUserCount(items []LineItem) *apiError {
	if n := distinctUsers(items); n > maxInvoiceUser {
		return badRequest("Invoice has too many distinct users. You can have up to %d distinct users. Found %d.", maxInvoiceUser, n)
	}
	return nil
}

// Invoice and transaction versions start at 1; every successful update adds
// one, and modified starts at created. Allocating a transaction to an
// invoice moves the invoice's modified time but not its version (sandbox
// invoices still at version 1 have modified after created).
const firstVersion = 1

func (s *store) createInvoice(b createInvoiceBody, now time.Time) (*Invoice, *apiError) {
	if b.InvoiceID == "" {
		return nil, badRequest("invoice_id is required")
	}
	if b.LineItems == nil {
		return nil, badRequest("line_items is required")
	}
	if err := checkTags("tags", b.Tags); err != nil {
		return nil, err
	}
	created := now
	inv := &Invoice{ID: b.InvoiceID, Created: now, Modified: &created, Version: firstVersion, Tags: tagsOrEmpty(b.Tags)}
	for i, c := range b.LineItems {
		li, err := s.newLineItem(fmt.Sprintf("line_items[%d]", i), c)
		if err != nil {
			return nil, err
		}
		inv.LineItems = append(inv.LineItems, li)
	}
	if err := checkUserCount(inv.LineItems); err != nil {
		return nil, err
	}
	if s.invoiceByID[b.InvoiceID] != nil {
		return nil, conflict("Invoice with id %s already exists", b.InvoiceID)
	}
	s.Invoices = append(s.Invoices, inv)
	s.invoiceByID[inv.ID] = inv
	s.InvoiceLog[inv.ID] = append(s.InvoiceLog[inv.ID], cloneInvoice(inv))
	return inv, nil
}

func (s *store) updateInvoice(id string, b updateInvoiceBody, now time.Time) (*Invoice, *apiError) {
	inv := s.invoiceByID[id]
	if inv == nil {
		return nil, notFound("Invoice %s not found", id)
	}
	if b.Version == nil {
		return nil, badRequest("current_invoice_version is required")
	}
	next := cloneInvoice(inv)
	if b.LineItems != nil {
		ops := len(b.LineItems.Create) + len(b.LineItems.Update) + len(b.LineItems.Delete)
		if ops > maxLineItemOps {
			return nil, badRequest("line_items create/update/delete combined may not exceed %d operations, got %d", maxLineItemOps, ops)
		}
		touched := map[string]bool{}
		for i, d := range b.LineItems.Delete {
			at := slices.IndexFunc(next.LineItems, func(li LineItem) bool { return li.ID == d.ID })
			if at < 0 {
				return nil, notFound("line_items.delete[%d]: line item %s not found on invoice %s", i, d.ID, id)
			}
			touched[d.ID] = true
			next.LineItems = slices.Delete(next.LineItems, at, at+1)
		}
		for i, u := range b.LineItems.Update {
			where := fmt.Sprintf("line_items.update[%d]", i)
			at := slices.IndexFunc(next.LineItems, func(li LineItem) bool { return li.ID == u.ID })
			if at < 0 {
				return nil, notFound("%s: line item %s not found on invoice %s", where, u.ID, id)
			}
			if touched[u.ID] {
				return nil, badRequest("%s: line item %s is changed more than once", where, u.ID)
			}
			touched[u.ID] = true
			li := &next.LineItems[at]
			if u.Price != nil {
				if u.Price.UnitPrice == nil || u.Price.Quantity == nil {
					return nil, badRequest("%s.price: unit_price and quantity are required", where)
				}
				amount, unit, qty, err := resolvePrice(where, u.Price, nil)
				if err != nil {
					return nil, err
				}
				li.Amount, li.UnitPrice, li.Quantity = amount, unit, qty
			}
			if u.Description != nil {
				li.Description = *u.Description
			}
			tags, err := u.Tags.apply(where+".tags", li.Tags)
			if err != nil {
				return nil, err
			}
			li.Tags = tags
		}
		for i, c := range b.LineItems.Create {
			li, err := s.newLineItem(fmt.Sprintf("line_items.create[%d]", i), c)
			if err != nil {
				return nil, err
			}
			next.LineItems = append(next.LineItems, li)
		}
		if err := checkUserCount(next.LineItems); err != nil {
			return nil, err
		}
	}
	tags, err := b.Tags.apply("tags", next.Tags)
	if err != nil {
		return nil, err
	}
	next.Tags = tags
	// Checked after the body, as a stale version is the one error worth
	// retrying.
	if *b.Version != inv.Version {
		return nil, conflict("Invoice %s is at version %d, not %d", id, inv.Version, *b.Version)
	}
	next.Version = inv.Version + 1
	t := now
	next.Modified = &t
	*inv = next
	s.InvoiceLog[id] = append(s.InvoiceLog[id], cloneInvoice(inv))
	return inv, nil
}

func cloneInvoice(inv *Invoice) Invoice {
	raw, _ := json.Marshal(inv)
	var out Invoice
	_ = json.Unmarshal(raw, &out)
	return out
}

func cloneTransaction(tx *Transaction) Transaction {
	raw, _ := json.Marshal(tx)
	var out Transaction
	_ = json.Unmarshal(raw, &out)
	return out
}

// --- transactions

type allocationCreate struct {
	InvoiceID string  `json:"invoice_id"`
	Amount    string  `json:"amount"`
	Type      string  `json:"type"`
	User      userRef `json:"user"`
}

type createTransactionBody struct {
	ExternalID  string             `json:"external_id"`
	Account     *userRef           `json:"account"`
	Posted      string             `json:"posted"`
	Currency    string             `json:"currency"`
	Amount      string             `json:"amount"`
	Allocations []allocationCreate `json:"allocations"`
	Tags        []Tag              `json:"tags"`
}

type updateTransactionBody struct {
	Version     *int64  `json:"current_transaction_version"`
	Tags        *tagOps `json:"tags"`
	Allocations *struct {
		Create []allocationCreate `json:"create"`
		Update []struct {
			ID     string `json:"id"`
			Amount string `json:"amount"`
		} `json:"update"`
	} `json:"allocations"`
}

// allocation checks one allocation against its invoice: the user needs a
// line item of the allocation's type in the transaction's currency.
func (s *store) allocation(where string, c allocationCreate, currency string) (Allocation, *apiError) {
	if c.Type != "invoice_payin" && c.Type != "invoice_payout" {
		return Allocation{}, badRequest("%s.type must be invoice_payin or invoice_payout", where)
	}
	amount, err := parseAmount(where+".amount", c.Amount)
	if err != nil {
		return Allocation{}, err
	}
	if amount < 0 {
		return Allocation{}, badRequest("%s.amount must not be negative", where)
	}
	if c.InvoiceID == "" {
		return Allocation{}, badRequest("%s.invoice_id is required", where)
	}
	inv := s.invoiceByID[c.InvoiceID]
	if inv == nil {
		return Allocation{}, notFound("Invoice %s not found", c.InvoiceID)
	}
	u, err := s.resolveUser(c.User)
	if err != nil {
		return Allocation{}, err
	}
	kind := c.Type[len("invoice_"):]
	if !slices.ContainsFunc(inv.LineItems, func(li LineItem) bool {
		return li.UserID == u.ID && li.Type == kind && li.Currency == currency
	}) {
		return Allocation{}, badRequest("No matching line item found on invoice for user %s with type %s and currency %s", u.ExternalID, kind, currency)
	}
	return Allocation{ID: newID(""), InvoiceID: c.InvoiceID, Type: c.Type, Amount: amount, UserID: u.ID}, nil
}

func checkAllocated(tx *Transaction) *apiError {
	total := tx.Amount
	if total < 0 {
		total = -total
	}
	if got := tx.allocated(); got > total {
		return badRequest("Allocations total %d, more than the transaction's amount %d", got, total)
	}
	return nil
}

func (s *store) createTransaction(b createTransactionBody, now time.Time) (*Transaction, *apiError) {
	if b.ExternalID == "" {
		return nil, badRequest("external_id is required")
	}
	if b.Account == nil || (b.Account.ID == "" && b.Account.ExternalID == "") {
		return nil, badRequest("account: id or external_id is required")
	}
	if b.Currency == "" {
		return nil, badRequest("currency is required")
	}
	if b.Allocations == nil {
		return nil, badRequest("allocations is required; an empty array records unreconciled funds")
	}
	if err := checkTags("tags", b.Tags); err != nil {
		return nil, err
	}
	posted, err := parseTime("posted", b.Posted)
	if err != nil {
		return nil, err
	}
	amount, err := parseAmount("amount", b.Amount)
	if err != nil {
		return nil, err
	}
	acct := s.accountByID[b.Account.ID]
	if acct == nil {
		acct = s.accountByExt[b.Account.ExternalID]
	}
	if acct == nil || (b.Account.ID != "" && b.Account.ExternalID != "" && acct.ExternalID != b.Account.ExternalID) {
		return nil, notFound("External account %s not found", b.Account.String())
	}
	created := now
	tx := &Transaction{
		ID: newID("txn_"), ExternalID: b.ExternalID, AccountID: acct.ID, Posted: posted, PostedText: b.Posted, Created: now, Modified: &created,
		Currency: b.Currency, Amount: amount, Allocations: []Allocation{}, Tags: tagsOrEmpty(b.Tags), Version: firstVersion,
	}
	for i, c := range b.Allocations {
		a, err := s.allocation(fmt.Sprintf("allocations[%d]", i), c, tx.Currency)
		if err != nil {
			return nil, err
		}
		tx.Allocations = append(tx.Allocations, a)
	}
	if err := checkAllocated(tx); err != nil {
		return nil, err
	}
	if s.txByExt[b.ExternalID] != nil {
		return nil, conflict("Transaction with external_id %s already exists", b.ExternalID)
	}
	s.Transactions = append(s.Transactions, tx)
	s.txByID[tx.ID], s.txByExt[tx.ExternalID] = tx, tx
	s.TxLog[tx.ID] = append(s.TxLog[tx.ID], cloneTransaction(tx))
	s.touch(tx.Allocations, now)
	return tx, nil
}

// touch moves the modified time of the invoices allocations name.
func (s *store) touch(allocations []Allocation, now time.Time) {
	for _, a := range allocations {
		if inv := s.invoiceByID[a.InvoiceID]; inv != nil {
			t := now
			inv.Modified = &t
		}
	}
}

func (s *store) updateTransaction(ref string, b updateTransactionBody, now time.Time) (*Transaction, *apiError) {
	tx := s.txByRef(ref)
	if tx == nil {
		return nil, notFound("Transaction %s not found", ref)
	}
	if b.Version == nil {
		return nil, badRequest("current_transaction_version is required")
	}
	next := cloneTransaction(tx)
	if b.Allocations != nil {
		for i, u := range b.Allocations.Update {
			where := fmt.Sprintf("allocations.update[%d]", i)
			at := slices.IndexFunc(next.Allocations, func(a Allocation) bool { return a.ID == u.ID })
			if at < 0 {
				return nil, notFound("%s: allocation %s not found on transaction %s", where, u.ID, tx.ID)
			}
			amount, err := parseAmount(where+".amount", u.Amount)
			if err != nil {
				return nil, err
			}
			if amount < 0 {
				return nil, badRequest("%s.amount must not be negative", where)
			}
			// Fragment refuses every allocation update on an invoice where a
			// party has been paid out more than expected; creating one is
			// still allowed.
			if inv := s.invoiceByID[next.Allocations[at].InvoiceID]; inv != nil && s.overPaidOut(inv) {
				return nil, badRequest("Cannot update allocations on invoice %s: its payouts exceed their expected amount", inv.ID)
			}
			next.Allocations[at].Amount = amount
		}
		for i, c := range b.Allocations.Create {
			a, err := s.allocation(fmt.Sprintf("allocations.create[%d]", i), c, next.Currency)
			if err != nil {
				return nil, err
			}
			next.Allocations = append(next.Allocations, a)
		}
		if err := checkAllocated(&next); err != nil {
			return nil, err
		}
	}
	tags, err := b.Tags.apply("tags", next.Tags)
	if err != nil {
		return nil, err
	}
	next.Tags = tags
	if *b.Version != tx.Version {
		return nil, conflict("Transaction %s is at version %d, not %d", tx.ID, tx.Version, *b.Version)
	}
	next.Version = tx.Version + 1
	t := now
	next.Modified = &t
	*tx = next
	s.TxLog[tx.ID] = append(s.TxLog[tx.ID], cloneTransaction(tx))
	if b.Allocations != nil {
		s.touch(tx.Allocations, now)
	}
	return tx, nil
}

// overPaidOut is whether a party on inv has been paid out more than its
// payout line items expect, in some currency: a refund allocated against a
// $0 payout line leaves the invoice so.
func (s *store) overPaidOut(inv *Invoice) bool {
	for _, u := range s.detail(inv).Users {
		for _, b := range u.Balances {
			expected, _ := parseAmount("", b.Payouts.Expected)
			actual, _ := parseAmount("", b.Payouts.Actual)
			if actual > expected {
				return true
			}
		}
	}
	return false
}
