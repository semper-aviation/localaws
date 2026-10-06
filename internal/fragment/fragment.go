// Package fragment is the slice of Fragment a billing integration calls: the
// Billing REST API (invoices, line items, transactions and their
// allocations, users, external accounts), its OAuth token endpoint, and the
// Ledger GraphQL queries this repo's projects send.
//
// Shapes and rules follow Fragment's published OpenAPI spec for the Billing
// API and the official @fragment-dev/ts-node SDK. Fragment publishes no prose
// docs for Billing, so a few behaviours (status codes for conflicts and
// unknown references, the meaning of the open filter, whether allocating
// changes an invoice's modified time) follow what callers rely on; the
// README lists them.
package fragment

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Prefix is where the server mounts the fake. An intercepted request keeps
// its own path after it: /oauth2/token, /billing/..., /graphql.
const Prefix = "/_fragment"

// API is the fake's state and HTTP surface.
type API struct {
	mu         sync.Mutex
	s          *store
	seed       Seed
	entryTypes []EntryType
	now        func() time.Time
	OnChange   func()
}

// Seed is what a project's workspace already holds: users the code never
// creates (platform and reserve accounts), external accounts, and the
// ledger's schema and accounts.
type Seed struct {
	Users    []SeedUser    `json:"users"`
	Accounts []SeedAccount `json:"accounts"`
	Ledger   LedgerConfig  `json:"ledger"`
}

// SeedUser is a user by external id, with tags.
type SeedUser struct {
	ExternalID string            `json:"externalId"`
	Tags       map[string]string `json:"tags"`
}

// SeedAccount is an external account by external id.
type SeedAccount struct {
	ExternalID string `json:"externalId"`
	Name       string `json:"name"`
}

// New returns a workspace holding seed; dir resolves the ledger schema's
// path.
func New(seed Seed, dir string) (*API, error) {
	types, err := seed.Ledger.LoadEntryTypes(dir)
	if err != nil {
		return nil, err
	}
	a := &API{s: newStore(), seed: seed, entryTypes: types, now: time.Now}
	a.applySeed()
	return a, nil
}

// applySeed adds what the seed names and the workspace lacks. Callers hold
// a.mu or own a.
func (a *API) applySeed() {
	for _, u := range a.seed.Users {
		if a.s.userByExt[u.ExternalID] != nil {
			continue
		}
		var tags []Tag
		for k, v := range u.Tags {
			tags = append(tags, Tag{k, v})
		}
		sortTags(tags)
		_, _ = a.s.createUser(createUserBody{ExternalID: u.ExternalID, Tags: tags})
	}
	for _, path := range a.seed.Ledger.Accounts {
		if !slices.Contains(a.s.Ledger.Accounts, path) {
			a.s.Ledger.Accounts = append(a.s.Ledger.Accounts, path)
		}
	}
	for _, acct := range a.seed.Accounts {
		if a.s.accountByExt[acct.ExternalID] == nil {
			name := acct.Name
			if name == "" {
				name = acct.ExternalID
			}
			_, _ = a.s.createAccount(createAccountBody{ExternalID: acct.ExternalID, Name: name})
		}
	}
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// ServeHTTP answers the token endpoint, the Billing API and the Ledger
// GraphQL endpoint.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), Prefix)
	switch {
	case path == "/oauth2/token":
		a.token(w, r)
	case path == "/graphql":
		if !authorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
			return
		}
		a.graphql(w, r)
	case path == "/billing" || strings.HasPrefix(path, "/billing/"):
		if !authorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
			return
		}
		a.billing(w, r, strings.TrimPrefix(path, "/billing"))
	default:
		writeError(w, &apiError{404, "localaws serves Fragment's /oauth2/token, /billing/... and /graphql"})
	}
}

// tokenPrefix marks tokens this fake issued; any of them is accepted, so a
// client's cached token outlives a localaws restart.
const tokenPrefix = "localaws_fragment_"

const tokenLifetime = 3600

