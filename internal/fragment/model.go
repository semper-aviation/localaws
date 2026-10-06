package fragment

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Tag is a key-value pair on an invoice, line item, transaction or user.
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// User is a party on invoices: Fragment's id plus the caller's external_id.
type User struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	Tags       []Tag  `json:"tags"`
}

// Account is an external account a transaction is booked to.
type Account struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	Name       string `json:"name"`
}

// LineItem is one priced line on an invoice, owed by (payin) or to (payout)
// one user. Amounts are minor units; a cancellation line is negative.
type LineItem struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	ProductID   string `json:"product_id"`
	Description string `json:"description"`
	Currency    string `json:"currency_code"`
	Amount      int64  `json:"amount"`
	UnitPrice   int64  `json:"unit_price"`
	Quantity    int64  `json:"quantity"`
	UserID      string `json:"user_id"` // Fragment user id
	Tags        []Tag  `json:"tags"`
}

// Invoice is the stored invoice; its id is the caller's invoice_id.
type Invoice struct {
	ID        string     `json:"id"`
	Created   time.Time  `json:"created"`
	Modified  *time.Time `json:"modified,omitempty"`
	Version   int64      `json:"version"`
	Tags      []Tag      `json:"tags"`
	LineItems []LineItem `json:"line_items"`
}

// Allocation applies part of a transaction to one user's payins or payouts
// on one invoice.
type Allocation struct {
	ID        string `json:"id"`
	InvoiceID string `json:"invoice_id"`
	Type      string `json:"type"` // invoice_payin | invoice_payout
	Amount    int64  `json:"amount"`
	UserID    string `json:"user_id"` // Fragment user id
}

// Transaction is money that moved on an external account. Amount is signed:
// money in is positive.
type Transaction struct {
	ID         string    `json:"id"`
	ExternalID string    `json:"external_id"`
	AccountID  string    `json:"account_id"`
	Posted     time.Time `json:"posted"`
	// PostedText is posted as the caller wrote it, which Fragment echoes
	// (with or without milliseconds).
	PostedText  string       `json:"postedText"`
	Created     time.Time    `json:"created"`
	Modified    *time.Time   `json:"modified,omitempty"`
	Currency    string       `json:"currency"`
	Amount      int64        `json:"amount"`
	Allocations []Allocation `json:"allocations"`
	Tags        []Tag        `json:"tags"`
	Version     int64        `json:"version"`
}

func (t *Transaction) allocated() int64 {
	var sum int64
	for _, a := range t.Allocations {
		sum += a.Amount
	}
	return sum
}

// unallocated keeps the transaction's sign: a payout of -500 with 200
// allocated has -300 left.
func (t *Transaction) unallocated() int64 {
	if t.Amount < 0 {
		return t.Amount + t.allocated()
	}
	return t.Amount - t.allocated()
}

// apiError is a refusal: the HTTP status and Fragment's message, sent as
// the API reference's ErrorResponse {error, code}.
type apiError struct {
	status  int
	message string
}

func (e *apiError) code() string {
	switch e.status {
	case 400:
		return "validation_error"
	case 404:
		return "not_found"
	case 409:
		return "conflict"
	}
	return "error"
}

func (e *apiError) Error() string { return e.message }

