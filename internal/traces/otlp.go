package traces

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Attr is one attribute. Type is OTLP's AnyValue case: string, bool, int,
// double, array, kvlist, bytes (base64), or empty.
type Attr struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// Event is a span event, such as a recorded exception.
type Event struct {
	TimeUnixNano      int64  `json:"timeUnixNano"`
	Name              string `json:"name"`
	Attributes        []Attr `json:"attributes"`
	DroppedAttributes uint32 `json:"droppedAttributes,omitempty"`
}

// Link points at another span.
type Link struct {
	TraceID           string `json:"traceId"`
	SpanID            string `json:"spanId"`
	TraceState        string `json:"traceState,omitempty"`
	Attributes        []Attr `json:"attributes"`
	DroppedAttributes uint32 `json:"droppedAttributes,omitempty"`
}

// Span is one span as received, with its resource and instrumentation scope.
type Span struct {
	TraceID           string  `json:"traceId"`
	SpanID            string  `json:"spanId"`
	ParentSpanID      string  `json:"parentSpanId,omitempty"`
	TraceState        string  `json:"traceState,omitempty"`
	Name              string  `json:"name"`
	Kind              string  `json:"kind"`
	StartUnixNano     int64   `json:"startUnixNano"`
	EndUnixNano       int64   `json:"endUnixNano"`
	Status            string  `json:"status"`
	StatusMessage     string  `json:"statusMessage,omitempty"`
	Attributes        []Attr  `json:"attributes"`
	Events            []Event `json:"events"`
	Links             []Link  `json:"links"`
	DroppedAttributes uint32  `json:"droppedAttributes,omitempty"`
	DroppedEvents     uint32  `json:"droppedEvents,omitempty"`
	DroppedLinks      uint32  `json:"droppedLinks,omitempty"`
	Flags             uint32  `json:"flags,omitempty"`
	Scope             string  `json:"scope,omitempty"`
	ScopeVersion      string  `json:"scopeVersion,omitempty"`
	Resource          []Attr  `json:"resource"`
}

// Service is the resource's service.name, as Better Stack groups spans.
func (s Span) Service() string {
	for _, a := range s.Resource {
		if a.Key == "service.name" {
			if v, ok := a.Value.(string); ok {
				return v
			}
		}
	}
	return ""
}

// The enums' names, by number (opentelemetry-proto's trace.proto).
var (
	spanKinds    = []string{"unspecified", "internal", "server", "client", "producer", "consumer"}
	statusCodes  = []string{"unset", "ok", "error"}
	errTruncated = errors.New("truncated message")
)

func enumName(names []string, n uint64) string {
	if n < uint64(len(names)) {
		return names[n]
	}
	return strconv.FormatUint(n, 10)
}

// --- protobuf (application/x-protobuf)
//
// A small reader for the wire format
// (https://protobuf.dev/programming-guides/encoding/), enough for
// ExportTraceServiceRequest. Unknown fields are skipped, as a protobuf
// parser skips them, so newer exporters keep working.

type wire struct {
	b []byte
	i int
}

func (w *wire) done() bool { return w.i >= len(w.b) }

func (w *wire) varint() (uint64, error) {
	var v uint64
	for shift := 0; shift < 64; shift += 7 {
		if w.i >= len(w.b) {
			return 0, errTruncated
		}
		c := w.b[w.i]
		w.i++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, nil
		}
	}
	return 0, errors.New("varint overflows 64 bits")
}

// field reads a field's tag: its number and wire type.
func (w *wire) field() (int, int, error) {
	tag, err := w.varint()
	if err != nil {
		return 0, 0, err
	}
	if tag>>3 == 0 || tag>>3 > math.MaxInt32 {
		return 0, 0, fmt.Errorf("invalid field number %d", tag>>3)
	}
	return int(tag >> 3), int(tag & 7), nil
}

func (w *wire) bytes() ([]byte, error) {
	n, err := w.varint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(w.b)-w.i) {
		return nil, errTruncated
	}
	out := w.b[w.i : w.i+int(n)]
	w.i += int(n)
	return out, nil
}

func (w *wire) fixed64() (uint64, error) {
	if len(w.b)-w.i < 8 {
		return 0, errTruncated
	}
	v := binary.LittleEndian.Uint64(w.b[w.i:])
	w.i += 8
	return v, nil
}

