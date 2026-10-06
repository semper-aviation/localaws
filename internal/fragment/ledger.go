package fragment

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The Ledger API is GraphQL. Rather than a GraphQL engine, the fake reads
// which root field a document asks for (ledgerAccount, ledgerEntryGroups,
// ledgerEntries, reconcileTx), which variables feed its arguments, and
// answers with the whole object: a client reads the fields it selected and
// ignores the rest. Entries are posted by entry types written in Fragment's
// schema format (ledgerEntries.types), from a schema file or localaws.json
// (https://fragment.dev/guides/design-your-schema).

// LedgerConfig is the ledger's schema and starting accounts.
type LedgerConfig struct {
	// Schema is a Fragment schema file (JSON, // comments allowed); its
	// ledgerEntries.types are the entry types reconcileTx can post.
	Schema string `json:"schema"`
	// EntryTypes add to, or replace, the schema's types.
	EntryTypes []EntryType `json:"entryTypes"`
	// Accounts exist before anything posts to them.
	Accounts []string `json:"accounts"`
}

// EntryType is one ledgerEntries.types entry of a Fragment schema.
type EntryType struct {
	Type        string         `json:"type"`
	TypeVersion int            `json:"typeVersion,omitempty"`
	Description string         `json:"description,omitempty"`
	Lines       []LineTemplate `json:"lines"`
	Groups      []Tag          `json:"groups,omitempty"`
	Tags        []Tag          `json:"tags,omitempty"`
}

// LineTemplate is a line of an entry type: an account path and an amount,
// both {{parameter}} templates; the amount may add and subtract.
type LineTemplate struct {
	Key     string `json:"key"`
	Account struct {
		Path string `json:"path"`
	} `json:"account"`
	Amount   string `json:"amount"`
	Currency *struct {
		Code string `json:"code"`
	} `json:"currency,omitempty"`
	Tx *struct {
		ExternalID string `json:"externalId"`
	} `json:"tx,omitempty"`
}

// LoadEntryTypes reads the schema file (relative to dir) and adds the
// inline types, which win on the same type and version.
func (c LedgerConfig) LoadEntryTypes(dir string) ([]EntryType, error) {
	var types []EntryType
	if c.Schema != "" {
		path := c.Schema
		if !strings.HasPrefix(path, "/") {
			path = dir + "/" + path
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("fragment.ledger.schema: %w", err)
		}
		var schema struct {
			LedgerEntries struct {
				Types []EntryType `json:"types"`
			} `json:"ledgerEntries"`
		}
		if err := json.Unmarshal(stripLineComments(raw), &schema); err != nil {
			return nil, fmt.Errorf("fragment.ledger.schema %s: %w", c.Schema, err)
		}
		types = schema.LedgerEntries.Types
	}
	for _, t := range c.EntryTypes {
		at := slices.IndexFunc(types, func(e EntryType) bool { return e.Type == t.Type && e.TypeVersion == t.TypeVersion })
		if at >= 0 {
			types[at] = t
		} else {
			types = append(types, t)
		}
	}
	for _, t := range types {
		if t.Type == "" || len(t.Lines) == 0 {
			return nil, fmt.Errorf("fragment ledger entry type %q needs a type and at least one line", t.Type)
		}
	}
	return types, nil
}

