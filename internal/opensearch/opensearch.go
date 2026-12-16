// Package opensearch is a small in-memory OpenSearch: indexes of JSON
// documents, written one at a time or with _bulk, and _search over them with
// the query types application code sends (match_all, match, multi_match,
// query_string, term, terms, bool). It answers with OpenSearch's response
// shapes and ignores SigV4, so an AWS-signed client pointed at it works.
//
// Scoring is not BM25. Text is split into lowercase words; a query word that
// equals a word of the field scores 1, one that starts a word (as an
// autocomplete subfield or a trailing * would) 0.5, and one within the edit
// distance a fuzziness allows 0.7. A field's boost (name^5) multiplies its
// score, and a subfield (name.autocomplete, state.search) reads its parent
// field. Hits sort by score, then by the order documents were written.
package opensearch

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// Prefix is where the server mounts the fake.
const Prefix = "/_opensearch"

// Version is the OpenSearch version the root endpoint reports.
const Version = "2.11.0"

type index struct {
	Docs  map[string]map[string]any `json:"docs"`
	Order []string                  `json:"order"`
}

func newIndex() *index { return &index{Docs: map[string]map[string]any{}} }

func (ix *index) put(id string, doc map[string]any) (created bool) {
	if _, ok := ix.Docs[id]; !ok {
		ix.Order = append(ix.Order, id)
		created = true
	}
	ix.Docs[id] = doc
	return created
}

func (ix *index) remove(id string) bool {
	if _, ok := ix.Docs[id]; !ok {
		return false
	}
	delete(ix.Docs, id)
	ix.Order = slices.DeleteFunc(ix.Order, func(s string) bool { return s == id })
	return true
}

// API is the fake. The zero value is not ready: use New.
type API struct {
	mu      sync.Mutex
	indexes map[string]*index
	// OnChange is called after anything changes, for persistence.
	OnChange func()
}

// New returns an empty OpenSearch.
func New() *API { return &API{indexes: map[string]*index{}} }

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// Index writes one document, for tests and the console.
func (a *API) Index(name, id string, doc map[string]any) {
	a.mu.Lock()
	a.ensure(name).put(id, doc)
	a.mu.Unlock()
	a.changed()
}

// Count is how many documents an index holds (0 when it does not exist).
func (a *API) Count(name string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ix := a.indexes[name]; ix != nil {
		return len(ix.Docs)
	}
	return 0
}

func (a *API) ensure(name string) *index {
	ix := a.indexes[name]
	if ix == nil {
		ix = newIndex()
		a.indexes[name] = ix
	}
	return ix
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers in OpenSearch's error shape.
func writeError(w http.ResponseWriter, status int, kind, reason string, extra map[string]any) {
	cause := map[string]any{"type": kind, "reason": reason}
	for k, v := range extra {
		cause[k] = v
	}
	writeJSON(w, status, map[string]any{
		"error":  map[string]any{"root_cause": []any{cause}, "type": kind, "reason": reason},
		"status": status,
	})
}

func indexNotFound(w http.ResponseWriter, name string) {
	writeError(w, http.StatusNotFound, "index_not_found_exception", "no such index ["+name+"]",
		map[string]any{"index": name, "resource.type": "index_or_alias", "resource.id": name})
}

// ServeHTTP answers OpenSearch's REST API under Prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.Trim(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	var parts []string
	if p != "" {
		parts = strings.Split(p, "/")
	}
	switch {
	case len(parts) == 0:
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"name": "localaws", "cluster_name": "localaws", "cluster_uuid": "localaws",
			"version": map[string]any{"distribution": "opensearch", "number": Version, "lucene_version": "9.7.0",
				"minimum_wire_compatibility_version": "7.10.0", "minimum_index_compatibility_version": "7.0.0"},
			"tagline": "The OpenSearch Project: https://opensearch.org/",
		})
	case parts[0] == "_bulk":
		a.bulk(w, r, "")
	case parts[0] == "_search":
		a.search(w, r, "")
	case strings.HasPrefix(parts[0], "_"):
		writeError(w, http.StatusBadRequest, "illegal_argument_exception", "localaws does not fake "+r.Method+" /"+p, nil)
	case len(parts) == 1:
		a.indexOp(w, r, parts[0])
	case parts[1] == "_bulk":
		a.bulk(w, r, parts[0])
	case parts[1] == "_search":
		a.search(w, r, parts[0])
	case parts[1] == "_count":
		a.count(w, r, parts[0])
	case parts[1] == "_refresh":
		writeJSON(w, http.StatusOK, map[string]any{"_shards": shards()})
	case parts[1] == "_doc" || parts[1] == "_create":
		id := ""
		if len(parts) > 2 {
			id = parts[2]
		}
		a.doc(w, r, parts[0], id, parts[1] == "_create")
	default:
		writeError(w, http.StatusBadRequest, "illegal_argument_exception", "localaws does not fake "+r.Method+" /"+p, nil)
	}
}

