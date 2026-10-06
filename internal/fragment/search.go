package fragment

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"time"
)

type pageInfo struct {
	Limit *int   `json:"limit"`
	After string `json:"after"`
}

type timeRange struct {
	After  string `json:"after"`
	Before string `json:"before"`
}

func (r *timeRange) parse(field string) (after, before *time.Time, err *apiError) {
	if r == nil {
		return nil, nil, nil
	}
	if r.After != "" {
		t, err := parseTime(field+".after", r.After)
		if err != nil {
			return nil, nil, err
		}
		after = &t
	}
	if r.Before != "" {
		t, err := parseTime(field+".before", r.Before)
		if err != nil {
			return nil, nil, err
		}
		before = &t
	}
	return after, before, nil
}

// Both bounds are inclusive ("at or after", "at or before").
func inRange(t time.Time, after, before *time.Time) bool {
	return (after == nil || !t.Before(*after)) && (before == nil || !t.After(*before))
}

type comparator struct {
	GT  *string `json:"gt"`
	GTE *string `json:"gte"`
	LT  *string `json:"lt"`
	LTE *string `json:"lte"`
	EQ  *string `json:"eq"`
	NE  *string `json:"ne"`
}

// compile turns the comparator into a test; its keys combine with AND.
func (c comparator) compile() (func(int64) bool, *apiError) {
	type bound struct {
		v  *string
		ok func(n, v int64) bool
	}
	bounds := []bound{
		{c.GT, func(n, v int64) bool { return n > v }}, {c.GTE, func(n, v int64) bool { return n >= v }},
		{c.LT, func(n, v int64) bool { return n < v }}, {c.LTE, func(n, v int64) bool { return n <= v }},
		{c.EQ, func(n, v int64) bool { return n == v }}, {c.NE, func(n, v int64) bool { return n != v }},
	}
	var tests []func(int64) bool
	for _, b := range bounds {
		if b.v == nil {
			continue
		}
		v, err := parseAmount("filter.user_tag_and_balance.net_remaining_balance", *b.v)
		if err != nil {
			return nil, err
		}
		ok := b.ok
		tests = append(tests, func(n int64) bool { return ok(n, v) })
	}
	if len(tests) == 0 {
		return nil, badRequest("filter.user_tag_and_balance.net_remaining_balance needs at least one of gt, gte, lt, lte, eq, ne")
	}
	return func(n int64) bool {
		for _, t := range tests {
			if !t(n) {
				return false
			}
		}
		return true
	}, nil
}

type invoiceSearchBody struct {
	Filter *struct {
		Status          string     `json:"status"`
		Tags            *tagFilter `json:"tags"`
		TransactionTags *tagFilter `json:"transaction_tags"`
		Users           *struct {
			Any []userRef `json:"any"`
			All []userRef `json:"all"`
		} `json:"users"`
		UserTagAndBalance *struct {
			UserTags   *tagFilter  `json:"user_tags"`
			NetBalance *comparator `json:"net_remaining_balance"`
		} `json:"user_tag_and_balance"`
		Created  *timeRange `json:"created"`
		Modified *timeRange `json:"modified"`
	} `json:"filter"`
	PageInfo *pageInfo `json:"page_info"`
}