func (w *wire) fixed32() (uint32, error) {
	if len(w.b)-w.i < 4 {
		return 0, errTruncated
	}
	v := binary.LittleEndian.Uint32(w.b[w.i:])
	w.i += 4
	return v, nil
}

func (w *wire) skip(wt int) error {
	var err error
	switch wt {
	case 0:
		_, err = w.varint()
	case 1:
		_, err = w.fixed64()
	case 2:
		_, err = w.bytes()
	case 5:
		_, err = w.fixed32()
	default:
		// Groups (3, 4) are proto2 and appear nowhere in OTLP.
		err = fmt.Errorf("unexpected wire type %d", wt)
	}
	return err
}

// each calls fn for every field of a message; fn reads the field's value or
// returns handled=false to have it skipped.
func each(b []byte, fn func(w *wire, num, wt int) (handled bool, err error)) error {
	w := &wire{b: b}
	for !w.done() {
		num, wt, err := w.field()
		if err != nil {
			return err
		}
		handled, err := fn(w, num, wt)
		if err != nil {
			return fmt.Errorf("field %d: %w", num, err)
		}
		if !handled {
			if err := w.skip(wt); err != nil {
				return fmt.Errorf("field %d: %w", num, err)
			}
		}
	}
	return nil
}

// want checks a field's wire type before it is read.
func want(num, wt, expected int) error {
	if wt != expected {
		return fmt.Errorf("field %d has wire type %d, want %d", num, wt, expected)
	}
	return nil
}

func decodeProto(body []byte) ([]Span, error) {
	var spans []Span
	err := each(body, func(w *wire, num, wt int) (bool, error) {
		if num != 1 { // resource_spans
			return false, nil
		}
		if err := want(num, wt, 2); err != nil {
			return true, err
		}
		b, err := w.bytes()
		if err != nil {
			return true, err
		}
		got, err := protoResourceSpans(b)
		spans = append(spans, got...)
		return true, err
	})
	return spans, err
}

func protoResourceSpans(b []byte) ([]Span, error) {
	var resource []Attr
	var scopes [][]byte
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch num {
		case 1: // resource
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			rb, err := w.bytes()
			if err != nil {
				return true, err
			}
			resource, err = protoAttrsOf(rb, 1)
			return true, err
		case 2: // scope_spans
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			sb, err := w.bytes()
			scopes = append(scopes, sb)
			return true, err
		}
		return false, nil
	})
	if err != nil {
		return nil, fmt.Errorf("resource_spans: %w", err)
	}
	if resource == nil {
		resource = []Attr{}
	}
	var spans []Span
	for _, sb := range scopes {
		got, err := protoScopeSpans(sb, resource)
		if err != nil {
			return nil, fmt.Errorf("scope_spans: %w", err)
		}
		spans = append(spans, got...)
	}
	return spans, nil
}