func shards() map[string]any {
	return map[string]any{"total": 1, "successful": 1, "skipped": 0, "failed": 0}
}

func (a *API) indexOp(w http.ResponseWriter, r *http.Request, name string) {
	a.mu.Lock()
	ix := a.indexes[name]
	switch r.Method {
	case http.MethodHead:
		a.mu.Unlock()
		if ix == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		a.mu.Unlock()
		if ix == nil {
			indexNotFound(w, name)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{name: map[string]any{"aliases": map[string]any{}, "mappings": map[string]any{}, "settings": map[string]any{}}})
	case http.MethodPut:
		if ix != nil {
			a.mu.Unlock()
			writeError(w, http.StatusBadRequest, "resource_already_exists_exception", "index ["+name+"] already exists", map[string]any{"index": name})
			return
		}
		a.indexes[name] = newIndex()
		a.mu.Unlock()
		a.changed()
		writeJSON(w, http.StatusOK, map[string]any{"acknowledged": true, "shards_acknowledged": true, "index": name})
	case http.MethodDelete:
		if ix == nil {
			a.mu.Unlock()
			indexNotFound(w, name)
			return
		}
		delete(a.indexes, name)
		a.mu.Unlock()
		a.changed()
		writeJSON(w, http.StatusOK, map[string]any{"acknowledged": true})
	default:
		a.mu.Unlock()
		writeError(w, http.StatusMethodNotAllowed, "illegal_argument_exception", r.Method+" is not allowed on an index", nil)
	}
}

func newID() string {
	raw := make([]byte, 10)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

func writeResult(name, id, result string) map[string]any {
	return map[string]any{"_index": name, "_id": id, "_version": 1, "result": result, "_shards": shards(), "_seq_no": 0, "_primary_term": 1}
}

func (a *API) doc(w http.ResponseWriter, r *http.Request, name, id string, createOnly bool) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		a.mu.Lock()
		var src map[string]any
		if ix := a.indexes[name]; ix != nil {
			src = ix.Docs[id]
		} else {
			a.mu.Unlock()
			indexNotFound(w, name)
			return
		}
		a.mu.Unlock()
		if src == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"_index": name, "_id": id, "found": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"_index": name, "_id": id, "_version": 1, "found": true, "_source": src})
	case http.MethodPut, http.MethodPost:
		var src map[string]any
		if err := json.NewDecoder(r.Body).Decode(&src); err != nil {
			writeError(w, http.StatusBadRequest, "mapper_parsing_exception", "failed to parse: "+err.Error(), nil)
			return
		}
		if id == "" {
			id = newID()
		}
		a.mu.Lock()
		ix := a.ensure(name)
		if _, exists := ix.Docs[id]; exists && createOnly {
			a.mu.Unlock()
			writeError(w, http.StatusConflict, "version_conflict_engine_exception", "["+id+"]: version conflict, document already exists", map[string]any{"index": name})
			return
		}
		created := ix.put(id, src)
		a.mu.Unlock()
		a.changed()
		if created {
			writeJSON(w, http.StatusCreated, writeResult(name, id, "created"))
			return
		}
		writeJSON(w, http.StatusOK, writeResult(name, id, "updated"))
	case http.MethodDelete:
		a.mu.Lock()
		ix := a.indexes[name]
		found := ix != nil && ix.remove(id)
		a.mu.Unlock()
		if !found {
			writeJSON(w, http.StatusNotFound, writeResult(name, id, "not_found"))
			return
		}
		a.changed()
		writeJSON(w, http.StatusOK, writeResult(name, id, "deleted"))
	default:
		writeError(w, http.StatusMethodNotAllowed, "illegal_argument_exception", r.Method+" is not allowed on a document", nil)
	}
}

