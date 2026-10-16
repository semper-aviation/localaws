// Package traces catches the spans an app exports over OTLP/HTTP
// (https://opentelemetry.io/docs/specs/otlp/#otlphttp), as Better Stack's
// OpenTelemetry sources receive them
// (https://betterstack.com/docs/logs/ingesting-data/http/traces/), and keeps
// them to look at: each trace as a tree of spans, with every attribute and
// event.
//
// Both encodings the spec defines are accepted, protobuf and JSON, gzip'd or
// not. Answers follow Better Stack's: 200 with an empty
// ExportTraceServiceResponse for protobuf and {} for JSON, and 401
// {"message":"Unauthorized"} without a bearer token.
package traces

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Prefix is where the fake is mounted.
const Prefix = "/_traces"

const (
	// maxBody is Better Stack's limit on one request, compressed.
	maxBody = 10 << 20
	// maxDecoded bounds what a gzip'd body may expand to.
	maxDecoded = 128 << 20
	// DefaultMaxTraces is how many traces are kept, newest first.
	DefaultMaxTraces = 500
	// maxSpansPerTrace keeps one runaway trace from holding everything.
	maxSpansPerTrace = 5000
)

// Options say how much is kept.
type Options struct {
	// MaxTraces is how many traces are kept; the oldest go first.
	MaxTraces int `json:"maxTraces"`
}