// cursor is opaque to callers: the id of the last item on the page.
func encodeCursor(id string) string {
	raw, _ := json.Marshal(map[string]string{"after": id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(c string) (string, *apiError) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	var v map[string]string
	if err != nil || json.Unmarshal(raw, &v) != nil || v["after"] == "" {
		return "", badRequest("page_info.after is not a cursor this API returned")
	}
	return v["after"], nil
}

// page applies page_info to ids in order, returning the page and the next
// cursor ("" on the last page).
func page(ids []string, p *pageInfo) ([]string, string, *apiError) {
	limit := defaultLimit
	if p != nil && p.Limit != nil {
		limit = *p.Limit
		if limit < 1 || limit > maxPageLimit {
			return nil, "", badRequest("page_info.limit must be between 1 and %d", maxPageLimit)
		}
	}
	start := 0
	if p != nil && p.After != "" {
		after, err := decodeCursor(p.After)
		if err != nil {
			return nil, "", err
		}
		at := slices.Index(ids, after)
		if at < 0 {
			return nil, "", badRequest("page_info.after is not a cursor this API returned")
		}
		start = at + 1
	}
	end := min(start+limit, len(ids))
	next := ""
	if end < len(ids) {
		next = encodeCursor(ids[end-1])
	}
	return ids[start:end], next, nil
}

// searchInvoices returns matches in creation order. status and
// user_tag_and_balance turn paging off: every match comes back, no cursor.
func (s *store) searchInvoices(b invoiceSearchBody) ([]invoiceDetailJSON, string, *apiError) {
	if b.Filter == nil {
		return nil, "", badRequest("filter is required")
	}
	f := b.Filter
	if f.Status != "" && f.Status != "open" {
		return nil, "", badRequest("filter.status must be open")
	}
	createdAfter, createdBefore, err := f.Created.parse("filter.created")
	if err != nil {
		return nil, "", err
	}
	modifiedAfter, modifiedBefore, err := f.Modified.parse("filter.modified")
	if err != nil {
		return nil, "", err
	}
	var balanceOK func(int64) bool
	if f.UserTagAndBalance != nil {
		if f.UserTagAndBalance.NetBalance == nil {
			return nil, "", badRequest("filter.user_tag_and_balance.net_remaining_balance is required")
		}
		if balanceOK, err = f.UserTagAndBalance.NetBalance.compile(); err != nil {
			return nil, "", err
		}
	}
	var userAny, userAll []*User
	if f.Users != nil {
		for _, list := range []struct {
			refs []userRef
			out  *[]*User
		}{{f.Users.Any, &userAny}, {f.Users.All, &userAll}} {
			for _, r := range list.refs {
				u, err := s.resolveUser(r)
				if err != nil {
					return nil, "", err
				}
				*list.out = append(*list.out, u)
			}
		}
	}
	var ids []string
	for _, inv := range s.Invoices {
		if !f.Tags.matches(inv.Tags) || !inRange(inv.Created, createdAfter, createdBefore) {
			continue
		}
		modified := inv.Created
		if inv.Modified != nil {
			modified = *inv.Modified
		}
		if !inRange(modified, modifiedAfter, modifiedBefore) {
			continue
		}
		if len(userAny) > 0 && !slices.ContainsFunc(userAny, func(u *User) bool { return s.hasParty(inv, u.ID) }) {
			continue
		}
		if slices.ContainsFunc(userAll, func(u *User) bool { return !s.hasParty(inv, u.ID) }) {
			continue
		}
		if f.TransactionTags != nil && !s.anyAllocatedTx(inv.ID, f.TransactionTags) {
			continue
		}
		if f.Status == "open" && !s.open(inv) {
			continue
		}
		if balanceOK != nil && !s.someUserBalance(inv, f.UserTagAndBalance.UserTags, balanceOK) {
			continue
		}
		ids = append(ids, inv.ID)
	}
	next := ""
	if f.Status == "" && f.UserTagAndBalance == nil {
		var err *apiError
		if ids, next, err = page(ids, b.PageInfo); err != nil {
			return nil, "", err
		}
	}
	out := make([]invoiceDetailJSON, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.detail(s.invoiceByID[id]))
	}
	return out, next, nil
}

func (s *store) hasParty(inv *Invoice, userID string) bool {
	return slices.ContainsFunc(inv.LineItems, func(li LineItem) bool { return li.UserID == userID })
}

func (s *store) anyAllocatedTx(invoiceID string, f *tagFilter) bool {
	for _, tx := range s.Transactions {
		if slices.ContainsFunc(tx.Allocations, func(a Allocation) bool { return a.InvoiceID == invoiceID }) && f.matches(tx.Tags) {
			return true
		}
	}
	return false
}

// open is "non-zero clearing account balances": money received for the
// invoice that has not been paid out, in some currency.
func (s *store) open(inv *Invoice) bool {
	for _, b := range s.detail(inv).Balances {
		if b.Net.Actual != "0" {
			return true
		}
	}
	return false
}

// someUserBalance is whether a line-item user whose own tags pass f has a
// net remaining balance passing ok in some currency.
func (s *store) someUserBalance(inv *Invoice, f *tagFilter, ok func(int64) bool) bool {
	balances := s.userBalances(inv)
	for _, li := range inv.LineItems {
		u := s.userByID[li.UserID]
		if u == nil || !f.matches(u.Tags) {
			continue
		}
		if slices.ContainsFunc(balances[u.ExternalID], ok) {
			return true
		}
	}
	return false
}

type transactionSearchBody struct {
	Filter *struct {
		Account *struct {
			Any []userRef `json:"any"`
		} `json:"account"`
		Tags           *tagFilter `json:"tags"`
		Reconciliation string     `json:"reconciliation_status"`
	} `json:"filter"`
	PageInfo *pageInfo `json:"page_info"`
}

func (s *store) accountRefMatches(acct *Account, refs []userRef) bool {
	return slices.ContainsFunc(refs, func(r userRef) bool {
		return (r.ID == "" || r.ID == acct.ID) && (r.ExternalID == "" || r.ExternalID == acct.ExternalID) && (r.ID != "" || r.ExternalID != "")
	})
}

// filterTransactions returns matching transactions in creation order.
func (s *store) filterTransactions(accounts []userRef, tags *tagFilter, reconciliation string) ([]*Transaction, *apiError) {
	if len(accounts) > maxAccountsAny {
		return nil, badRequest("filter.account.any takes at most %d accounts", maxAccountsAny)
	}
	switch reconciliation {
	case "", "reconciled", "unreconciled":
	default:
		return nil, badRequest("reconciliation_status must be reconciled or unreconciled")
	}
	var out []*Transaction
	for _, tx := range s.Transactions {
		if accounts != nil && !s.accountRefMatches(s.accountByID[tx.AccountID], accounts) {
			continue
		}
		if !tags.matches(tx.Tags) {
			continue
		}
		if reconciliation == "reconciled" && tx.unallocated() != 0 || reconciliation == "unreconciled" && tx.unallocated() == 0 {
			continue
		}
		out = append(out, tx)
	}
	return out, nil
}