// bulk applies an NDJSON _bulk body: index, create, update (doc, with
// doc_as_upsert) and delete.
func (a *API) bulk(w http.ResponseWriter, r *http.Request, defaultIndex string) {
	sc := bufio.NewScanner(r.Body)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var items []any
	errorsSeen := false
	a.mu.Lock()
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var action map[string]struct {
			Index string `json:"_index"`
			ID    string `json:"_id"`
		}
		if err := json.Unmarshal(line, &action); err != nil || len(action) != 1 {
			a.mu.Unlock()
			writeError(w, http.StatusBadRequest, "illegal_argument_exception", "Malformed action/metadata line ["+string(line)+"]", nil)
			return
		}
		var op string
		for k := range action {
			op = k
		}
		meta := action[op]
		name := meta.Index
		if name == "" {
			name = defaultIndex
		}
		id := meta.ID
		var src map[string]any
		if op != "delete" {
			if !sc.Scan() {
				a.mu.Unlock()
				writeError(w, http.StatusBadRequest, "illegal_argument_exception", "The bulk request must be terminated by a newline [\\n]", nil)
				return
			}
			if err := json.Unmarshal(sc.Bytes(), &src); err != nil {
				a.mu.Unlock()
				writeError(w, http.StatusBadRequest, "mapper_parsing_exception", "failed to parse: "+err.Error(), nil)
				return
			}
		}
		item := map[string]any{"_index": name, "_id": id, "_version": 1, "_shards": shards()}
		switch op {
		case "index", "create":
			if id == "" {
				id = newID()
				item["_id"] = id
			}
			ix := a.ensure(name)
			if _, exists := ix.Docs[id]; exists && op == "create" {
				item["status"] = http.StatusConflict
				item["error"] = map[string]any{"type": "version_conflict_engine_exception", "reason": "[" + id + "]: version conflict, document already exists"}
				errorsSeen = true
			} else if ix.put(id, src) {
				item["result"], item["status"] = "created", http.StatusCreated
			} else {
				item["result"], item["status"] = "updated", http.StatusOK
			}
		case "update":
			ix := a.ensure(name)
			doc, _ := src["doc"].(map[string]any)
			cur := ix.Docs[id]
			if cur == nil && src["doc_as_upsert"] != true {
				item["status"] = http.StatusNotFound
				item["error"] = map[string]any{"type": "document_missing_exception", "reason": "[" + id + "]: document missing"}
				errorsSeen = true
				break
			}
			merged := map[string]any{}
			for k, v := range cur {
				merged[k] = v
			}
			for k, v := range doc {
				merged[k] = v
			}
			if ix.put(id, merged) {
				item["result"], item["status"] = "created", http.StatusCreated
			} else {
				item["result"], item["status"] = "updated", http.StatusOK
			}
		case "delete":
			if ix := a.indexes[name]; ix != nil && ix.remove(id) {
				item["result"], item["status"] = "deleted", http.StatusOK
			} else {
				item["result"], item["status"] = "not_found", http.StatusNotFound
			}
		default:
			a.mu.Unlock()
			writeError(w, http.StatusBadRequest, "illegal_argument_exception", "Malformed action/metadata line, unknown action ["+op+"]", nil)
			return
		}
		items = append(items, map[string]any{op: item})
	}
	a.mu.Unlock()
	if err := sc.Err(); err != nil {
		writeError(w, http.StatusBadRequest, "illegal_argument_exception", err.Error(), nil)
		return
	}
	a.changed()
	if items == nil {
		items = []any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"took": 1, "errors": errorsSeen, "items": items})
}

type searchBody struct {
	Query json.RawMessage `json:"query"`
	Size  *int            `json:"size"`
	From  int             `json:"from"`
}

type hit struct {
	index, id string
	score     float64
	seq       int
	src       map[string]any
}