// Stats count what reached the fake.
type Stats struct {
	Exports       int64  `json:"exports"`
	Spans         int64  `json:"spans"`
	Rejected      int64  `json:"rejected"`
	DroppedTraces int64  `json:"droppedTraces"`
	DroppedSpans  int64  `json:"droppedSpans"`
	LastExport    string `json:"lastExport,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	LastErrorAt   string `json:"lastErrorAt,omitempty"`
}

type stored struct {
	ID       string    `json:"id"`
	Received time.Time `json:"received"`
	Updated  time.Time `json:"updated"`
	Spans    []Span    `json:"spans"`
	// bySpan finds a span again when an exporter retries a batch.
	bySpan map[string]int
}

// API keeps the traces.
type API struct {
	mu       sync.Mutex
	traces   map[string]*stored
	stats    Stats
	max      int
	now      func() time.Time
	OnChange func()
}

// New returns an empty store.
func New(opts Options) *API {
	max := opts.MaxTraces
	if max <= 0 {
		max = DefaultMaxTraces
	}
	return &API{traces: map[string]*stored{}, max: max, now: time.Now}
}

// ServeHTTP receives OTLP/HTTP exports under Prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	switch path {
	case "/v1/traces":
	case "/v1/logs", "/v1/metrics":
		a.reject(w, http.StatusNotFound, "localaws keeps traces only (POST /v1/traces); "+strings.TrimPrefix(path, "/v1/")+" are not kept")
		return
	default:
		a.reject(w, http.StatusNotFound, "Not found: OTLP traces go to POST /v1/traces")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		a.reject(w, http.StatusMethodNotAllowed, "Method not allowed: use POST")
		return
	}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || strings.TrimSpace(token) == "" {
		a.reject(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (media != "application/x-protobuf" && media != "application/json") {
		a.reject(w, http.StatusUnsupportedMediaType, "Content-Type must be application/x-protobuf or application/json")
		return
	}
	body, status, err := readBody(r)
	if err != nil {
		a.reject(w, status, err.Error())
		return
	}
	var spans []Span
	if media == "application/json" {
		spans, err = decodeJSON(body)
	} else {
		spans, err = decodeProto(body)
	}
	if err == nil {
		err = validate(spans)
	}
	if err != nil {
		a.reject(w, http.StatusBadRequest, "Invalid "+media+" ExportTraceServiceRequest: "+err.Error())
		return
	}
	a.add(spans)
	if media == "application/json" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}
	// An empty ExportTraceServiceResponse is zero bytes. The exporter warns
	// when a 200 body does not parse as one, as {} would not.
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

func readBody(r *http.Request) ([]byte, int, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("reading the body: %w", err)
	}
	if len(raw) > maxBody {
		return nil, http.StatusRequestEntityTooLarge, errors.New("Request too large: at most 10 MiB of compressed data")
	}
	switch enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
		return raw, 0, nil
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid gzip body: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(zr, maxDecoded+1))
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid gzip body: %w", err)
		}
		if len(body) > maxDecoded {
			return nil, http.StatusRequestEntityTooLarge, errors.New("Request too large once decompressed")
		}
		return body, 0, nil
	default:
		return nil, http.StatusUnsupportedMediaType, fmt.Errorf("Content-Encoding %q is not supported; use gzip or none", enc)
	}
}

// validate refuses spans OTLP calls invalid: a trace id other than 16 bytes
// or a span id other than 8, or ids that are all zeroes.
func validate(spans []Span) error {
	for _, s := range spans {
		if len(s.TraceID) != 32 || strings.Trim(s.TraceID, "0") == "" {
			return fmt.Errorf("span %q has an invalid trace_id", s.Name)
		}
		if len(s.SpanID) != 16 || strings.Trim(s.SpanID, "0") == "" {
			return fmt.Errorf("span %q has an invalid span_id", s.Name)
		}
	}
	return nil
}

// reject answers an error with a body in Better Stack's shape and counts it.
func (a *API) reject(w http.ResponseWriter, status int, message string) {
	a.mu.Lock()
	a.stats.Rejected++
	a.stats.LastError = fmt.Sprintf("%d %s", status, message)
	a.stats.LastErrorAt = a.now().UTC().Format(time.RFC3339)
	a.mu.Unlock()
	a.changed()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// add stores one export's spans. A span already held (an exporter's retry)
// is replaced, not doubled.
func (a *API) add(spans []Span) {
	now := a.now()
	a.mu.Lock()
	a.stats.Exports++
	a.stats.LastExport = now.UTC().Format(time.RFC3339)
	for _, s := range spans {
		t := a.traces[s.TraceID]
		if t == nil {
			t = &stored{ID: s.TraceID, Received: now, bySpan: map[string]int{}}
			a.traces[s.TraceID] = t
		}
		t.Updated = now
		if i, ok := t.bySpan[s.SpanID]; ok {
			t.Spans[i] = s
			continue
		}
		if len(t.Spans) >= maxSpansPerTrace {
			a.stats.DroppedSpans++
			continue
		}
		t.bySpan[s.SpanID] = len(t.Spans)
		t.Spans = append(t.Spans, s)
		a.stats.Spans++
	}
	a.trimLocked()
	a.mu.Unlock()
	a.changed()
}

// trimLocked drops the traces least recently added to beyond the limit.
func (a *API) trimLocked() {
	if len(a.traces) <= a.max {
		return
	}
	all := make([]*stored, 0, len(a.traces))
	for _, t := range a.traces {
		all = append(all, t)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Updated.Before(all[j].Updated) })
	for _, t := range all[:len(all)-a.max] {
		delete(a.traces, t.ID)
		a.stats.DroppedTraces++
	}
}

// --- what the tools read

// Summary is one trace in a list.
type Summary struct {
	TraceID    string  `json:"traceId"`
	Name       string  `json:"name"`
	Service    string  `json:"service"`
	Kind       string  `json:"kind"`
	Start      string  `json:"start"`
	DurationMs float64 `json:"durationMs"`
	SpanCount  int     `json:"spanCount"`
	Errors     int     `json:"errors"`
	// HTTPStatus is the root span's http.response.status_code, when it has one.
	HTTPStatus int64 `json:"httpStatus,omitempty"`
	// Root is false until the span without a parent arrives: a request
	// still running, or one whose root is in another service.
	Root     bool   `json:"root"`
	Received string `json:"received"`
}

// SpanView is a span placed in its trace: its depth in the tree and its
// start relative to the trace's.
type SpanView struct {
	Span
	Depth      int     `json:"depth"`
	OffsetMs   float64 `json:"offsetMs"`
	DurationMs float64 `json:"durationMs"`
}

// Detail is one trace with its spans in tree order.
type Detail struct {
	Summary
	Spans []SpanView `json:"spans"`
}

// ListOptions filter a list.
type ListOptions struct {
	// Query matches any span's name, or the trace id, ignoring case.
	Query string
	// Service keeps traces with a span from that service.
	Service    string
	ErrorsOnly bool
	Limit      int
}

// Overview is the list and the counts, for the tab and the CLI.
type Overview struct {
	Stats    Stats     `json:"stats"`
	Kept     int       `json:"kept"`
	Max      int       `json:"max"`
	Services []string  `json:"services"`
	Traces   []Summary `json:"traces"`
}

func ms(nanos int64) float64 { return float64(nanos) / 1e6 }

// asInt reads an int attribute, which a restored snapshot holds as a float64.
func asInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		return int64(x), x == float64(int64(x))
	}
	return 0, false
}

func iso(nanos int64) string {
	if nanos <= 0 {
		return ""
	}
	return time.Unix(0, nanos).UTC().Format(time.RFC3339Nano)
}

// rootOf is the earliest span whose parent the trace does not hold.
func rootOf(spans []Span, ids map[string]bool) (Span, bool) {
	var root Span
	found := false
	for _, s := range spans {
		if s.ParentSpanID != "" && ids[s.ParentSpanID] {
			continue
		}
		if !found || s.StartUnixNano < root.StartUnixNano {
			root, found = s, true
		}
	}
	return root, found
}

func summarize(t *stored) Summary {
	ids := make(map[string]bool, len(t.Spans))
	var start, end int64
	errs := 0
	for i, s := range t.Spans {
		ids[s.SpanID] = true
		if i == 0 || s.StartUnixNano < start {
			start = s.StartUnixNano
		}
		if s.EndUnixNano > end {
			end = s.EndUnixNano
		}
		if s.Status == "error" {
			errs++
		}
	}
	sum := Summary{TraceID: t.ID, SpanCount: len(t.Spans), Errors: errs, Received: t.Received.UTC().Format(time.RFC3339), Start: iso(start)}
	if end > start {
		sum.DurationMs = ms(end - start)
	}
	if root, ok := rootOf(t.Spans, ids); ok {
		sum.Name, sum.Service, sum.Kind = root.Name, root.Service(), root.Kind
		sum.Root = root.ParentSpanID == ""
		for _, a := range root.Attributes {
			if a.Key == "http.response.status_code" || a.Key == "http.status_code" {
				if n, ok := asInt(a.Value); ok {
					sum.HTTPStatus = n
				}
			}
		}
	}
	return sum
}

func matches(t *stored, sum Summary, o ListOptions) bool {
	if o.ErrorsOnly && sum.Errors == 0 && sum.HTTPStatus < 500 {
		return false
	}
	if o.Service != "" && !slices.ContainsFunc(t.Spans, func(s Span) bool { return s.Service() == o.Service }) {
		return false
	}
	if q := strings.ToLower(strings.TrimSpace(o.Query)); q != "" {
		return strings.Contains(t.ID, q) || slices.ContainsFunc(t.Spans, func(s Span) bool { return strings.Contains(strings.ToLower(s.Name), q) })
	}
	return true
}

// List is the traces, newest first.
func (a *API) List(o ListOptions) Overview {
	limit := o.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := Overview{Stats: a.stats, Kept: len(a.traces), Max: a.max, Services: []string{}, Traces: []Summary{}}
	services := map[string]bool{}
	type entry struct {
		sum   Summary
		start string
	}
	var all []entry
	for _, t := range a.traces {
		for _, s := range t.Spans {
			if name := s.Service(); name != "" {
				services[name] = true
			}
		}
		sum := summarize(t)
		if matches(t, sum, o) {
			all = append(all, entry{sum, sum.Start})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].start != all[j].start {
			return all[i].start > all[j].start
		}
		return all[i].sum.TraceID < all[j].sum.TraceID
	})
	for i, e := range all {
		if i == limit {
			break
		}
		out.Traces = append(out.Traces, e.sum)
	}
	for name := range services {
		out.Services = append(out.Services, name)
	}
	sort.Strings(out.Services)
	return out
}

// Get is one trace, its spans depth-first with siblings in start order. A
// span whose parent is missing starts a tree of its own.
func (a *API) Get(traceID string) (Detail, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.traces[strings.ToLower(traceID)]
	if t == nil {
		return Detail{}, false
	}
	sum := summarize(t)
	ids := make(map[string]bool, len(t.Spans))
	for _, s := range t.Spans {
		ids[s.SpanID] = true
	}
	children := map[string][]Span{}
	var roots []Span
	for _, s := range t.Spans {
		if s.ParentSpanID != "" && ids[s.ParentSpanID] && s.ParentSpanID != s.SpanID {
			children[s.ParentSpanID] = append(children[s.ParentSpanID], s)
		} else {
			roots = append(roots, s)
		}
	}
	byStart := func(list []Span) {
		sort.SliceStable(list, func(i, j int) bool { return list[i].StartUnixNano < list[j].StartUnixNano })
	}
	var start int64
	for i, s := range t.Spans {
		if i == 0 || s.StartUnixNano < start {
			start = s.StartUnixNano
		}
	}
	d := Detail{Summary: sum, Spans: make([]SpanView, 0, len(t.Spans))}
	seen := map[string]bool{}
	var walk func(s Span, depth int)
	walk = func(s Span, depth int) {
		if seen[s.SpanID] {
			return
		}
		seen[s.SpanID] = true
		v := SpanView{Span: s, Depth: depth, OffsetMs: ms(s.StartUnixNano - start)}
		if s.EndUnixNano > s.StartUnixNano {
			v.DurationMs = ms(s.EndUnixNano - s.StartUnixNano)
		}
		d.Spans = append(d.Spans, v)
		kids := children[s.SpanID]
		byStart(kids)
		for _, k := range kids {
			walk(k, depth+1)
		}
	}
	byStart(roots)
	for _, r := range roots {
		walk(r, 0)
	}
	// A cycle of parents leaves spans no root reaches; list them flat.
	for _, s := range t.Spans {
		walk(s, 0)
	}
	return d, true
}

// --- state

type snapshot struct {
	Traces []*stored `json:"traces"`
	Stats  Stats     `json:"stats"`
}

// Snapshot persists the traces and the counts.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := snapshot{Traces: make([]*stored, 0, len(a.traces)), Stats: a.stats}
	for _, t := range a.traces {
		s.Traces = append(s.Traces, t)
	}
	sort.Slice(s.Traces, func(i, j int) bool { return s.Traces[i].Updated.Before(s.Traces[j].Updated) })
	raw, _ := json.Marshal(s)
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.traces = map[string]*stored{}
	for _, t := range s.Traces {
		if t == nil || t.ID == "" {
			continue
		}
		t.bySpan = make(map[string]int, len(t.Spans))
		for i, sp := range t.Spans {
			t.bySpan[sp.SpanID] = i
		}
		a.traces[t.ID] = t
	}
	a.stats = s.Stats
	a.trimLocked()
	return nil
}

// Reset forgets every trace and the counts.
func (a *API) Reset() {
	a.mu.Lock()
	a.traces, a.stats = map[string]*stored{}, Stats{}
	a.mu.Unlock()
	a.changed()
}