func protoScopeSpans(b []byte, resource []Attr) ([]Span, error) {
	var scope, version string
	var raw [][]byte
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch num {
		case 1: // scope
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			sb, err := w.bytes()
			if err != nil {
				return true, err
			}
			return true, each(sb, func(w *wire, num, wt int) (bool, error) {
				if (num == 1 || num == 2) && wt == 2 {
					v, err := w.bytes()
					if num == 1 {
						scope = string(v)
					} else {
						version = string(v)
					}
					return true, err
				}
				return false, nil
			})
		case 2: // spans
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			sb, err := w.bytes()
			raw = append(raw, sb)
			return true, err
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	spans := make([]Span, 0, len(raw))
	for _, sb := range raw {
		s, err := protoSpan(sb)
		if err != nil {
			return nil, fmt.Errorf("span: %w", err)
		}
		s.Scope, s.ScopeVersion, s.Resource = scope, version, resource
		spans = append(spans, s)
	}
	return spans, nil
}

func protoSpan(b []byte) (Span, error) {
	s := Span{Kind: spanKinds[0], Status: statusCodes[0], Attributes: []Attr{}, Events: []Event{}, Links: []Link{}}
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch num {
		case 1, 2, 4: // trace_id, span_id, parent_span_id
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			v, err := w.bytes()
			id := hex.EncodeToString(v)
			switch num {
			case 1:
				s.TraceID = id
			case 2:
				s.SpanID = id
			case 4:
				s.ParentSpanID = id
			}
			return true, err
		case 3, 5: // trace_state, name
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			v, err := w.bytes()
			if num == 3 {
				s.TraceState = string(v)
			} else {
				s.Name = string(v)
			}
			return true, err
		case 6: // kind
			if err := want(num, wt, 0); err != nil {
				return true, err
			}
			v, err := w.varint()
			s.Kind = enumName(spanKinds, v)
			return true, err
		case 7, 8: // start_time_unix_nano, end_time_unix_nano
			if err := want(num, wt, 1); err != nil {
				return true, err
			}
			v, err := w.fixed64()
			if num == 7 {
				s.StartUnixNano = int64(v)
			} else {
				s.EndUnixNano = int64(v)
			}
			return true, err
		case 9: // attributes
			attr, err := protoKeyValueField(w, num, wt)
			s.Attributes = append(s.Attributes, attr)
			return true, err
		case 10, 12, 14: // dropped_{attributes,events,links}_count
			if err := want(num, wt, 0); err != nil {
				return true, err
			}
			v, err := w.varint()
			switch num {
			case 10:
				s.DroppedAttributes = uint32(v)
			case 12:
				s.DroppedEvents = uint32(v)
			case 14:
				s.DroppedLinks = uint32(v)
			}
			return true, err
		case 11: // events
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			eb, err := w.bytes()
			if err != nil {
				return true, err
			}
			e, err := protoEvent(eb)
			s.Events = append(s.Events, e)
			return true, err
		case 13: // links
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			lb, err := w.bytes()
			if err != nil {
				return true, err
			}
			l, err := protoLink(lb)
			s.Links = append(s.Links, l)
			return true, err
		case 15: // status
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			sb, err := w.bytes()
			if err != nil {
				return true, err
			}
			return true, each(sb, func(w *wire, num, wt int) (bool, error) {
				switch {
				case num == 2 && wt == 2:
					v, err := w.bytes()
					s.StatusMessage = string(v)
					return true, err
				case num == 3 && wt == 0:
					v, err := w.varint()
					s.Status = enumName(statusCodes, v)
					return true, err
				}
				return false, nil
			})
		case 16: // flags
			if err := want(num, wt, 5); err != nil {
				return true, err
			}
			v, err := w.fixed32()
			s.Flags = v
			return true, err
		}
		return false, nil
	})
	return s, err
}

func protoEvent(b []byte) (Event, error) {
	e := Event{Attributes: []Attr{}}
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch {
		case num == 1 && wt == 1:
			v, err := w.fixed64()
			e.TimeUnixNano = int64(v)
			return true, err
		case num == 2 && wt == 2:
			v, err := w.bytes()
			e.Name = string(v)
			return true, err
		case num == 3:
			attr, err := protoKeyValueField(w, num, wt)
			e.Attributes = append(e.Attributes, attr)
			return true, err
		case num == 4 && wt == 0:
			v, err := w.varint()
			e.DroppedAttributes = uint32(v)
			return true, err
		}
		return false, nil
	})
	return e, err
}

func protoLink(b []byte) (Link, error) {
	l := Link{Attributes: []Attr{}}
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch {
		case (num == 1 || num == 2) && wt == 2:
			v, err := w.bytes()
			if num == 1 {
				l.TraceID = hex.EncodeToString(v)
			} else {
				l.SpanID = hex.EncodeToString(v)
			}
			return true, err
		case num == 3 && wt == 2:
			v, err := w.bytes()
			l.TraceState = string(v)
			return true, err
		case num == 4:
			attr, err := protoKeyValueField(w, num, wt)
			l.Attributes = append(l.Attributes, attr)
			return true, err
		case num == 5 && wt == 0:
			v, err := w.varint()
			l.DroppedAttributes = uint32(v)
			return true, err
		}
		return false, nil
	})
	return l, err
}

// protoAttrsOf reads the KeyValue list at field num of a message (a
// Resource's attributes are field 1).
func protoAttrsOf(b []byte, field int) ([]Attr, error) {
	attrs := []Attr{}
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		if num != field {
			return false, nil
		}
		attr, err := protoKeyValueField(w, num, wt)
		attrs = append(attrs, attr)
		return true, err
	})
	return attrs, err
}

func protoKeyValueField(w *wire, num, wt int) (Attr, error) {
	if err := want(num, wt, 2); err != nil {
		return Attr{}, err
	}
	b, err := w.bytes()
	if err != nil {
		return Attr{}, err
	}
	return protoKeyValue(b)
}