// targets are the indexes a path names: one, a comma list, a * pattern, or
// every index for "" and _all.
func (a *API) targets(spec string) ([]string, string) {
	if spec == "" || spec == "_all" || spec == "*" {
		names := make([]string, 0, len(a.indexes))
		for n := range a.indexes {
			names = append(names, n)
		}
		sort.Strings(names)
		return names, ""
	}
	var names []string
	for _, part := range strings.Split(spec, ",") {
		if strings.Contains(part, "*") {
			for n := range a.indexes {
				if ok, _ := path.Match(part, n); ok {
					names = append(names, n)
				}
			}
			continue
		}
		if a.indexes[part] == nil {
			return nil, part
		}
		names = append(names, part)
	}
	sort.Strings(names)
	return names, ""
}

func readBody(r *http.Request) (searchBody, error) {
	var b searchBody
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return b, err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &b); err != nil {
			return b, err
		}
	}
	if q := r.URL.Query().Get("q"); q != "" && len(b.Query) == 0 {
		b.Query, _ = json.Marshal(map[string]any{"query_string": map[string]any{"query": q}})
	}
	if s := r.URL.Query().Get("size"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			b.Size = &n
		}
	}
	if s := r.URL.Query().Get("from"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			b.From = n
		}
	}
	return b, nil
}

func (a *API) matches(w http.ResponseWriter, r *http.Request, spec string) ([]hit, searchBody, bool) {
	body, err := readBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "parsing_exception", "failed to parse search body: "+err.Error(), nil)
		return nil, body, false
	}
	q, err := parseQuery(body.Query)
	if err != nil {
		writeError(w, http.StatusBadRequest, "parsing_exception", err.Error(), nil)
		return nil, body, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	names, missing := a.targets(spec)
	if missing != "" {
		indexNotFound(w, missing)
		return nil, body, false
	}
	var hits []hit
	seq := 0
	for _, n := range names {
		ix := a.indexes[n]
		for _, id := range ix.Order {
			seq++
			if s := q.score(ix.Docs[id]); s > 0 {
				hits = append(hits, hit{index: n, id: id, score: s, seq: seq, src: ix.Docs[id]})
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].seq < hits[j].seq
	})
	return hits, body, true
}

func (a *API) search(w http.ResponseWriter, r *http.Request, spec string) {
	hits, body, ok := a.matches(w, r, spec)
	if !ok {
		return
	}
	size := 10
	if body.Size != nil {
		size = *body.Size
	}
	total := len(hits)
	var maxScore any
	if total > 0 {
		maxScore = hits[0].score
	}
	from := min(max(body.From, 0), total)
	end := min(from+max(size, 0), total)
	out := make([]any, 0, end-from)
	for _, h := range hits[from:end] {
		out = append(out, map[string]any{"_index": h.index, "_id": h.id, "_score": h.score, "_source": h.src})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"took": 1, "timed_out": false, "_shards": shards(),
		"hits": map[string]any{"total": map[string]any{"value": total, "relation": "eq"}, "max_score": maxScore, "hits": out},
	})
}

func (a *API) count(w http.ResponseWriter, r *http.Request, spec string) {
	hits, _, ok := a.matches(w, r, spec)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(hits), "_shards": shards()})
}

type snapshot struct {
	Indexes map[string]*index `json:"indexes"`
}

// Snapshot is the state to persist.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(snapshot{a.indexes})
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	for name, ix := range s.Indexes {
		if ix == nil || ix.Docs == nil {
			s.Indexes[name] = newIndex()
		}
	}
	if s.Indexes == nil {
		s.Indexes = map[string]*index{}
	}
	a.mu.Lock()
	a.indexes = s.Indexes
	a.mu.Unlock()
	return nil
}

// Reset deletes every index.
func (a *API) Reset() {
	a.mu.Lock()
	a.indexes = map[string]*index{}
	a.mu.Unlock()
	a.changed()
}

// Summary lists the indexes and their document counts, for the console.
func (a *API) Summary() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]int, len(a.indexes))
	for n, ix := range a.indexes {
		out[n] = len(ix.Docs)
	}
	return out
}

// tokens splits text into lowercase words of letters and digits.
func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
