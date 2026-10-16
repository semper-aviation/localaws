package traces

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The fixtures are one export from @opentelemetry/exporter-trace-otlp-proto
// 0.222.0 configured as Goodwin's Tracing.ts configures it (gzip, a bearer
// token), and the same three spans in otlp-transformer's JSON encoding.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type call struct {
	method, path, contentType, encoding, auth string
	body                                      []byte
}

func protoExport(t *testing.T) call {
	return call{http.MethodPost, Prefix + "/v1/traces", "application/x-protobuf", "gzip", "Bearer localaws_capture", fixture(t, "export.pb.gz")}
}

func jsonExport(t *testing.T) call {
	return call{http.MethodPost, Prefix + "/v1/traces", "application/json", "", "Bearer localaws_capture", fixture(t, "export.json")}
}

func send(t *testing.T, a *API, c call) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(c.method, c.path, bytes.NewReader(c.body))
	if c.contentType != "" {
		req.Header.Set("Content-Type", c.contentType)
	}
	if c.encoding != "" {
		req.Header.Set("Content-Encoding", c.encoding)
	}
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func only(t *testing.T, a *API) Detail {
	t.Helper()
	o := a.List(ListOptions{})
	if len(o.Traces) != 1 {
		t.Fatalf("traces = %d, want 1", len(o.Traces))
	}
	d, ok := a.Get(o.Traces[0].TraceID)
	if !ok {
		t.Fatal("trace not found by its id")
	}
	return d
}

func attr(t *testing.T, attrs []Attr, key string) Attr {
	t.Helper()
	for _, a := range attrs {
		if a.Key == key {
			return a
		}
	}
	t.Fatalf("no attribute %s in %v", key, attrs)
	return Attr{}
}