// token is the OAuth2 client-credentials grant. The Billing SDK sends Basic
// auth and grant_type alone; the Ledger client may send its credentials and
// a scope in the form instead.
func (a *API) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "invalid_request"})
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	form, _ := url.ParseQuery(string(raw))
	if form.Get("grant_type") != "client_credentials" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = form.Get("client_id"), form.Get("client_secret")
	}
	if id == "" || secret == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tokenPrefix + newID(""), "token_type": "Bearer", "expires_in": tokenLifetime,
	})
}

func authorized(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && strings.HasPrefix(token, tokenPrefix)
}

// segments splits an escaped path, decoding each segment, so an id with an
// encoded / stays one segment.
func segments(escaped string) ([]string, bool) {
	parts := strings.Split(strings.Trim(escaped, "/"), "/")
	for i, p := range parts {
		dec, err := url.PathUnescape(p)
		if err != nil {
			return nil, false
		}
		parts[i] = dec
	}
	return parts, true
}

const maxBody = 4 << 20

func decode(r *http.Request, v any) *apiError {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return badRequest("could not read the request body")
	}
	if len(raw) > maxBody {
		return badRequest("request body is larger than %d bytes", maxBody)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return badRequest("%s must be %s", typeErr.Field, typeErr.Type)
		}
		return badRequest("request body is not valid JSON")
	}
	return nil
}

