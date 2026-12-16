package opensearch

import (
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode"
)

// query scores a document; 0 means it does not match.
type query interface {
	score(doc map[string]any) float64
}

func parseQuery(raw json.RawMessage) (query, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return matchAll{}, nil
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, fmt.Errorf("[query] malformed: %v", err)
	}
	if len(outer) != 1 {
		return nil, fmt.Errorf("[query] must hold exactly one query, has %d", len(outer))
	}
	for kind, body := range outer {
		switch kind {
		case "match_all":
			return matchAll{}, nil
		case "match_none":
			return matchNone{}, nil
		case "multi_match":
			return parseMultiMatch(body)
		case "match", "match_phrase", "match_phrase_prefix", "match_bool_prefix":
			return parseMatch(kind, body)
		case "query_string", "simple_query_string":
			return parseQueryString(body)
		case "term", "terms":
			return parseTerm(kind, body)
		case "exists":
			var e struct {
				Field string `json:"field"`
			}
			if err := json.Unmarshal(body, &e); err != nil || e.Field == "" {
				return nil, fmt.Errorf("[exists] needs a field")
			}
			return exists{e.Field}, nil
		case "bool":
			return parseBool(body)
		default:
			return nil, fmt.Errorf("localaws does not fake [%s] queries (it has match_all, match, match_phrase, multi_match, query_string, term, terms, exists, bool)", kind)
		}
	}
	return nil, nil
}

type matchAll struct{}

func (matchAll) score(map[string]any) float64 { return 1 }

type matchNone struct{}

func (matchNone) score(map[string]any) float64 { return 0 }

// field is one field a query reads, with its boost and whether it is a
// subfield (name.autocomplete) read from its parent, which matches prefixes.
type field struct {
	name  string
	boost float64
}

func parseField(spec string) field {
	f := field{name: spec, boost: 1}
	if i := strings.LastIndex(spec, "^"); i > 0 {
		if b, err := strconv.ParseFloat(spec[i+1:], 64); err == nil {
			f.name, f.boost = spec[:i], b
		}
	}
	return f
}

// values are a field's values as text, and whether they came from a parent
// field because the document has no such path (a subfield).
func values(doc map[string]any, name string) ([]string, bool) {
	if vs, ok := lookup(doc, name); ok {
		return vs, false
	}
	for i := strings.LastIndex(name, "."); i > 0; i = strings.LastIndex(name, ".") {
		name = name[:i]
		if vs, ok := lookup(doc, name); ok {
			return vs, true
		}
	}
	return nil, false
}

func lookup(doc map[string]any, name string) ([]string, bool) {
	if v, ok := doc[name]; ok {
		return text(v), true
	}
	head, rest, nested := strings.Cut(name, ".")
	if !nested {
		return nil, false
	}
	switch v := doc[head].(type) {
	case map[string]any:
		return lookup(v, rest)
	case []any:
		var out []string
		found := false
		for _, e := range v {
			if m, ok := e.(map[string]any); ok {
				if vs, ok := lookup(m, rest); ok {
					out, found = append(out, vs...), true
				}
			}
		}
		return out, found
	}
	return nil, false
}

func text(v any) []string {
	switch v := v.(type) {
	case nil:
		return nil
	case string:
		return []string{v}
	case float64:
		return []string{strconv.FormatFloat(v, 'f', -1, 64)}
	case bool:
		return []string{strconv.FormatBool(v)}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, text(e)...)
		}
		return out
	}
	return nil
}

// allFields are the fields a query with none named reads: every top-level
// field holding text.
func allFields(doc map[string]any) []field {
	out := make([]field, 0, len(doc))
	for k := range doc {
		out = append(out, field{name: k, boost: 1})
	}
	return out
}

// fuzz is the edit distance a fuzziness allows for a term of this length.
func fuzz(spec string, term string) int {
	n := len([]rune(term))
	switch {
	case spec == "":
		return 0
	case strings.HasPrefix(strings.ToUpper(spec), "AUTO"):
		lo, hi := 3, 6
		if _, bounds, ok := strings.Cut(spec, ":"); ok {
			if a, b, ok := strings.Cut(bounds, ","); ok {
				if x, err := strconv.Atoi(a); err == nil {
					lo = x
				}
				if y, err := strconv.Atoi(b); err == nil {
					hi = y
				}
			}
		}
		switch {
		case n < lo:
			return 0
		case n < hi:
			return 1
		}
		return 2
	}
	d, _ := strconv.Atoi(spec)
	return min(max(d, 0), 2)
}

