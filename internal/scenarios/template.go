package scenarios

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// A template, {{params.<name>}} or {{steps.<index or id>.<field>…}}, puts a
// parameter or part of an earlier step's output into a step. How depends on
// where it is, so that no value can change the shape of what it lands in:
// in SQL it is a bound parameter, in JSON a JSON value (a whole-string
// template keeps the value's type; | number and | json convert it), in a URL
// an escaped component, elsewhere plain text. SQL also takes :name for a
// parameter.

// ref is one template, or one :name in SQL.
type ref struct {
	root   string   // "params" or "steps"
	path   []string // after the root
	filter string   // "", "number", "json" or "string"
	colon  bool     // written :name
}

func (r ref) String() string {
	if r.colon {
		return ":" + r.path[0]
	}
	s := r.root + "." + strings.Join(r.path, ".")
	if r.filter != "" {
		s += " | " + r.filter
	}
	return "{{" + s + "}}"
}

var (
	segment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	filters = map[string]bool{"number": true, "json": true, "string": true}
)

// parseRef parses what is between {{ and }}.
func parseRef(inner string) (ref, error) {
	expr, filter, _ := strings.Cut(inner, "|")
	r := ref{filter: strings.TrimSpace(filter)}
	if strings.Contains(inner, "|") && !filters[r.filter] {
		return ref{}, fmt.Errorf("{{%s}}: unknown filter %q (have number, json, string)", strings.TrimSpace(inner), r.filter)
	}
	parts := strings.Split(strings.TrimSpace(expr), ".")
	for _, p := range parts {
		if !segment.MatchString(p) {
			return ref{}, fmt.Errorf("{{%s}}: a template is params.<name> or steps.<index or id>.<field>…", strings.TrimSpace(inner))
		}
	}
	r.root, r.path = parts[0], parts[1:]
	switch {
	case r.root == "params" && len(r.path) == 1, r.root == "steps" && len(r.path) >= 1:
		return r, nil
	}
	return ref{}, fmt.Errorf("{{%s}}: a template is params.<name> or steps.<index or id>.<field>…", strings.TrimSpace(inner))
}

// template is a string cut into literal text and templates.
type template struct {
	text []string // len(refs)+1 pieces of text around the refs
	refs []ref
}

func parseTemplate(s string) (template, error) {
	var t template
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			t.text = append(t.text, s)
			return t, nil
		}
		end := strings.Index(s[start:], "}}")
		if end < 0 {
			return template{}, fmt.Errorf("%q has a {{ without its }}", clipText(s, 60))
		}
		r, err := parseRef(s[start+2 : start+end])
		if err != nil {
			return template{}, err
		}
		t.text = append(t.text, s[:start])
		t.refs = append(t.refs, r)
		s = s[start+end+2:]
	}
}

func parseTemplates(s string) ([]ref, error) {
	t, err := parseTemplate(s)
	return t.refs, err
}

// whole reports whether the template is one ref and nothing else.
func (t template) whole() bool {
	return len(t.refs) == 1 && t.text[0] == "" && t.text[1] == ""
}

// scope is what templates can refer to during a run.
type scope struct {
	params map[string]string
	steps  []stepValue
	ids    map[string]int
}

type stepValue struct {
	output  any
	done    bool
	skipped bool
}

// value is what r refers to, with its filter applied.
func (sc *scope) value(r ref) (any, error) {
	v, err := sc.lookup(r)
	if err != nil {
		return nil, err
	}
	switch r.filter {
	case "string":
		return stringify(v), nil
	case "number":
		s := stringify(v)
		if _, err := strconv.ParseFloat(s, 64); err != nil || !json.Valid([]byte(s)) {
			return nil, fmt.Errorf("%s: %q is not a number", r, s)
		}
		return json.Number(s), nil
	case "json":
		if _, ok := v.(string); !ok {
			return v, nil
		}
		var parsed any
		if err := unmarshalNumbers([]byte(v.(string)), &parsed); err != nil {
			return nil, fmt.Errorf("%s: the value is not JSON: %w", r, err)
		}
		return parsed, nil
	}
	return v, nil
}