// billing routes the Billing API (paths relative to /billing).
func (a *API) billing(w http.ResponseWriter, r *http.Request, path string) {
	parts, ok := segments(path)
	if !ok {
		writeError(w, badRequest("path is not valid"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	status, body, mutated, err := a.dispatch(r, parts)
	if err != nil {
		writeError(w, err)
		return
	}
	if mutated {
		a.changed()
	}
	writeJSON(w, status, body)
}

type envelope struct {
	Data any `json:"data"`
}

func (a *API) dispatch(r *http.Request, p []string) (int, any, bool, *apiError) {
	s, now, m := a.s, a.now().UTC(), r.Method
	get, post, patch := m == http.MethodGet, m == http.MethodPost, m == http.MethodPatch
	switch {
	// users
	case len(p) == 1 && p[0] == "users" && post:
		var b createUserBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		u, err := s.createUser(b)
		if err != nil {
			return 0, nil, false, err
		}
		return 201, envelope{u}, true, nil
	case len(p) == 1 && p[0] == "users" && get:
		users := make([]*User, len(s.Users))
		copy(users, s.Users)
		return 200, envelope{users}, false, nil
	case len(p) == 2 && p[0] == "users" && patch:
		var b struct {
			Tags *tagOps `json:"tags"`
		}
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		u, err := s.updateUser(p[1], b.Tags)
		if err != nil {
			return 0, nil, false, err
		}
		return 200, envelope{u}, true, nil

	// external accounts
	case len(p) == 1 && p[0] == "external-accounts" && post:
		var b createAccountBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		acct, err := s.createAccount(b)
		if err != nil {
			return 0, nil, false, err
		}
		return 201, envelope{acct}, true, nil
	case len(p) == 1 && p[0] == "external-accounts" && get:
		return 200, envelope{append([]*Account{}, s.Accounts...)}, false, nil

	// invoices
	case len(p) == 1 && p[0] == "invoices" && post:
		var b createInvoiceBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		inv, err := s.createInvoice(b, now)
		if err != nil {
			return 0, nil, false, err
		}
		return 201, envelope{s.renderInvoice(inv)}, true, nil
	case len(p) == 1 && p[0] == "invoices" && get:
		out := make([]invoiceJSON, 0, len(s.Invoices))
		for _, inv := range s.Invoices {
			out = append(out, s.renderInvoice(inv))
		}
		return 200, envelope{out}, false, nil
	case len(p) == 2 && p[0] == "invoices" && p[1] == "search" && post:
		var b invoiceSearchBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		invoices, next, err := s.searchInvoices(b)
		if err != nil {
			return 0, nil, false, err
		}
		pi := map[string]string{}
		if next != "" {
			pi["next_cursor"] = next
		}
		return 200, envelope{map[string]any{"invoices": invoices, "page_info": pi}}, false, nil
	case len(p) == 2 && p[0] == "invoices" && p[1] == "batch-get" && post:
		var b struct {
			IDs []string `json:"ids"`
		}
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		if b.IDs == nil {
			return 0, nil, false, badRequest("ids is required")
		}
		if len(b.IDs) > maxBatchGet {
			return 0, nil, false, badRequest("ids takes at most %d invoice ids, got %d", maxBatchGet, len(b.IDs))
		}
		found, missing, seen := []invoiceDetailJSON{}, []string{}, map[string]bool{}
		for _, id := range b.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			if inv := s.invoiceByID[id]; inv != nil {
				found = append(found, s.detail(inv))
			} else {
				missing = append(missing, id)
			}
		}
		return 200, envelope{map[string]any{"invoices": found, "not_found": missing}}, false, nil
	case len(p) == 2 && p[0] == "invoices" && get:
		inv := s.invoiceByID[p[1]]
		if inv == nil {
			return 0, nil, false, notFound("Invoice %s not found", p[1])
		}
		return 200, envelope{s.detail(inv)}, false, nil
	case len(p) == 2 && p[0] == "invoices" && patch:
		var b updateInvoiceBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		inv, err := s.updateInvoice(p[1], b, now)
		if err != nil {
			return 0, nil, false, err
		}
		return 200, envelope{s.renderInvoice(inv)}, true, nil
	case len(p) == 3 && p[0] == "invoices" && p[2] == "history" && get:
		versions, ok := s.InvoiceLog[p[1]]
		if !ok {
			return 0, nil, false, notFound("Invoice %s not found", p[1])
		}
		out := make([]invoiceJSON, 0, len(versions))
		for i := range versions {
			out = append(out, s.renderInvoice(&versions[i]))
		}
		return 200, envelope{out}, false, nil

	// transactions
	case len(p) == 1 && p[0] == "transactions" && post:
		var b createTransactionBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		tx, err := s.createTransaction(b, now)
		if err != nil {
			return 0, nil, false, err
		}
		return 201, envelope{s.renderTransaction(tx)}, true, nil
	case len(p) == 1 && p[0] == "transactions" && get:
		q := r.URL.Query()
		var accounts []userRef
		if ref := q.Get("account"); ref != "" {
			acct := s.accountByID[ref]
			if acct == nil {
				acct = s.accountByExt[ref]
			}
			if acct == nil {
				return 200, envelope{[]transactionJSON{}}, false, nil
			}
			accounts = []userRef{{ID: acct.ID}}
		}
		txs, err := s.filterTransactions(accounts, nil, q.Get("reconciliation_status"))
		if err != nil {
			return 0, nil, false, err
		}
		return 200, envelope{s.renderTransactions(txs)}, false, nil
	case len(p) == 2 && p[0] == "transactions" && p[1] == "search" && post:
		var b transactionSearchBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		if b.Filter == nil {
			return 0, nil, false, badRequest("filter is required")
		}
		var accounts []userRef
		if b.Filter.Account != nil {
			if b.Filter.Account.Any == nil {
				return 0, nil, false, badRequest("filter.account.any is required")
			}
			accounts = b.Filter.Account.Any
		}
		txs, err := s.filterTransactions(accounts, b.Filter.Tags, b.Filter.Reconciliation)
		if err != nil {
			return 0, nil, false, err
		}
		ids := make([]string, len(txs))
		for i, tx := range txs {
			ids[i] = tx.ID
		}
		pageIDs, next, err := page(ids, b.PageInfo)
		if err != nil {
			return 0, nil, false, err
		}
		paged := make([]*Transaction, len(pageIDs))
		for i, id := range pageIDs {
			paged[i] = s.txByID[id]
		}
		pi := map[string]string{}
		if next != "" {
			pi["next_cursor"] = next
		}
		// data is the deprecated, unpaginated list; data_v2 pages.
		return 200, map[string]any{
			"data":    s.renderTransactions(txs),
			"data_v2": map[string]any{"transactions": s.renderTransactions(paged), "page_info": pi},
		}, false, nil
	case len(p) == 3 && p[0] == "transactions" && p[1] == "allocations" && p[2] == "search" && post:
		var b struct {
			Filter *struct {
				InvoiceID *struct {
					Any []string `json:"any"`
				} `json:"invoice_id"`
			} `json:"filter"`
		}
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		if b.Filter == nil || b.Filter.InvoiceID == nil || b.Filter.InvoiceID.Any == nil {
			return 0, nil, false, badRequest("filter.invoice_id.any is required")
		}
		return 200, envelope{s.searchAllocations(b.Filter.InvoiceID.Any)}, false, nil
	case len(p) == 2 && p[0] == "transactions" && get:
		tx := s.txByRef(p[1])
		if tx == nil {
			return 0, nil, false, notFound("Transaction %s not found", p[1])
		}
		return 200, envelope{s.renderTransaction(tx)}, false, nil
	case len(p) == 2 && p[0] == "transactions" && patch:
		var b updateTransactionBody
		if err := decode(r, &b); err != nil {
			return 0, nil, false, err
		}
		tx, err := s.updateTransaction(p[1], b, now)
		if err != nil {
			return 0, nil, false, err
		}
		return 200, envelope{s.renderTransaction(tx)}, true, nil
	case len(p) == 3 && p[0] == "transactions" && p[2] == "history" && get:
		tx := s.txByRef(p[1])
		if tx == nil {
			return 0, nil, false, notFound("Transaction %s not found", p[1])
		}
		versions := s.TxLog[tx.ID]
		out := make([]transactionJSON, 0, len(versions))
		for i := range versions {
			out = append(out, s.renderTransaction(&versions[i]))
		}
		return 200, envelope{out}, false, nil
	}
	return 0, nil, false, notFound("localaws's Fragment does not serve %s /billing/%s", m, strings.Join(p, "/"))
}

func (s *store) renderTransactions(txs []*Transaction) []transactionJSON {
	out := make([]transactionJSON, 0, len(txs))
	for _, tx := range txs {
		out = append(out, s.renderTransaction(tx))
	}
	return out
}

// searchAllocations lists every allocation on the invoices, zero amounts
// included, in transaction then allocation order.
func (s *store) searchAllocations(invoiceIDs []string) []allocationSearchJSON {
	want := map[string]bool{}
	for _, id := range invoiceIDs {
		want[id] = true
	}
	out := []allocationSearchJSON{}
	for _, tx := range s.Transactions {
		for _, al := range tx.Allocations {
			if !want[al.InvoiceID] {
				continue
			}
			u := s.userByID[al.UserID]
			out = append(out, allocationSearchJSON{
				ID: al.ID, InvoiceID: al.InvoiceID, Amount: amountString(al.Amount), Type: al.Type,
				User: refJSON{ID: u.ID, ExternalID: u.ExternalID}, Posted: tx.posted(),
				Transaction: refJSON{ID: tx.ID, ExternalID: tx.ExternalID},
			})
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err *apiError) {
	writeJSON(w, err.status, map[string]string{"error": err.message, "code": err.code()})
}

// --- persistence

// Snapshot persists the workspace.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(a.s)
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved, then adds seed entries it lacks.
func (a *API) Restore(raw []byte) error {
	s := newStore()
	if err := json.Unmarshal(raw, s); err != nil {
		return err
	}
	s.index()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.s = s
	a.applySeed()
	return nil
}

// Reset empties the workspace back to its seed.
func (a *API) Reset() {
	a.mu.Lock()
	a.s = newStore()
	a.applySeed()
	a.mu.Unlock()
	a.changed()
}

// basicAuth is what a client sends to the token endpoint; tests use it.
func basicAuth(id, secret string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(id+":"+secret))
}