// stripLineComments blanks // comments outside strings, as JSONC allows.
func stripLineComments(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inString, escaped := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			out = append(out, c)
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			if i < len(raw) {
				out = append(out, '\n')
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

// LedgerLine is one posted line.
type LedgerLine struct {
	Key        string `json:"key"`
	Account    string `json:"account"`
	Amount     int64  `json:"amount"`
	Currency   string `json:"currency"`
	TxExternal string `json:"txExternalId,omitempty"`
}

// LedgerEntry is one posted entry.
type LedgerEntry struct {
	ID          string         `json:"id"`
	IK          string         `json:"ik"`
	Type        string         `json:"type"`
	TypeVersion int            `json:"typeVersion"`
	Description string         `json:"description"`
	Posted      time.Time      `json:"posted"`
	Created     time.Time      `json:"created"`
	Parameters  map[string]any `json:"parameters"`
	Tags        []Tag          `json:"tags"`
	Groups      []Tag          `json:"groups"`
	Lines       []LedgerLine   `json:"lines"`
}

// ledger is the store's ledger half.
type ledger struct {
	Entries  []*LedgerEntry `json:"entries"`
	Accounts []string       `json:"accounts"`
}

var templateVar = regexp.MustCompile(`{{\s*([A-Za-z0-9_]+)\s*}}`)

func render(tmpl string, params map[string]any) (string, *apiError) {
	var missing string
	out := templateVar.ReplaceAllStringFunc(tmpl, func(m string) string {
		name := templateVar.FindStringSubmatch(m)[1]
		v, ok := params[name]
		if !ok || v == nil {
			missing = name
			return ""
		}
		return fmt.Sprint(v)
	})
	if missing != "" {
		return "", badRequest("parameter %s is missing", missing)
	}
	return out, nil
}

// evalAmount evaluates a rendered amount: integers joined by + and -.
func evalAmount(expr string) (int64, *apiError) {
	s := strings.ReplaceAll(expr, " ", "")
	if s == "" {
		return 0, badRequest("amount %q is empty", expr)
	}
	var total int64
	sign, start := int64(1), 0
	if s[0] == '-' || s[0] == '+' {
		if s[0] == '-' {
			sign = -1
		}
		start = 1
	}
	num := ""
	flush := func() *apiError {
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return badRequest("amount %q is not integer arithmetic", expr)
		}
		total += sign * n
		return nil
	}
	for i := start; i < len(s); i++ {
		c := s[i]
		if (c == '+' || c == '-') && num != "" {
			if err := flush(); err != nil {
				return 0, err
			}
			num, sign = "", 1
			if c == '-' {
				sign = -1
			}
			continue
		}
		if c == '-' && num == "" {
			sign = -sign
			continue
		}
		num += string(c)
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return total, nil
}

// post renders an entry type with parameters into an entry.
func post(t EntryType, params map[string]any, posted, now time.Time) (*LedgerEntry, *apiError) {
	e := &LedgerEntry{
		ID: newID("ledger_entry_"), IK: newID("ik_"), Type: t.Type, TypeVersion: t.TypeVersion,
		Posted: posted, Created: now, Parameters: params, Tags: []Tag{}, Groups: []Tag{},
	}
	if d, ok := params["description"].(string); ok {
		e.Description = d
	} else {
		e.Description = t.Description
	}
	for _, l := range t.Lines {
		path, err := render(l.Account.Path, params)
		if err != nil {
			return nil, err
		}
		amountExpr, err := render(l.Amount, params)
		if err != nil {
			return nil, err
		}
		amount, err := evalAmount(amountExpr)
		if err != nil {
			return nil, err
		}
		currency := "USD"
		if l.Currency != nil && l.Currency.Code != "" {
			currency = l.Currency.Code
		}
		line := LedgerLine{Key: l.Key, Account: path, Amount: amount, Currency: currency}
		if l.Tx != nil {
			if line.TxExternal, err = render(l.Tx.ExternalID, params); err != nil {
				return nil, err
			}
		}
		e.Lines = append(e.Lines, line)
	}
	for _, list := range []struct {
		from []Tag
		to   *[]Tag
	}{{t.Groups, &e.Groups}, {t.Tags, &e.Tags}} {
		for _, g := range list.from {
			v, err := render(g.Value, params)
			if err != nil {
				return nil, err
			}
			*list.to = append(*list.to, Tag{g.Key, v})
		}
	}
	return e, nil
}

func (l *ledger) accountExists(path string) bool {
	prefix := path + "/"
	for _, a := range l.Accounts {
		if a == path || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	for _, e := range l.Entries {
		for _, ln := range e.Lines {
			if ln.Account == path || strings.HasPrefix(ln.Account, prefix) {
				return true
			}
		}
	}
	return false
}

// balances sums lines by account and currency: own, and own plus
// descendants.
func (l *ledger) balance(path, currency string, withChildren bool) int64 {
	var sum int64
	for _, e := range l.Entries {
		for _, ln := range e.Lines {
			if ln.Currency != currency {
				continue
			}
			if ln.Account == path || (withChildren && strings.HasPrefix(ln.Account, path+"/")) {
				sum += ln.Amount
			}
		}
	}
	return sum
}

// children are the account's direct children, in path order.
func (l *ledger) children(path string) []string {
	seen := map[string]bool{}
	add := func(a string) {
		rest, ok := strings.CutPrefix(a, path+"/")
		if !ok {
			return
		}
		child, _, _ := strings.Cut(rest, "/")
		seen[path+"/"+child] = true
	}
	for _, a := range l.Accounts {
		add(a)
	}
	for _, e := range l.Entries {
		for _, ln := range e.Lines {
			add(ln.Account)
		}
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// --- filters (Fragment's *FilterSet inputs, as JSON)

// pathMatches: * stands for one path segment's value, never a /.
func pathMatches(pattern, path string) bool {
	re := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `[^/]*`) + "$"
	ok, _ := regexp.MatchString(re, path)
	return ok
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	}
	return "", false
}

// stringFilter is {equalTo, in, matches} on a string.
func stringFilter(f map[string]any, v string) bool {
	if f == nil {
		return true
	}
	if eq, ok := asString(f["equalTo"]); ok && f["equalTo"] != nil && eq != v {
		return false
	}
	if in, ok := f["in"].([]any); ok && !slices.ContainsFunc(in, func(x any) bool { s, _ := asString(x); return s == v }) {
		return false
	}
	if m, ok := asString(f["matches"]); ok && f["matches"] != nil && !pathMatches(m, v) {
		return false
	}
	return true
}

// intFilter is {equalTo, gt, gte, lt, lte} on an Int96, given as a number
// or a string.
func intFilter(f map[string]any, n int64) bool {
	for op, test := range map[string]func(int64) bool{
		"equalTo": func(v int64) bool { return n == v }, "gt": func(v int64) bool { return n > v },
		"gte": func(v int64) bool { return n >= v }, "lt": func(v int64) bool { return n < v },
		"lte": func(v int64) bool { return n <= v },
	} {
		raw, present := f[op]
		if !present || raw == nil {
			continue
		}
		s, _ := asString(raw)
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || !test(v) {
			return false
		}
	}
	return true
}

type groupBalance struct {
	Account  string
	Currency string
	Own      int64
}

func (b groupBalance) matches(f map[string]any) bool {
	if f == nil {
		return true
	}
	if acct := asMap(f["account"]); acct != nil && !stringFilter(asMap(acct["path"]), b.Account) {
		return false
	}
	if cur := asMap(f["currency"]); cur != nil {
		if eq := asMap(cur["equalTo"]); eq != nil {
			if code, _ := asString(eq["code"]); code != "" && code != b.Currency {
				return false
			}
		}
	}
	if own := asMap(f["ownBalance"]); own != nil && !intFilter(own, b.Own) {
		return false
	}
	return true
}

type group struct {
	Key, Value string
	Created    time.Time
	Entries    []*LedgerEntry // newest posted first
	Balances   []groupBalance
}

// groups collects every group key/value with its entries and the net of its
// lines per account, newest group first.
func (l *ledger) groups() []*group {
	byKey := map[[2]string]*group{}
	var order []*group
	for _, e := range l.Entries {
		for _, g := range e.Groups {
			k := [2]string{g.Key, g.Value}
			grp := byKey[k]
			if grp == nil {
				grp = &group{Key: g.Key, Value: g.Value, Created: e.Created}
				byKey[k] = grp
				order = append(order, grp)
			}
			grp.Entries = append(grp.Entries, e)
		}
	}
	for _, grp := range order {
		sums := map[[2]string]int64{}
		var keys [][2]string
		for _, e := range grp.Entries {
			for _, ln := range e.Lines {
				k := [2]string{ln.Account, ln.Currency}
				if _, ok := sums[k]; !ok {
					keys = append(keys, k)
				}
				sums[k] += ln.Amount
			}
		}
		for _, k := range keys {
			grp.Balances = append(grp.Balances, groupBalance{k[0], k[1], sums[k]})
		}
		sortNewest(grp.Entries)
	}
	slices.SortStableFunc(order, func(a, b *group) int { return b.Created.Compare(a.Created) })
	return order
}

func sortNewest(entries []*LedgerEntry) {
	slices.SortStableFunc(entries, func(a, b *LedgerEntry) int { return b.Posted.Compare(a.Posted) })
}

func (g *group) matches(f map[string]any) bool {
	if f == nil {
		return true
	}
	if !stringFilter(asMap(f["key"]), g.Key) || !stringFilter(asMap(f["value"]), g.Value) {
		return false
	}
	if bf := asMap(f["balance"]); bf != nil {
		return slices.ContainsFunc(g.Balances, func(b groupBalance) bool { return b.matches(bf) })
	}
	return true
}

func entryMatches(e *LedgerEntry, f map[string]any) bool {
	if f == nil {
		return true
	}
	if !stringFilter(asMap(f["type"]), e.Type) {
		return false
	}
	if tag := asMap(f["tag"]); tag != nil {
		if eq := asMap(tag["equalTo"]); eq != nil {
			k, _ := asString(eq["key"])
			v, _ := asString(eq["value"])
			if !slices.Contains(e.Tags, Tag{k, v}) {
				return false
			}
		}
	}
	if le := asMap(f["ledgerEntry"]); le != nil {
		if eq := asMap(le["equalTo"]); eq != nil {
			if ik, _ := asString(eq["ik"]); ik != "" && ik != e.IK {
				return false
			}
			if id, _ := asString(eq["id"]); id != "" && id != e.ID {
				return false
			}
		}
	}
	if p := asMap(f["posted"]); p != nil {
		for op, test := range map[string]func(time.Time) bool{
			"before": func(t time.Time) bool { return e.Posted.Before(t) }, "after": func(t time.Time) bool { return e.Posted.After(t) },
		} {
			if s, ok := asString(p[op]); ok && p[op] != nil {
				t, err := time.Parse(time.RFC3339Nano, s)
				if err != nil || !test(t) {
					return false
				}
			}
		}
	}
	return true
}

// --- GraphQL

type gqlRequest struct {
	Query         string         `json:"query"`
	Variables     map[string]any `json:"variables"`
	OperationName string         `json:"operationName"`
}

// args reads field(name: $var, ...) for the field's first occurrence:
// argument name → variable name.
func args(query, field string) map[string]string {
	at := strings.Index(query, field+"(")
	if at < 0 {
		return nil
	}
	depth, start := 0, at+len(field)
	end := start
	for i := start; i < len(query); i++ {
		switch query[i] {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth == 0 {
			end = i
			break
		}
	}
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)\s*:\s*\$(\w+)`).FindAllStringSubmatch(query[start:end], -1) {
		out[m[1]] = m[2]
	}
	return out
}

func (r gqlRequest) arg(field, name string) any {
	if v, ok := args(r.Query, field)[name]; ok {
		return r.Variables[v]
	}
	return nil
}

const (
	defaultFirst = 20
	maxFirst     = 200
)

// connection pages items by first and an after cursor (the index of the
// last item seen), the shape Fragment's connections have.
func connection[T any](items []T, first, after any) ([]T, map[string]any, error) {
	n := defaultFirst
	if s, ok := asString(first); ok && first != nil {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > maxFirst {
			return nil, nil, fmt.Errorf("first must be between 1 and %d", maxFirst)
		}
		n = v
	}
	start := 0
	if s, ok := after.(string); ok && s != "" {
		v, err := strconv.Atoi(strings.TrimPrefix(s, "cursor:"))
		if err != nil || v < 0 {
			return nil, nil, fmt.Errorf("after is not a cursor this API returned")
		}
		start = min(v+1, len(items))
	}
	end := min(start+n, len(items))
	info := map[string]any{"hasNextPage": end < len(items), "hasPreviousPage": start > 0, "startCursor": nil, "endCursor": nil}
	if end > start {
		info["startCursor"] = fmt.Sprintf("cursor:%d", start)
		info["endCursor"] = fmt.Sprintf("cursor:%d", end-1)
	}
	return items[start:end], info, nil
}

func (e *LedgerEntry) json(ledgerIK string) map[string]any {
	return map[string]any{
		"id": e.ID, "ik": e.IK, "type": e.Type, "description": e.Description,
		"posted": stamp(e.Posted), "created": stamp(e.Created), "parameters": e.Parameters,
		"tags": tagsOrEmpty(e.Tags), "groups": tagsOrEmpty(e.Groups), "ledger": map[string]any{"ik": ledgerIK},
		"lines": map[string]any{"nodes": linesJSON(e.Lines)},
	}
}

func linesJSON(lines []LedgerLine) []any {
	out := make([]any, 0, len(lines))
	for _, ln := range lines {
		m := map[string]any{
			"key": ln.Key, "amount": amountString(ln.Amount), "account": map[string]any{"path": ln.Account},
			"currency": map[string]any{"code": ln.Currency, "customCurrencyId": nil}, "tx": nil,
		}
		if ln.TxExternal != "" {
			m["tx"] = map[string]any{"externalId": ln.TxExternal, "externalAccount": map[string]any{"externalId": ""}}
		}
		out = append(out, m)
	}
	return out
}

type gqlError struct{ message string }

func (a *API) graphql(w http.ResponseWriter, r *http.Request) {
	var req gqlRequest
	if err := decode(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []any{map[string]any{"message": err.message}}})
		return
	}
	if req.Variables == nil {
		req.Variables = map[string]any{}
	}
	a.mu.Lock()
	data, mutated, gerr := a.ledgerQuery(req)
	a.mu.Unlock()
	if mutated {
		a.changed()
	}
	if gerr != nil {
		writeJSON(w, http.StatusOK, map[string]any{"data": data, "errors": []any{map[string]any{"message": gerr.message}}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (a *API) ledgerIK(req gqlRequest, field string) string {
	m := asMap(req.arg(field, "ledger"))
	if m == nil {
		if la := asMap(req.arg(field, "ledgerAccount")); la != nil {
			m = asMap(la["ledger"])
		}
	}
	ik, _ := asString(m["ik"])
	return ik
}

func (a *API) ledgerQuery(req gqlRequest) (map[string]any, bool, *gqlError) {
	q, l, now := req.Query, &a.s.Ledger, a.now().UTC()
	switch {
	case strings.Contains(q, "reconcileTx("):
		return a.reconcile(req, now)

	case strings.Contains(q, "ledgerAccount("):
		la := asMap(req.arg("ledgerAccount", "ledgerAccount"))
		path, _ := asString(la["path"])
		if path == "" || !l.accountExists(path) {
			return map[string]any{"ledgerAccount": nil}, false, &gqlError{"Not found: ledger account " + path}
		}
		currency := "USD"
		if m := regexp.MustCompile(`code:\s*(\w+)`).FindStringSubmatch(q); m != nil {
			currency = m[1]
		}
		account := map[string]any{
			"path": path, "balance": amountString(l.balance(path, currency, true)),
			"ownBalance":   amountString(l.balance(path, currency, false)),
			"childBalance": amountString(l.balance(path, currency, true) - l.balance(path, currency, false)),
			"currency":     map[string]any{"code": currency},
		}
		if strings.Contains(q, "childLedgerAccounts(") {
			kids, info, err := connection(l.children(path), req.arg("childLedgerAccounts", "first"), req.arg("childLedgerAccounts", "after"))
			if err != nil {
				return nil, false, &gqlError{err.Error()}
			}
			nodes := make([]any, 0, len(kids))
			for _, k := range kids {
				nodes = append(nodes, map[string]any{
					"path": k, "ownBalance": amountString(l.balance(k, currency, false)),
					"balance": amountString(l.balance(k, currency, true)), "currency": map[string]any{"code": currency},
				})
			}
			account["childLedgerAccounts"] = map[string]any{"nodes": nodes, "pageInfo": info}
		}
		return map[string]any{"ledgerAccount": account}, false, nil

	case strings.Contains(q, "ledgerEntryGroups("):
		filter := asMap(req.arg("ledgerEntryGroups", "filter"))
		var matched []*group
		for _, g := range l.groups() {
			if g.matches(filter) {
				matched = append(matched, g)
			}
		}
		page, info, err := connection(matched, req.arg("ledgerEntryGroups", "first"), req.arg("ledgerEntryGroups", "after"))
		if err != nil {
			return nil, false, &gqlError{err.Error()}
		}
		balanceFilter := asMap(req.arg("balances", "filter"))
		entryFilter := asMap(req.arg("ledgerEntries", "filter"))
		ik := a.ledgerIK(req, "ledger")
		nodes := make([]any, 0, len(page))
		for _, g := range page {
			var rows []any
			for _, b := range g.Balances {
				if b.matches(balanceFilter) {
					rows = append(rows, map[string]any{"account": map[string]any{"path": b.Account}, "currency": map[string]any{"code": b.Currency}, "ownBalance": amountString(b.Own)})
				}
			}
			rows, _, _ = connection(rows, nil, nil)
			var entries []any
			for _, e := range g.Entries {
				if entryMatches(e, entryFilter) {
					entries = append(entries, e.json(ik))
				}
			}
			entries, _, _ = connection(entries, nil, nil)
			nodes = append(nodes, map[string]any{
				"key": g.Key, "value": g.Value, "created": stamp(g.Created),
				"balances": map[string]any{"nodes": orEmpty(rows)}, "ledgerEntries": map[string]any{"nodes": orEmpty(entries)},
			})
		}
		return map[string]any{"ledger": map[string]any{"ik": ik, "ledgerEntryGroups": map[string]any{"nodes": nodes, "pageInfo": info}}}, false, nil

	case strings.Contains(q, "ledgerEntries("):
		filter := asMap(req.arg("ledgerEntries", "filter"))
		var matched []*LedgerEntry
		for _, e := range l.Entries {
			if entryMatches(e, filter) {
				matched = append(matched, e)
			}
		}
		sortNewest(matched)
		page, info, err := connection(matched, req.arg("ledgerEntries", "first"), req.arg("ledgerEntries", "after"))
		if err != nil {
			return nil, false, &gqlError{err.Error()}
		}
		ik := a.ledgerIK(req, "ledger")
		nodes := make([]any, 0, len(page))
		for _, e := range page {
			nodes = append(nodes, e.json(ik))
		}
		return map[string]any{"ledger": map[string]any{"ik": ik, "ledgerEntries": map[string]any{"nodes": nodes, "pageInfo": info}}}, false, nil
	}
	return nil, false, &gqlError{"localaws's Fragment Ledger answers ledgerAccount, ledgerEntryGroups, ledgerEntries and reconcileTx; operation " + req.OperationName + " asks for something else"}
}

func orEmpty(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

var (
	reType       = regexp.MustCompile(`\btype:\s*"([^"]+)"`)
	reVersion    = regexp.MustCompile(`\btypeVersion:\s*(\d+)`)
	reParameters = regexp.MustCompile(`parameters:\s*{([^}]*)}`)
	reParam      = regexp.MustCompile(`(\w+)\s*:\s*(?:\$(\w+)|"([^"]*)")`)
)

// reconcile posts an entry for external transactions, once per transaction:
// reconciling the same transactions again returns the first entry with
// isIkReplay (https://fragment.dev/guides/reconcile-payments).
func (a *API) reconcile(req gqlRequest, now time.Time) (map[string]any, bool, *gqlError) {
	fail := func(code, msg string) (map[string]any, bool, *gqlError) {
		return map[string]any{"reconcileTx": map[string]any{"__typename": "BadRequestError", "code": code, "message": msg, "retryable": false}}, false, nil
	}
	m := reType.FindStringSubmatch(req.Query)
	if m == nil {
		return fail("bad_request", "reconcileTx needs an entry type")
	}
	typ, version := m[1], 0
	if v := reVersion.FindStringSubmatch(req.Query); v != nil {
		version, _ = strconv.Atoi(v[1])
	}
	params := map[string]any{}
	if block := reParameters.FindStringSubmatch(req.Query); block != nil {
		for _, p := range reParam.FindAllStringSubmatch(block[1], -1) {
			if p[2] != "" {
				if v, ok := req.Variables[p[2]]; ok && v != nil {
					params[p[1]] = v
				}
			} else {
				params[p[1]] = p[3]
			}
		}
	}
	ik := a.ledgerIK(req, "reconcileTx")
	if ik == "" {
		if e := asMap(asMap(req.Variables)["entry"]); e != nil {
			ik, _ = asString(asMap(e["ledger"])["ik"])
		}
		if v, ok := asString(req.Variables["ledgerIk"]); ok {
			ik = v
		}
	}
	t, ok := a.entryType(typ, version)
	if !ok {
		return fail("bad_request", fmt.Sprintf("Ledger entry type %s (version %d) is not in the schema localaws was given", typ, version))
	}
	entry, err := post(t, params, now, now)
	if err != nil {
		return fail("bad_request", err.message)
	}
	// The same external transaction reconciles once: a repeat replays.
	for _, ln := range entry.Lines {
		if ln.TxExternal == "" {
			continue
		}
		for _, prev := range a.s.Ledger.Entries {
			if slices.ContainsFunc(prev.Lines, func(p LedgerLine) bool { return p.TxExternal == ln.TxExternal && p.Account == ln.Account }) {
				return reconcileResult(prev, ik, true), false, nil
			}
		}
	}
	a.s.Ledger.Entries = append(a.s.Ledger.Entries, entry)
	return reconcileResult(entry, ik, false), true, nil
}

func reconcileResult(e *LedgerEntry, ledgerIK string, replay bool) map[string]any {
	entry := e.json(ledgerIK)
	delete(entry, "lines")
	return map[string]any{"reconcileTx": map[string]any{
		"__typename": "ReconcileTxResult", "isIkReplay": replay, "entry": entry, "lines": linesJSON(e.Lines),
	}}
}

// entryType finds a type by name and version; a version of 0 on either
// side matches any.
func (a *API) entryType(typ string, version int) (EntryType, bool) {
	for _, t := range a.entryTypes {
		if t.Type == typ && (t.TypeVersion == version || t.TypeVersion == 0 || version == 0) {
			return t, true
		}
	}
	return EntryType{}, false
}

// AddEntry posts an entry by type, as the systems that write the ledger do;
// posted defaults to now.
func (a *API) AddEntry(typ string, version int, params map[string]any, posted *time.Time) (*LedgerEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.entryType(typ, version)
	if !ok {
		return nil, fmt.Errorf("ledger entry type %s (version %d) is not configured; add it under fragment.ledger", typ, version)
	}
	now := a.now().UTC()
	when := now
	if posted != nil {
		when = posted.UTC()
	}
	e, err := post(t, params, when, now)
	if err != nil {
		return nil, err
	}
	a.s.Ledger.Entries = append(a.s.Ledger.Entries, e)
	defer a.changed()
	return e, nil
}