func (sc *scope) lookup(r ref) (any, error) {
	if r.root == "params" {
		v, ok := sc.params[r.path[0]]
		if !ok {
			return nil, fmt.Errorf("%s: no parameter %q", r, r.path[0])
		}
		return v, nil
	}
	key := r.path[0]
	index, err := strconv.Atoi(key)
	if err != nil {
		var ok bool
		if index, ok = sc.ids[key]; !ok {
			return nil, fmt.Errorf("%s: no step has the id %q", r, key)
		}
	}
	if index < 0 || index >= len(sc.steps) || !sc.steps[index].done {
		return nil, fmt.Errorf("%s: step %s has not run yet", r, key)
	}
	if sc.steps[index].skipped {
		return nil, fmt.Errorf("%s: step %s was skipped, as a dry run skips everything but SQL", r, key)
	}
	v := sc.steps[index].output
	for i, field := range r.path[1:] {
		at := "steps." + strings.Join(r.path[:i+1], ".")
		switch node := v.(type) {
		case map[string]any:
			next, ok := node[field]
			if !ok {
				return nil, fmt.Errorf("%s: %s has no field %q", r, at, field)
			}
			v = next
		case []any:
			n, err := strconv.Atoi(field)
			if err != nil || n < 0 || n >= len(node) {
				return nil, fmt.Errorf("%s: %s has %d item(s), so no item %s", r, at, len(node), field)
			}
			v = node[n]
		default:
			return nil, fmt.Errorf("%s: %s is %s, not an object or a list", r, at, clipText(stringify(v), 40))
		}
	}
	return v, nil
}

// stringify is a value as text: a string as is, anything else as JSON.
func stringify(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	}
	return string(marshal(v))
}