func fuzzinessString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.Itoa(int(n))
	}
	return ""
}

// termScore is how well one query word matches a field's words.
func termScore(term string, words []string, prefix bool, maxEdits int) float64 {
	best := 0.0
	for _, w := range words {
		switch {
		case w == term:
			return 1
		case prefix && strings.HasPrefix(w, term):
			best = max(best, 0.5)
		case maxEdits > 0 && editDistance(w, term) <= maxEdits:
			best = max(best, 0.7)
		}
	}
	return best
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// textMatch is match and multi_match: query words against fields' words.
type textMatch struct {
	fields    []field
	words     []string
	and       bool
	fuzziness string
	// lastPrefix makes the last word match prefixes (match_bool_prefix,
	// phrase_prefix, bool_prefix).
	lastPrefix bool
	// phrase requires the words in order (match_phrase).
	phrase bool
}

func (m textMatch) fieldScore(doc map[string]any, f field) float64 {
	vs, sub := values(doc, f.name)
	if len(vs) == 0 || len(m.words) == 0 {
		return 0
	}
	if m.phrase {
		want := " " + strings.Join(m.words, " ")
		for _, v := range vs {
			have := " " + strings.Join(tokens(v), " ")
			if strings.Contains(have+" ", want+" ") || (m.lastPrefix && strings.Contains(have, want)) {
				return f.boost
			}
		}
		return 0
	}
	var words []string
	for _, v := range vs {
		words = append(words, tokens(v)...)
	}
	sum := 0.0
	for i, t := range m.words {
		s := termScore(t, words, sub || (m.lastPrefix && i == len(m.words)-1), fuzz(m.fuzziness, t))
		if s == 0 && m.and {
			return 0
		}
		sum += s
	}
	return f.boost * sum / float64(len(m.words))
}

func (m textMatch) score(doc map[string]any) float64 {
	fields := m.fields
	if len(fields) == 0 {
		fields = allFields(doc)
	}
	best := 0.0
	for _, f := range fields {
		best = max(best, m.fieldScore(doc, f))
	}
	return best
}

func parseMultiMatch(body json.RawMessage) (query, error) {
	var mm struct {
		Query     any             `json:"query"`
		Fields    []string        `json:"fields"`
		Operator  string          `json:"operator"`
		Fuzziness json.RawMessage `json:"fuzziness"`
		Type      string          `json:"type"`
	}
	if err := json.Unmarshal(body, &mm); err != nil {
		return nil, fmt.Errorf("[multi_match] malformed: %v", err)
	}
	if mm.Query == nil {
		return nil, fmt.Errorf("[multi_match] requires a query")
	}
	m := textMatch{words: tokens(fmt.Sprint(mm.Query)), and: strings.EqualFold(mm.Operator, "and"), fuzziness: fuzzinessString(mm.Fuzziness)}
	for _, f := range mm.Fields {
		m.fields = append(m.fields, parseField(f))
	}
	switch mm.Type {
	case "phrase":
		m.phrase = true
	case "phrase_prefix":
		m.phrase, m.lastPrefix = true, true
	case "bool_prefix":
		m.lastPrefix = true
	}
	return m, nil
}

func parseMatch(kind string, body json.RawMessage) (query, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(body, &outer); err != nil || len(outer) != 1 {
		return nil, fmt.Errorf("[%s] must name exactly one field", kind)
	}
	for name, raw := range outer {
		var opts struct {
			Query     any             `json:"query"`
			Operator  string          `json:"operator"`
			Fuzziness json.RawMessage `json:"fuzziness"`
		}
		var plain any
		if err := json.Unmarshal(raw, &plain); err != nil {
			return nil, fmt.Errorf("[%s] malformed: %v", kind, err)
		}
		if _, isObj := plain.(map[string]any); isObj {
			_ = json.Unmarshal(raw, &opts)
		} else {
			opts.Query = plain
		}
		if opts.Query == nil {
			return nil, fmt.Errorf("[%s] requires a query", kind)
		}
		return textMatch{
			fields: []field{parseField(name)}, words: tokens(fmt.Sprint(opts.Query)),
			and: strings.EqualFold(opts.Operator, "and"), fuzziness: fuzzinessString(opts.Fuzziness),
			phrase: kind == "match_phrase" || kind == "match_phrase_prefix", lastPrefix: kind == "match_phrase_prefix" || kind == "match_bool_prefix",
		}, nil
	}
	return nil, nil
}

// queryString is query_string's common subset: words, field:word, * and ?
// wildcards, quoted phrases, AND / OR / NOT and +/- prefixes.
type queryString struct {
	fields []field
	terms  []qsTerm
	and    bool
}

type qsTerm struct {
	field    string // field:term, else the query's fields
	raw      string // lowercased, wildcards kept
	words    []string
	wildcard bool
	phrase   bool
	must     bool
	not      bool
}

func parseQueryString(body json.RawMessage) (query, error) {
	var qs struct {
		Query           string   `json:"query"`
		Fields          []string `json:"fields"`
		DefaultField    string   `json:"default_field"`
		DefaultOperator string   `json:"default_operator"`
	}
	if err := json.Unmarshal(body, &qs); err != nil {
		return nil, fmt.Errorf("[query_string] malformed: %v", err)
	}
	q := queryString{and: strings.EqualFold(qs.DefaultOperator, "and")}
	for _, f := range qs.Fields {
		q.fields = append(q.fields, parseField(f))
	}
	if qs.DefaultField != "" && qs.DefaultField != "*" && len(q.fields) == 0 {
		q.fields = []field{parseField(qs.DefaultField)}
	}
	nextMust, nextNot := false, false
	for _, part := range splitQuery(qs.Query) {
		switch part {
		case "AND", "&&":
			if n := len(q.terms); n > 0 {
				q.terms[n-1].must = true
			}
			nextMust = true
			continue
		case "OR", "||":
			continue
		case "NOT", "!":
			nextNot = true
			continue
		}
		t := qsTerm{must: nextMust, not: nextNot}
		nextMust, nextNot = false, false
		switch {
		case strings.HasPrefix(part, "+"):
			t.must, part = true, part[1:]
		case strings.HasPrefix(part, "-"):
			t.not, part = true, part[1:]
		}
		if i := strings.Index(part, ":"); i > 0 && !strings.HasPrefix(part, "\"") {
			t.field, part = part[:i], part[i+1:]
		}
		if strings.HasPrefix(part, "\"") {
			t.phrase, part = true, strings.Trim(part, "\"")
		}
		t.raw = strings.ToLower(part)
		t.wildcard = !t.phrase && strings.ContainsAny(part, "*?")
		t.words = tokens(part)
		if len(t.words) == 0 && !t.wildcard {
			continue
		}
		q.terms = append(q.terms, t)
	}
	return q, nil
}

// splitQuery splits on spaces outside quotes.
func splitQuery(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case unicode.IsSpace(r) && !quoted:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func alnum(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '*' || r == '?' {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// termFieldScore is how well one query_string term matches one field.
func (t qsTerm) fieldScore(doc map[string]any, f field) float64 {
	vs, sub := values(doc, f.name)
	if len(vs) == 0 {
		return 0
	}
	switch {
	case t.wildcard:
		// Wildcards are matched against each word, the whole value, and
		// the value with punctuation dropped, so a phone or id prefix
		// matches however it is written.
		pat := t.raw
		bare := alnum(t.raw)
		for _, v := range vs {
			lv := strings.ToLower(v)
			cands := append(tokens(v), lv, alnum(lv))
			for _, c := range cands {
				if ok, _ := path.Match(pat, c); ok {
					return f.boost
				}
				if ok, _ := path.Match(bare, c); ok && bare != "" {
					return f.boost
				}
			}
		}
		return 0
	case t.phrase:
		return textMatch{fields: []field{f}, words: t.words, phrase: true}.fieldScore(doc, f)
	}
	var words []string
	for _, v := range vs {
		words = append(words, tokens(v)...)
	}
	sum := 0.0
	for _, w := range t.words {
		s := termScore(w, words, sub, 0)
		if s == 0 {
			return 0
		}
		sum += s
	}
	return f.boost * sum / float64(len(t.words))
}

func (q queryString) score(doc map[string]any) float64 {
	total, matched := 0.0, 0
	positive := 0
	for _, t := range q.terms {
		fields := q.fields
		if t.field != "" {
			fields = []field{parseField(t.field)}
		} else if len(fields) == 0 {
			fields = allFields(doc)
		}
		best := 0.0
		for _, f := range fields {
			best = max(best, t.fieldScore(doc, f))
		}
		if t.not {
			if best > 0 {
				return 0
			}
			continue
		}
		positive++
		if best == 0 && (t.must || q.and) {
			return 0
		}
		if best > 0 {
			matched++
			total += best
		}
	}
	if positive == 0 {
		return 1
	}
	if matched == 0 {
		return 0
	}
	return total / float64(positive)
}

// term and terms compare whole values exactly.
type term struct {
	field  string
	values []string
}

func (t term) score(doc map[string]any) float64 {
	vs, _ := values(doc, t.field)
	for _, v := range vs {
		for _, want := range t.values {
			if v == want {
				return 1
			}
		}
	}
	return 0
}

func parseTerm(kind string, body json.RawMessage) (query, error) {
	var outer map[string]any
	if err := json.Unmarshal(body, &outer); err != nil {
		return nil, fmt.Errorf("[%s] malformed: %v", kind, err)
	}
	delete(outer, "boost")
	if len(outer) != 1 {
		return nil, fmt.Errorf("[%s] must name exactly one field", kind)
	}
	for name, v := range outer {
		if m, ok := v.(map[string]any); ok && kind == "term" {
			v = m["value"]
		}
		vals := text(v)
		if len(vals) == 0 {
			return nil, fmt.Errorf("[%s] needs a value for [%s]", kind, name)
		}
		return term{field: name, values: vals}, nil
	}
	return nil, nil
}

type exists struct{ field string }

func (e exists) score(doc map[string]any) float64 {
	if vs, _ := values(doc, e.field); len(vs) > 0 {
		return 1
	}
	return 0
}

type boolQuery struct {
	must, filter, should, mustNot []query
	minShould                     int
}

func (b boolQuery) score(doc map[string]any) float64 {
	total := 0.0
	for _, q := range b.mustNot {
		if q.score(doc) > 0 {
			return 0
		}
	}
	for _, q := range b.filter {
		if q.score(doc) == 0 {
			return 0
		}
	}
	for _, q := range b.must {
		s := q.score(doc)
		if s == 0 {
			return 0
		}
		total += s
	}
	hits := 0
	for _, q := range b.should {
		if s := q.score(doc); s > 0 {
			hits++
			total += s
		}
	}
	if hits < b.minShould {
		return 0
	}
	if total == 0 {
		return 1
	}
	return total
}

func parseClauses(raw json.RawMessage) ([]query, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		list = []json.RawMessage{raw}
	}
	out := make([]query, 0, len(list))
	for _, c := range list {
		q, err := parseQuery(c)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

func parseBool(body json.RawMessage) (query, error) {
	var raw struct {
		Must      json.RawMessage `json:"must"`
		Filter    json.RawMessage `json:"filter"`
		Should    json.RawMessage `json:"should"`
		MustNot   json.RawMessage `json:"must_not"`
		MinShould any             `json:"minimum_should_match"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("[bool] malformed: %v", err)
	}
	var b boolQuery
	var err error
	if b.must, err = parseClauses(raw.Must); err != nil {
		return nil, err
	}
	if b.filter, err = parseClauses(raw.Filter); err != nil {
		return nil, err
	}
	if b.should, err = parseClauses(raw.Should); err != nil {
		return nil, err
	}
	if b.mustNot, err = parseClauses(raw.MustNot); err != nil {
		return nil, err
	}
	switch v := raw.MinShould.(type) {
	case float64:
		b.minShould = int(v)
	case string:
		b.minShould, _ = strconv.Atoi(v)
	case nil:
		if len(b.should) > 0 && len(b.must) == 0 && len(b.filter) == 0 {
			b.minShould = 1
		}
	}
	return b, nil
}