func badRequest(format string, args ...any) *apiError {
	return &apiError{400, fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) *apiError {
	return &apiError{404, fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) *apiError {
	return &apiError{409, fmt.Sprintf(format, args...)}
}

// Limits from the API reference: a tag key is at most 50 characters and a
// value 200, and neither may contain #, / or :.
const (
	maxTagKey      = 50
	maxTagValue    = 200
	maxInvoiceUser = 10
	maxLineItemOps = 25
	maxBatchGet    = 200
	maxPageLimit   = 200
	defaultLimit   = 20
	maxAccountsAny = 100
)

func checkTag(where string, t Tag) *apiError {
	switch {
	case t.Key == "":
		return badRequest("%s: tag key must not be empty", where)
	case len(t.Key) > maxTagKey:
		return badRequest("%s: tag key %q is longer than %d characters", where, t.Key, maxTagKey)
	case t.Value == "":
		return badRequest("%s: tag value for %q must not be empty", where, t.Key)
	case len(t.Value) > maxTagValue:
		return badRequest("%s: tag value for %q is longer than %d characters", where, t.Key, maxTagValue)
	case strings.ContainsAny(t.Key, "#/:"):
		return badRequest("%s: tag key %q must not contain #, / or :", where, t.Key)
	case strings.ContainsAny(t.Value, "#/:"):
		return badRequest("%s: tag value for %q must not contain #, / or :", where, t.Key)
	}
	return nil
}

func checkTags(where string, tags []Tag) *apiError {
	seen := map[string]bool{}
	for _, t := range tags {
		if err := checkTag(where, t); err != nil {
			return err
		}
		if seen[t.Key] {
			return badRequest("%s: tag key %q is given more than once", where, t.Key)
		}
		seen[t.Key] = true
	}
	return nil
}

// tagOps is the create/update/set/delete shape every update body uses.
type tagOps struct {
	Set    []Tag `json:"set"`
	Create []Tag `json:"create"`
	Update []Tag `json:"update"`
	Delete []struct {
		Key string `json:"key"`
	} `json:"delete"`
}

// apply returns tags after ops: create needs a new key, update an existing
// one, set either; a key may appear in one operation only.
func (ops *tagOps) apply(where string, tags []Tag) ([]Tag, *apiError) {
	if ops == nil {
		return tags, nil
	}
	named := map[string]string{}
	claim := func(op, key string) *apiError {
		if prev, ok := named[key]; ok {
			return badRequest("%s: tag key %q is in both %s and %s", where, key, prev, op)
		}
		named[key] = op
		return nil
	}
	for _, list := range []struct {
		op   string
		tags []Tag
	}{{"set", ops.Set}, {"create", ops.Create}, {"update", ops.Update}} {
		for _, t := range list.tags {
			if err := checkTag(where, t); err != nil {
				return nil, err
			}
			if err := claim(list.op, t.Key); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range ops.Delete {
		if err := claim("delete", d.Key); err != nil {
			return nil, err
		}
	}
	out := append([]Tag(nil), tags...)
	index := func(key string) int {
		for i, t := range out {
			if t.Key == key {
				return i
			}
		}
		return -1
	}
	for _, d := range ops.Delete {
		if i := index(d.Key); i >= 0 {
			out = append(out[:i], out[i+1:]...)
		}
	}
	for _, t := range ops.Create {
		if index(t.Key) >= 0 {
			return nil, badRequest("%s: tag key %q already exists; use set or update", where, t.Key)
		}
		out = append(out, t)
	}
	for _, t := range ops.Update {
		i := index(t.Key)
		if i < 0 {
			return nil, badRequest("%s: tag key %q does not exist; use set or create", where, t.Key)
		}
		out[i].Value = t.Value
	}
	for _, t := range ops.Set {
		if i := index(t.Key); i >= 0 {
			out[i].Value = t.Value
		} else {
			out = append(out, t)
		}
	}
	return out, nil
}

// parseAmount reads a decimal integer string of minor units.
func parseAmount(field, s string) (int64, *apiError) {
	if s == "" {
		return 0, badRequest("%s is required", field)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, badRequest("%s must be an integer string in the smallest currency unit, got %q", field, s)
	}
	return n, nil
}

func amountString(n int64) string { return strconv.FormatInt(n, 10) }

// timestamps are ISO 8601 UTC with milliseconds, one format everywhere so
// string comparison orders them.
const timeLayout = "2006-01-02T15:04:05.000Z"

func stamp(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(field, s string) (time.Time, *apiError) {
	if s == "" {
		return time.Time{}, badRequest("%s is required", field)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, badRequest("%s must be an ISO 8601 date-time, got %q", field, s)
	}
	return t.UTC(), nil
}

// Fragment's ids, as sandbox invoices show them: transactions and users are
// a prefix and 28 mixed-case letters and digits (txn_…, user_…); line items
// and the workspace are 21 with no prefix.
func newID(prefix string) string {
	n := 28
	if prefix == "" {
		n = 21
	}
	return prefix + randomString(n)
}

func randomString(n int) string {
	return randomFrom("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", n)
}

func randomFrom(alphabet string, n int) string {
	var b strings.Builder
	for range n {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b.WriteByte(alphabet[n.Int64()])
	}
	return b.String()
}

// matchWildcard matches Fragment's tag value patterns: * is any run, ? one
// character, and \* or \? a literal.
func matchWildcard(pattern, value string) bool {
	p, v := []rune(pattern), []rune(value)
	var match func(i, j int) bool
	memo := map[[2]int]bool{}
	match = func(i, j int) bool {
		key := [2]int{i, j}
		if r, ok := memo[key]; ok {
			return r
		}
		var r bool
		switch {
		case i == len(p):
			r = j == len(v)
		case p[i] == '*':
			r = match(i+1, j) || (j < len(v) && match(i, j+1))
		case p[i] == '?':
			r = j < len(v) && match(i+1, j+1)
		case p[i] == '\\' && i+1 < len(p) && (p[i+1] == '*' || p[i+1] == '?'):
			r = j < len(v) && v[j] == p[i+1] && match(i+2, j+1)
		default:
			r = j < len(v) && v[j] == p[i] && match(i+1, j+1)
		}
		memo[key] = r
		return r
	}
	return match(0, 0)
}

func hasTag(tags []Tag, f Tag) bool {
	for _, t := range tags {
		if t.Key == f.Key && matchWildcard(f.Value, t.Value) {
			return true
		}
	}
	return false
}

// tagFilter is the {all, any, not_any} filter: every all, at least one any
// (when given), and none of not_any.
type tagFilter struct {
	All    []Tag `json:"all"`
	Any    []Tag `json:"any"`
	NotAny []Tag `json:"not_any"`
}

func (f *tagFilter) matches(tags []Tag) bool {
	if f == nil {
		return true
	}
	for _, t := range f.All {
		if !hasTag(tags, t) {
			return false
		}
	}
	if len(f.Any) > 0 {
		ok := false
		for _, t := range f.Any {
			if hasTag(tags, t) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, t := range f.NotAny {
		if hasTag(tags, t) {
			return false
		}
	}
	return true
}

func sortTags(tags []Tag) {
	slices.SortFunc(tags, func(a, b Tag) int { return strings.Compare(a.Key, b.Key) })
}