// expandText fills the templates in s, passing each value through escape.
func (sc *scope) expandText(s string, escape func(string) string) (string, error) {
	t, err := parseTemplate(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, r := range t.refs {
		b.WriteString(t.text[i])
		v, err := sc.value(r)
		if err != nil {
			return "", err
		}
		text := stringify(v)
		if escape != nil {
			text = escape(text)
		}
		b.WriteString(text)
	}
	b.WriteString(t.text[len(t.text)-1])
	return b.String(), nil
}

// urlComponent escapes a value for any part of a URL; a space is %20,
// which a path and a query both read as a space.
func urlComponent(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// expandJSON fills the templates in the strings of a JSON document. A
// string that is one template becomes the value itself; templates within
// other text are text. The document is decoded and encoded again, so a
// value can only ever be a value.
func (sc *scope) expandJSON(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	if err := unmarshalNumbers(raw, &v); err != nil {
		return nil, err
	}
	out, err := sc.expandValue(v)
	if err != nil {
		return nil, err
	}
	return marshal(out), nil
}

func (sc *scope) expandValue(v any) (any, error) {
	switch v := v.(type) {
	case string:
		t, err := parseTemplate(v)
		if err != nil {
			return nil, err
		}
		if t.whole() {
			return sc.value(t.refs[0])
		}
		return sc.expandText(v, nil)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			var err error
			if out[i], err = sc.expandValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			var err error
			if out[k], err = sc.expandValue(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// expandBody is an SQS message or HTTP body: a JSON string's text, or any
// other JSON value encoded. isJSON says which.
func (sc *scope) expandBody(raw json.RawMessage) (body string, isJSON bool, err error) {
	if len(raw) == 0 {
		return "", false, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		body, err = sc.expandText(text, nil)
		return body, false, err
	}
	out, err := sc.expandJSON(raw)
	return string(out), true, err
}

func unmarshalNumbers(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}

// marshal encodes without HTML escaping, so a body reads as written.
func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// sqlStatement is one SQL statement cut into text and the values it binds.
type sqlStatement struct {
	text []string // len(refs)+1 pieces
	refs []ref
}

// scanSQL finds the :name parameters and {{…}} templates in a statement,
// outside string literals, quoted identifiers, comments and dollar quotes,
// and leaves :: casts alone. $1 placeholders are refused: values are named.
func scanSQL(src string) (sqlStatement, error) {
	var st sqlStatement
	var buf strings.Builder
	cut := func(r ref) {
		st.text = append(st.text, buf.String())
		st.refs = append(st.refs, r)
		buf.Reset()
	}
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '\'':
			backslash := i > 0 && (src[i-1] == 'e' || src[i-1] == 'E') && (i < 2 || !identChar(src[i-2]))
			end, err := skipQuoted(src, i, '\'', backslash)
			if err != nil {
				return sqlStatement{}, err
			}
			buf.WriteString(src[i:end])
			i = end
		case c == '"':
			end, err := skipQuoted(src, i, '"', false)
			if err != nil {
				return sqlStatement{}, err
			}
			buf.WriteString(src[i:end])
			i = end
		case c == '-' && i+1 < n && src[i+1] == '-':
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = n - i
			}
			buf.WriteString(src[i : i+end])
			i += end
		case c == '/' && i+1 < n && src[i+1] == '*':
			end, err := skipBlockComment(src, i)
			if err != nil {
				return sqlStatement{}, err
			}
			buf.WriteString(src[i:end])
			i = end
		case c == '$' && (i == 0 || !identChar(src[i-1])):
			if i+1 < n && isDigit(src[i+1]) {
				return sqlStatement{}, errors.New("use :name or {{…}} for values, not $1 placeholders")
			}
			if tag, ok := dollarTag(src[i:]); ok {
				end := strings.Index(src[i+len(tag):], tag)
				if end < 0 {
					return sqlStatement{}, fmt.Errorf("unterminated dollar-quoted string %s", tag)
				}
				end = i + len(tag) + end + len(tag)
				buf.WriteString(src[i:end])
				i = end
				continue
			}
			buf.WriteByte(c)
			i++
		case c == ':' && i+1 < n && src[i+1] == ':':
			buf.WriteString("::")
			i += 2
		case c == ':' && i+1 < n && identStart(src[i+1]):
			j := i + 1
			for j < n && identChar(src[j]) && src[j] != '$' {
				j++
			}
			cut(ref{root: "params", path: []string{src[i+1 : j]}, colon: true})
			i = j
		case c == '{' && i+1 < n && src[i+1] == '{':
			end := strings.Index(src[i:], "}}")
			if end < 0 {
				return sqlStatement{}, errors.New("a {{ without its }}")
			}
			r, err := parseRef(src[i+2 : i+end])
			if err != nil {
				return sqlStatement{}, err
			}
			cut(r)
			i += end + 2
		default:
			buf.WriteByte(c)
			i++
		}
	}
	st.text = append(st.text, buf.String())
	return st, nil
}

// bind writes the statement with $1, $2… in place of its values, and the
// values: every one is sent as a parameter, as text Postgres parses into the
// type the statement needs (NULL for a null).
func (st sqlStatement) bind(sc *scope) (string, []any, error) {
	var b strings.Builder
	args := make([]any, 0, len(st.refs))
	for i, r := range st.refs {
		b.WriteString(st.text[i])
		v, err := sc.value(r)
		if err != nil {
			return "", nil, err
		}
		if v == nil {
			args = append(args, nil)
		} else {
			args = append(args, stringify(v))
		}
		b.WriteString("$" + strconv.Itoa(len(args)))
	}
	b.WriteString(st.text[len(st.text)-1])
	return b.String(), args, nil
}

// skipQuoted returns the end of the quoted text starting at src[i]; a
// doubled quote is one quote, and backslash escapes a character (E'…').
func skipQuoted(src string, i int, quote byte, backslash bool) (int, error) {
	for j := i + 1; j < len(src); j++ {
		switch {
		case backslash && src[j] == '\\':
			j++
		case src[j] == quote:
			if j+1 < len(src) && src[j+1] == quote {
				j++
				continue
			}
			return j + 1, nil
		}
	}
	if quote == '"' {
		return 0, errors.New("unterminated quoted identifier")
	}
	return 0, errors.New("unterminated string literal")
}

// skipBlockComment returns the end of the /* … */ comment at src[i]; they
// nest in Postgres.
func skipBlockComment(src string, i int) (int, error) {
	depth := 0
	for j := i; j+1 < len(src); j++ {
		switch {
		case src[j] == '/' && src[j+1] == '*':
			depth++
			j++
		case src[j] == '*' && src[j+1] == '/':
			depth--
			j++
			if depth == 0 {
				return j + 1, nil
			}
		}
	}
	return 0, errors.New("unterminated /* comment")
}

var dollarTagPattern = regexp.MustCompile(`^\$(?:[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*)?\$`)

func dollarTag(s string) (string, bool) {
	tag := dollarTagPattern.FindString(s)
	return tag, tag != ""
}

func isDigit(c byte) bool    { return c >= '0' && c <= '9' }
func identStart(c byte) bool { return c == '_' || c >= 0x80 || (c|0x20 >= 'a' && c|0x20 <= 'z') }
func identChar(c byte) bool  { return identStart(c) || isDigit(c) || c == '$' }