func TestKeepsWhatGoodwinsExporterSends(t *testing.T) {
	a := New(Options{})
	rec := send(t, a, protoExport(t))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/x-protobuf" || rec.Body.Len() != 0 {
		t.Fatalf("answer = %d %q %q, want 200, application/x-protobuf and an empty ExportTraceServiceResponse", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	d := only(t, a)
	if d.Name != "GET /api/v1/users/me" || d.Service != "goodwin-api" || d.Kind != "server" || !d.Root || d.HTTPStatus != 200 || d.SpanCount != 3 || d.Errors != 1 {
		t.Fatalf("summary = %+v", d.Summary)
	}
	var names []string
	for _, s := range d.Spans {
		names = append(names, strings.Repeat("  ", s.Depth)+s.Name)
	}
	if want := []string{"GET /api/v1/users/me", "  pg.query:SELECT goodwin", "  POST"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("tree = %q, want %q", names, want)
	}
	root, query, post := d.Spans[0], d.Spans[1], d.Spans[2]
	if root.ParentSpanID != "" || query.ParentSpanID != root.SpanID || post.ParentSpanID != root.SpanID {
		t.Fatalf("parents: root %q, query %q, post %q (root id %s)", root.ParentSpanID, query.ParentSpanID, post.ParentSpanID, root.SpanID)
	}
	if len(root.TraceID) != 32 || len(root.SpanID) != 16 || query.OffsetMs < 0 || root.DurationMs < query.DurationMs {
		t.Fatalf("ids or timing look wrong: %+v", root)
	}
	if root.Scope != "@opentelemetry/instrumentation-http" || root.ScopeVersion != "0.222.0" || attr(t, root.Resource, "service.version").Value != "1.2.3" {
		t.Fatalf("scope or resource: %q %q %v", root.Scope, root.ScopeVersion, root.Resource)
	}
	for _, c := range []struct {
		key, typ string
		value    any
	}{
		{"db.query.text", "string", "SELECT id FROM users WHERE id = ?"},
		{"db.rows", "int", int64(1)},
		{"ratio", "double", 0.25},
		{"cached", "bool", false},
		{"tags", "array", []any{"a", "b"}},
	} {
		got := attr(t, query.Attributes, c.key)
		if got.Type != c.typ || !reflect.DeepEqual(got.Value, c.value) {
			t.Errorf("%s = %s %#v, want %s %#v", c.key, got.Type, got.Value, c.typ, c.value)
		}
	}
	if query.Kind != "client" || len(query.Events) != 1 || query.Events[0].Name != "row" || attr(t, query.Events[0].Attributes, "count").Value != int64(1) {
		t.Fatalf("query span: %+v", query.Span)
	}
	if post.Status != "error" || post.StatusMessage != "Service Unavailable" || len(post.Events) != 1 || post.Events[0].Name != "exception" ||
		attr(t, post.Events[0].Attributes, "exception.message").Value != "upstream down" {
		t.Fatalf("POST span: %+v", post.Span)
	}
}

func TestDecodesJSONAsProtobuf(t *testing.T) {
	fromProto, fromJSON := New(Options{}), New(Options{})
	send(t, fromProto, protoExport(t))
	rec := send(t, fromJSON, jsonExport(t))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != "{}" {
		t.Fatalf("answer = %d %q %q, want Better Stack's 200 {}", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	p, j := only(t, fromProto), only(t, fromJSON)
	p.Received, j.Received = "", ""
	if !reflect.DeepEqual(p, j) {
		pj, _ := json.MarshalIndent(p, "", " ")
		jj, _ := json.MarshalIndent(j, "", " ")
		t.Fatalf("protobuf and JSON differ:\n%s\n---\n%s", pj, jj)
	}
}

func TestJSONTakesProtobufsOwnMapping(t *testing.T) {
	// snake_case keys, enum names and base64 ids, as protobuf's JSON mapping
	// writes them; the OTLP/JSON form is camelCase, numbers and hex.
	body := `{"resource_spans":[{"resource":{"attributes":[{"key":"service.name","value":{"string_value":"worker"}}]},
	  "scope_spans":[{"scope":{"name":"manual"},"spans":[{
	    "trace_id":"ASNFZ4mrze8BI0VniavN7w==","span_id":"ASNFZ4mrze8=","name":"job","kind":"SPAN_KIND_CONSUMER",
	    "start_time_unix_nano":"1000000","end_time_unix_nano":3000000,
	    "attributes":[{"key":"big","value":{"int_value":"9007199254740993"}},{"key":"blob","value":{"bytes_value":"AAE="}}],
	    "status":{"code":"STATUS_CODE_OK"},"future_field":true}]}]}]}`
	a := New(Options{})
	rec := send(t, a, call{http.MethodPost, Prefix + "/v1/traces", "application/json; charset=utf-8", "", "Bearer x", []byte(body)})
	if rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	s := only(t, a).Spans[0]
	if s.TraceID != "0123456789abcdef0123456789abcdef" || s.SpanID != "0123456789abcdef" || s.Kind != "consumer" || s.Status != "ok" || s.DurationMs != 2 || s.Service() != "worker" {
		t.Fatalf("span = %+v", s.Span)
	}
	if v := attr(t, s.Attributes, "big").Value; v != int64(9007199254740993) {
		t.Fatalf("big int = %#v, want it exact", v)
	}
	if b := attr(t, s.Attributes, "blob"); b.Type != "bytes" || b.Value != "AAE=" {
		t.Fatalf("bytes = %+v", b)
	}
}

func TestRefusesWhatBetterStackRefuses(t *testing.T) {
	gz := func(b []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(b)
		_ = zw.Close()
		return buf.Bytes()
	}
	// A span with a 15-byte trace id: field 1 of ResourceSpans > field 2 of
	// ScopeSpans > field 1 of Span.
	span := append([]byte{0x0a, 15}, bytes.Repeat([]byte{1}, 15)...)
	span = append(span, 0x12, 8, 1, 1, 1, 1, 1, 1, 1, 1)
	scope := append([]byte{0x12, byte(len(span))}, span...)
	shortID := append([]byte{0x0a, byte(len(scope) + 2), 0x12, byte(len(scope))}, scope...)
	for _, c := range []struct {
		name    string
		mutate  func(*call)
		status  int
		message string
	}{
		{"no token", func(c *call) { c.auth = "" }, 401, "Unauthorized"},
		{"an empty token", func(c *call) { c.auth = "Bearer " }, 401, "Unauthorized"},
		{"another scheme", func(c *call) { c.auth = "Basic eDp5" }, 401, "Unauthorized"},
		{"text/plain", func(c *call) { c.contentType = "text/plain" }, 415, "Content-Type must be"},
		{"brotli", func(c *call) { c.encoding = "br" }, 415, "Content-Encoding"},
		{"a body that is not gzip", func(c *call) { c.body = []byte("plain") }, 400, "invalid gzip body"},
		{"truncated protobuf", func(c *call) { c.body = gz([]byte{0x0a, 0x7f, 0x01}) }, 400, "truncated message"},
		{"a 15-byte trace id", func(c *call) { c.body = gz(shortID) }, 400, "invalid trace_id"},
		{"over 10 MiB", func(c *call) { c.encoding = ""; c.body = make([]byte, maxBody+1) }, 413, "at most 10 MiB"},
		{"GET", func(c *call) { c.method = http.MethodGet }, 405, "use POST"},
		{"logs", func(c *call) { c.path = Prefix + "/v1/logs" }, 404, "traces only"},
		{"invalid JSON", func(c *call) { c.contentType = "application/json"; c.encoding = ""; c.body = []byte("{") }, 400, "invalid JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := New(Options{})
			req := protoExport(t)
			c.mutate(&req)
			rec := send(t, a, req)
			var body struct{ Message string }
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != c.status || !strings.Contains(body.Message, c.message) {
				t.Fatalf("answer = %d %s, want %d with %q", rec.Code, rec.Body, c.status, c.message)
			}
			if o := a.List(ListOptions{}); o.Kept != 0 || o.Stats.Rejected != 1 || !strings.HasPrefix(o.Stats.LastError, strconv.Itoa(c.status)+" ") {
				t.Fatalf("after a refusal: kept %d, rejected %d, last error %q", o.Kept, o.Stats.Rejected, o.Stats.LastError)
			}
		})
	}
}

func TestARetriedExportReplacesItsSpans(t *testing.T) {
	a := New(Options{})
	send(t, a, protoExport(t))
	send(t, a, protoExport(t))
	o := a.List(ListOptions{})
	if o.Stats.Exports != 2 || o.Stats.Spans != 3 || o.Traces[0].SpanCount != 3 {
		t.Fatalf("after a retry: %d exports, %d spans counted, %d in the trace", o.Stats.Exports, o.Stats.Spans, o.Traces[0].SpanCount)
	}
}

func span(trace, id, parent, name string, start int64) Span {
	return Span{TraceID: trace, SpanID: id, ParentSpanID: parent, Name: name, Kind: "internal", Status: "unset", StartUnixNano: start, EndUnixNano: start + 1e6,
		Resource: []Attr{{Key: "service.name", Type: "string", Value: "svc-" + name}}}
}

func TestKeepsTheNewestTraces(t *testing.T) {
	a := New(Options{MaxTraces: 2})
	clock := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	for i, name := range []string{"first", "second", "third"} {
		a.add([]Span{span(strings.Repeat(string(rune('a'+i)), 32), "1111111111111111", "", name, int64(i+1)*1e9)})
	}
	o := a.List(ListOptions{})
	if o.Kept != 2 || o.Stats.DroppedTraces != 1 || len(o.Traces) != 2 || o.Traces[0].Name != "third" || o.Traces[1].Name != "second" {
		t.Fatalf("kept %d, dropped %d, list %+v", o.Kept, o.Stats.DroppedTraces, o.Traces)
	}
	if got := a.List(ListOptions{Query: "SEC"}).Traces; len(got) != 1 || got[0].Name != "second" {
		t.Fatalf("query: %+v", got)
	}
	if got := a.List(ListOptions{Service: "svc-third"}).Traces; len(got) != 1 || got[0].Name != "third" {
		t.Fatalf("service filter: %+v", got)
	}
	if got := a.List(ListOptions{ErrorsOnly: true}).Traces; len(got) != 0 {
		t.Fatalf("errors only: %+v", got)
	}
}

func TestASpanWhoseParentIsMissingStartsATreeOfItsOwn(t *testing.T) {
	a := New(Options{})
	tr := strings.Repeat("ab", 16)
	// The child's parent has not been exported yet (it is still running).
	a.add([]Span{span(tr, "2222222222222222", "1111111111111111", "child", 2e9), span(tr, "3333333333333333", "2222222222222222", "grandchild", 3e9)})
	d, _ := a.Get(tr)
	if d.Root || d.Name != "child" || len(d.Spans) != 2 || d.Spans[0].Depth != 0 || d.Spans[1].Depth != 1 {
		t.Fatalf("before the root: %+v", d)
	}
	a.add([]Span{span(tr, "1111111111111111", "", "root", 1e9)})
	d, _ = a.Get(tr)
	if !d.Root || d.Name != "root" || d.Spans[1].Name != "child" || d.Spans[2].Depth != 2 {
		t.Fatalf("after the root: %+v", d)
	}
}

func TestSurvivesARestart(t *testing.T) {
	a := New(Options{})
	send(t, a, protoExport(t))
	raw, _ := json.Marshal(a.Snapshot())
	b := New(Options{})
	if err := b.Restore(raw); err != nil {
		t.Fatal(err)
	}
	before, after := a.List(ListOptions{}), b.List(ListOptions{})
	if !reflect.DeepEqual(before, after) || after.Traces[0].HTTPStatus != 200 {
		t.Fatalf("restored list differs:\n%+v\n%+v", before, after)
	}
	send(t, b, protoExport(t))
	if got := b.List(ListOptions{}).Traces[0].SpanCount; got != 3 {
		t.Fatalf("a retry after a restart doubled the spans: %d", got)
	}
	b.Reset()
	if o := b.List(ListOptions{}); o.Kept != 0 || o.Stats.Exports != 0 {
		t.Fatalf("after Reset: %+v", o)
	}
}