func protoKeyValue(b []byte) (Attr, error) {
	a := Attr{Type: "empty"}
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch {
		case num == 1 && wt == 2:
			v, err := w.bytes()
			a.Key = string(v)
			return true, err
		case num == 2 && wt == 2:
			v, err := w.bytes()
			if err != nil {
				return true, err
			}
			a.Type, a.Value, err = protoAnyValue(v)
			return true, err
		}
		return false, nil
	})
	return a, err
}

// protoAnyValue reads an AnyValue: its case and its value. An AnyValue with
// no case set is empty, as OTLP allows.
func protoAnyValue(b []byte) (string, any, error) {
	typ, value := "empty", any(nil)
	err := each(b, func(w *wire, num, wt int) (bool, error) {
		switch num {
		case 1, 7: // string_value, bytes_value
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			v, err := w.bytes()
			if num == 1 {
				typ, value = "string", string(v)
			} else {
				typ, value = "bytes", base64.StdEncoding.EncodeToString(v)
			}
			return true, err
		case 2, 3: // bool_value, int_value
			if err := want(num, wt, 0); err != nil {
				return true, err
			}
			v, err := w.varint()
			if num == 2 {
				typ, value = "bool", v != 0
			} else {
				typ, value = "int", int64(v)
			}
			return true, err
		case 4: // double_value
			if err := want(num, wt, 1); err != nil {
				return true, err
			}
			v, err := w.fixed64()
			typ, value = "double", jsonFloat(math.Float64frombits(v))
			return true, err
		case 5: // array_value
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			ab, err := w.bytes()
			if err != nil {
				return true, err
			}
			items := []any{}
			err = each(ab, func(w *wire, num, wt int) (bool, error) {
				if num != 1 {
					return false, nil
				}
				if err := want(num, wt, 2); err != nil {
					return true, err
				}
				vb, err := w.bytes()
				if err != nil {
					return true, err
				}
				_, v, err := protoAnyValue(vb)
				items = append(items, v)
				return true, err
			})
			typ, value = "array", items
			return true, err
		case 6: // kvlist_value
			if err := want(num, wt, 2); err != nil {
				return true, err
			}
			kb, err := w.bytes()
			if err != nil {
				return true, err
			}
			kvs, err := protoAttrsOf(kb, 1)
			typ, value = "kvlist", kvlistMap(kvs)
			return true, err
		}
		return false, nil
	})
	return typ, value, err
}

func kvlistMap(kvs []Attr) map[string]any {
	m := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return m
}

// jsonFloat keeps NaN and the infinities, which JSON has no numbers for, as
// the strings OTLP/JSON writes them as.
func jsonFloat(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return f
}

// --- JSON (application/json)
//
// OTLP/JSON is protobuf's JSON mapping with three differences
// (https://opentelemetry.io/docs/specs/otlp/#json-protobuf-encoding): trace
// and span ids are hex, enums are integers, and keys are lowerCamelCase.
// Like a protobuf JSON parser, this also takes the original snake_case keys,
// enum names and base64 ids, and ignores keys it doesn't know.

type jobj = map[string]any

func get(m jobj, camel string) any {
	if v, ok := m[camel]; ok {
		return v
	}
	var snake strings.Builder
	for _, r := range camel {
		if r >= 'A' && r <= 'Z' {
			snake.WriteByte('_')
			r += 'a' - 'A'
		}
		snake.WriteRune(r)
	}
	return m[snake.String()]
}

func objs(v any, what string) ([]jobj, error) {
	if v == nil {
		return nil, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array", what)
	}
	out := make([]jobj, 0, len(arr))
	for _, item := range arr {
		o, ok := item.(jobj)
		if !ok {
			return nil, fmt.Errorf("%s must hold objects", what)
		}
		out = append(out, o)
	}
	return out, nil
}

func str(v any, what string) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	}
	return "", fmt.Errorf("%s must be a string", what)
}

// integer reads an int64 field, which OTLP/JSON may write as a number or,
// to keep its precision, a string.
func integer(v any, what string) (int64, error) {
	switch x := v.(type) {
	case nil:
		return 0, nil
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, nil
		}
		if u, err := strconv.ParseUint(string(x), 10, 64); err == nil {
			return int64(u), nil
		}
	case string:
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return n, nil
		}
		if u, err := strconv.ParseUint(x, 10, 64); err == nil {
			return int64(u), nil
		}
	}
	return 0, fmt.Errorf("%s must be an integer", what)
}

// id reads a trace or span id: hex, as OTLP/JSON writes it, or base64, as
// protobuf's own JSON mapping would.
func id(v any, size int, what string) (string, error) {
	s, err := str(v, what)
	if err != nil || s == "" {
		return "", err
	}
	if b, err := hex.DecodeString(s); err == nil && len(b) == size {
		return strings.ToLower(s), nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == size {
		return hex.EncodeToString(b), nil
	}
	return "", fmt.Errorf("%s must be %d bytes in hex", what, size)
}

// enum reads an enum as its number or its proto name (SPAN_KIND_SERVER).
func enum(v any, names []string, prefix, what string) (string, error) {
	switch x := v.(type) {
	case nil:
		return names[0], nil
	case json.Number:
		n, err := x.Int64()
		if err != nil || n < 0 {
			return "", fmt.Errorf("%s must be an enum number", what)
		}
		return enumName(names, uint64(n)), nil
	case string:
		name := strings.ToLower(strings.TrimPrefix(x, prefix))
		for _, known := range names {
			if name == known {
				return known, nil
			}
		}
	}
	return "", fmt.Errorf("%s is not a known value", what)
}

func decodeJSON(body []byte) ([]Span, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var req jobj
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	rss, err := objs(get(req, "resourceSpans"), "resourceSpans")
	if err != nil {
		return nil, err
	}
	var spans []Span
	for _, rs := range rss {
		resource := []Attr{}
		if r, ok := get(rs, "resource").(jobj); ok {
			if resource, err = jsonAttrs(get(r, "attributes"), "resource.attributes"); err != nil {
				return nil, err
			}
		}
		sss, err := objs(get(rs, "scopeSpans"), "scopeSpans")
		if err != nil {
			return nil, err
		}
		for _, ss := range sss {
			var scope, version string
			if sc, ok := get(ss, "scope").(jobj); ok {
				if scope, err = str(get(sc, "name"), "scope.name"); err != nil {
					return nil, err
				}
				if version, err = str(get(sc, "version"), "scope.version"); err != nil {
					return nil, err
				}
			}
			raw, err := objs(get(ss, "spans"), "spans")
			if err != nil {
				return nil, err
			}
			for _, js := range raw {
				s, err := jsonSpan(js)
				if err != nil {
					return nil, err
				}
				s.Scope, s.ScopeVersion, s.Resource = scope, version, resource
				spans = append(spans, s)
			}
		}
	}
	return spans, nil
}

func jsonSpan(m jobj) (Span, error) {
	var s Span
	var err error
	fail := func(e error) (Span, error) { return Span{}, fmt.Errorf("span: %w", e) }
	if s.TraceID, err = id(get(m, "traceId"), 16, "traceId"); err != nil {
		return fail(err)
	}
	if s.SpanID, err = id(get(m, "spanId"), 8, "spanId"); err != nil {
		return fail(err)
	}
	if s.ParentSpanID, err = id(get(m, "parentSpanId"), 8, "parentSpanId"); err != nil {
		return fail(err)
	}
	if s.TraceState, err = str(get(m, "traceState"), "traceState"); err != nil {
		return fail(err)
	}
	if s.Name, err = str(get(m, "name"), "name"); err != nil {
		return fail(err)
	}
	if s.Kind, err = enum(get(m, "kind"), spanKinds, "SPAN_KIND_", "kind"); err != nil {
		return fail(err)
	}
	if s.StartUnixNano, err = integer(get(m, "startTimeUnixNano"), "startTimeUnixNano"); err != nil {
		return fail(err)
	}
	if s.EndUnixNano, err = integer(get(m, "endTimeUnixNano"), "endTimeUnixNano"); err != nil {
		return fail(err)
	}
	if s.Attributes, err = jsonAttrs(get(m, "attributes"), "attributes"); err != nil {
		return fail(err)
	}
	counts := []*uint32{&s.DroppedAttributes, &s.DroppedEvents, &s.DroppedLinks, &s.Flags}
	for i, key := range []string{"droppedAttributesCount", "droppedEventsCount", "droppedLinksCount", "flags"} {
		n, err := integer(get(m, key), key)
		if err != nil {
			return fail(err)
		}
		*counts[i] = uint32(n)
	}
	s.Status = statusCodes[0]
	if st, ok := get(m, "status").(jobj); ok {
		if s.Status, err = enum(get(st, "code"), statusCodes, "STATUS_CODE_", "status.code"); err != nil {
			return fail(err)
		}
		if s.StatusMessage, err = str(get(st, "message"), "status.message"); err != nil {
			return fail(err)
		}
	}
	events, err := objs(get(m, "events"), "events")
	if err != nil {
		return fail(err)
	}
	s.Events = []Event{}
	for _, je := range events {
		var e Event
		if e.TimeUnixNano, err = integer(get(je, "timeUnixNano"), "events.timeUnixNano"); err != nil {
			return fail(err)
		}
		if e.Name, err = str(get(je, "name"), "events.name"); err != nil {
			return fail(err)
		}
		if e.Attributes, err = jsonAttrs(get(je, "attributes"), "events.attributes"); err != nil {
			return fail(err)
		}
		n, err := integer(get(je, "droppedAttributesCount"), "events.droppedAttributesCount")
		if err != nil {
			return fail(err)
		}
		e.DroppedAttributes = uint32(n)
		s.Events = append(s.Events, e)
	}
	links, err := objs(get(m, "links"), "links")
	if err != nil {
		return fail(err)
	}
	s.Links = []Link{}
	for _, jl := range links {
		var l Link
		if l.TraceID, err = id(get(jl, "traceId"), 16, "links.traceId"); err != nil {
			return fail(err)
		}
		if l.SpanID, err = id(get(jl, "spanId"), 8, "links.spanId"); err != nil {
			return fail(err)
		}
		if l.TraceState, err = str(get(jl, "traceState"), "links.traceState"); err != nil {
			return fail(err)
		}
		if l.Attributes, err = jsonAttrs(get(jl, "attributes"), "links.attributes"); err != nil {
			return fail(err)
		}
		s.Links = append(s.Links, l)
	}
	return s, nil
}

func jsonAttrs(v any, what string) ([]Attr, error) {
	kvs, err := objs(v, what)
	if err != nil {
		return nil, err
	}
	out := make([]Attr, 0, len(kvs))
	for _, kv := range kvs {
		key, err := str(get(kv, "key"), what+".key")
		if err != nil {
			return nil, err
		}
		a := Attr{Key: key, Type: "empty"}
		if av, ok := get(kv, "value").(jobj); ok {
			if a.Type, a.Value, err = jsonAnyValue(av, what+"."+key); err != nil {
				return nil, err
			}
		}
		out = append(out, a)
	}
	return out, nil
}

func jsonAnyValue(m jobj, what string) (string, any, error) {
	if v := get(m, "stringValue"); v != nil {
		s, err := str(v, what)
		return "string", s, err
	}
	if v := get(m, "boolValue"); v != nil {
		b, ok := v.(bool)
		if !ok {
			return "", nil, fmt.Errorf("%s must be a boolean", what)
		}
		return "bool", b, nil
	}
	if v := get(m, "intValue"); v != nil {
		n, err := integer(v, what)
		return "int", n, err
	}
	if v := get(m, "doubleValue"); v != nil {
		switch x := v.(type) {
		case json.Number:
			f, err := x.Float64()
			return "double", f, err
		case string:
			if x == "NaN" || x == "Infinity" || x == "-Infinity" {
				return "double", x, nil
			}
		}
		return "", nil, fmt.Errorf("%s must be a number", what)
	}
	if v := get(m, "bytesValue"); v != nil {
		s, err := str(v, what)
		if err == nil {
			_, err = base64.StdEncoding.DecodeString(s)
		}
		return "bytes", s, err
	}
	if v := get(m, "arrayValue"); v != nil {
		arr, ok := v.(jobj)
		if !ok {
			return "", nil, fmt.Errorf("%s must be an object", what)
		}
		values, err := objs(get(arr, "values"), what)
		if err != nil {
			return "", nil, err
		}
		items := []any{}
		for _, iv := range values {
			_, x, err := jsonAnyValue(iv, what)
			if err != nil {
				return "", nil, err
			}
			items = append(items, x)
		}
		return "array", items, nil
	}
	if v := get(m, "kvlistValue"); v != nil {
		kl, ok := v.(jobj)
		if !ok {
			return "", nil, fmt.Errorf("%s must be an object", what)
		}
		kvs, err := jsonAttrs(get(kl, "values"), what)
		if err != nil {
			return "", nil, err
		}
		return "kvlist", kvlistMap(kvs), nil
	}
	return "empty", nil, nil
}
