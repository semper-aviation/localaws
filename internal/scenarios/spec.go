// Package scenarios runs the named, parameterised sequences of steps that
// localaws.json's scenarios section defines: the external events that reach
// a project without a webhook (a bank settling a payment, an admin approving
// something), and the rows a flow needs before it can start.
package scenarios

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Set is localaws.json's scenarios section, in the order it is written: an
// object of scenarios by name.
type Set []Scenario

// Scenario is one named sequence of steps.
type Scenario struct {
	Name        string `json:"-"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Params      Params `json:"params"`
	Steps       []Step `json:"steps"`
}

// Params are a scenario's parameters, in the order they are written: an
// object of parameters by name.
type Params []Param

// Param is a value asked for before a run.
type Param struct {
	Name    string   `json:"-"`
	Label   string   `json:"label"`
	Default Scalar   `json:"default"`
	Choices []Choice `json:"choices"`
	// Query returns value[, label] rows offered as further choices.
	Query    string `json:"query"`
	Required bool   `json:"required"`
}

// Choice is a value offered for a parameter: "value", or {"value", "label"}.
type Choice struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// Scalar is a string written as a JSON string, number or boolean.
type Scalar string

// Step is one action. Exactly one of sql, invoke, sqs, webhook, http and wait
// says what it does; the other fields belong to one of those.
type Step struct {
	ID    string `json:"id,omitempty"`
	Title string `json:"title,omitempty"`

	SQL Statements `json:"sql,omitempty"`

	Invoke  string          `json:"invoke,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Async   bool            `json:"async,omitempty"`

	SQS     string `json:"sqs,omitempty"`
	GroupID string `json:"groupId,omitempty"`
	DedupID string `json:"dedupId,omitempty"`

	// Webhook is a request for the webhook sender (POST
	// /_localaws/api/webhooks/send), passed on as written.
	Webhook json.RawMessage `json:"webhook,omitempty"`

	HTTP    string            `json:"http,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`

	// Body is an SQS message or an HTTP body: a string is sent as is, any
	// other JSON value as JSON.
	Body json.RawMessage `json:"body,omitempty"`

	Wait *Wait `json:"wait,omitempty"`
}

// Statements is a step's SQL: one statement, or several run in one
// transaction.
type Statements []string

// Wait pauses for Seconds, or until the Until query returns a row whose
// first column is neither false nor NULL.
type Wait struct {
	Seconds         float64 `json:"seconds,omitempty"`
	Until           string  `json:"until,omitempty"`
	TimeoutSeconds  float64 `json:"timeoutSeconds,omitempty"`
	IntervalSeconds float64 `json:"intervalSeconds,omitempty"`
}

// Step kinds.
const (
	KindSQL     = "sql"
	KindInvoke  = "invoke"
	KindSQS     = "sqs"
	KindWebhook = "webhook"
	KindHTTP    = "http"
	KindWait    = "wait"
)

// Kind is what the step does, "" when it names no kind or several.
func (s Step) Kind() string {
	var kinds []string
	if len(s.SQL) > 0 {
		kinds = append(kinds, KindSQL)
	}
	if s.Invoke != "" {
		kinds = append(kinds, KindInvoke)
	}
	if s.SQS != "" {
		kinds = append(kinds, KindSQS)
	}
	if len(s.Webhook) > 0 {
		kinds = append(kinds, KindWebhook)
	}
	if s.HTTP != "" {
		kinds = append(kinds, KindHTTP)
	}
	if s.Wait != nil {
		kinds = append(kinds, KindWait)
	}
	if len(kinds) != 1 {
		return ""
	}
	return kinds[0]
}

// Summary is a one-line description of the step for lists.
func (s Step) Summary() string {
	if s.Title != "" {
		return s.Title
	}
	switch s.Kind() {
	case KindSQL:
		text := strings.Join(strings.Fields(s.SQL[0]), " ")
		if len(s.SQL) > 1 {
			text += fmt.Sprintf(" (+%d more)", len(s.SQL)-1)
		}
		return "sql " + clipText(text, 80)
	case KindInvoke:
		if s.Async {
			return "invoke " + s.Invoke + " (async)"
		}
		return "invoke " + s.Invoke
	case KindSQS:
		return "sqs → " + s.SQS
	case KindWebhook:
		var req struct {
			Provider string `json:"provider"`
			Event    string `json:"event"`
			Action   string `json:"action"`
		}
		_ = json.Unmarshal(s.Webhook, &req)
		return strings.TrimSpace("webhook " + req.Provider + " " + req.Action + " " + req.Event)
	case KindHTTP:
		return "http " + strings.ToUpper(s.HTTP) + " " + s.URL
	case KindWait:
		if s.Wait.Until != "" {
			return "wait until " + clipText(strings.Join(strings.Fields(s.Wait.Until), " "), 70)
		}
		return "wait " + strconv.FormatFloat(s.Wait.Seconds, 'f', -1, 64) + "s"
	}
	return "?"
}

// Find returns the scenario called name.
func (set Set) Find(name string) (Scenario, bool) {
	for _, s := range set {
		if s.Name == name {
			return s, true
		}
	}
	return Scenario{}, false
}

// Find returns the parameter called name.
func (ps Params) Find(name string) (Param, bool) {
	for _, p := range ps {
		if p.Name == name {
			return p, true
		}
	}
	return Param{}, false
}

// Parse reads one scenario called name, as a scenario file holds it.
func Parse(name string, raw []byte) (Scenario, error) {
	var s Scenario
	if err := decodeStrict(raw, &s); err != nil {
		return Scenario{}, err
	}
	s.Name = name
	return s, nil
}

func (set *Set) UnmarshalJSON(raw []byte) error {
	*set = nil
	return decodeOrdered(raw, func(name string, value json.RawMessage) error {
		var s Scenario
		if err := decodeStrict(value, &s); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		s.Name = name
		*set = append(*set, s)
		return nil
	})
}

func (ps *Params) UnmarshalJSON(raw []byte) error {
	*ps = nil
	return decodeOrdered(raw, func(name string, value json.RawMessage) error {
		var p Param
		if err := decodeStrict(value, &p); err != nil {
			return fmt.Errorf("params.%s: %w", name, err)
		}
		p.Name = name
		*ps = append(*ps, p)
		return nil
	})
}

func (c *Choice) UnmarshalJSON(raw []byte) error {
	var s Scalar
	if err := s.UnmarshalJSON(raw); err == nil {
		*c = Choice{Value: string(s)}
		return nil
	}
	var obj struct {
		Value Scalar `json:"value"`
		Label string `json:"label"`
	}
	if err := decodeStrict(raw, &obj); err != nil {
		return errors.New(`a choice is a value, or {"value": …, "label": …}`)
	}
	*c = Choice{Value: string(obj.Value), Label: obj.Label}
	return nil
}

func (s *Scalar) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	var str string
	if json.Unmarshal(raw, &str) == nil {
		*s = Scalar(str)
		return nil
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		*s = Scalar(strconv.FormatBool(b))
		return nil
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		*s = Scalar(n.String())
		return nil
	}
	return fmt.Errorf("want a string, number or boolean, not %s", clipText(string(raw), 40))
}

func (st *Statements) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*st = Statements{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return errors.New("sql is a statement, or a list of statements run in one transaction")
	}
	*st = many
	return nil
}

func (w *Wait) UnmarshalJSON(raw []byte) error {
	var seconds float64
	if json.Unmarshal(raw, &seconds) == nil {
		*w = Wait{Seconds: seconds}
		return nil
	}
	type plain Wait
	var p plain
	if err := decodeStrict(raw, &p); err != nil {
		return fmt.Errorf("wait: %w", err)
	}
	*w = Wait(p)
	return nil
}

// decodeOrdered calls each for the members of a JSON object, in order.
func decodeOrdered(raw []byte, each func(name string, value json.RawMessage) error) error {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errors.New("want an object of names to definitions")
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		name := tok.(string)
		if seen[name] {
			return fmt.Errorf("%s is defined twice", name)
		}
		seen[name] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if err := each(name, value); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

// decodeStrict is how localaws.json is read: an unknown field is an error.
func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

var (
	scenarioName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	paramName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	stepID       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	httpMethod   = regexp.MustCompile(`^[A-Za-z]+$`)
)

// reservedNames would collide with the API's own paths.
var reservedNames = map[string]bool{"runs": true}

// Validate checks every scenario as localaws.json is loaded, so a mistake is
// reported then rather than halfway through a run.
func (set Set) Validate() error {
	for _, s := range set {
		if err := s.validate(); err != nil {
			return fmt.Errorf("scenarios.%s: %w", s.Name, err)
		}
	}
	return nil
}

// Validate checks one scenario, as Set.Validate does.
func (s Scenario) Validate() error { return s.validate() }

func (s Scenario) validate() error {
	if !scenarioName.MatchString(s.Name) || reservedNames[s.Name] {
		return errors.New("a scenario's name is letters, digits, '_', '.' and '-' (and not \"runs\")")
	}
	for _, p := range s.Params {
		if !paramName.MatchString(p.Name) {
			return fmt.Errorf("params.%s: a parameter's name is letters, digits and '_', not starting with a digit", p.Name)
		}
		if p.Query != "" {
			stmt, err := scanSQL(p.Query)
			if err != nil {
				return fmt.Errorf("params.%s.query: %w", p.Name, err)
			}
			if len(stmt.refs) > 0 {
				return fmt.Errorf("params.%s.query: a choices query cannot use parameters or templates", p.Name)
			}
		}
		if p.Default != "" && len(p.Choices) > 0 && p.Query == "" && !hasChoice(p.Choices, string(p.Default)) {
			return fmt.Errorf("params.%s: the default %q is not one of its choices", p.Name, p.Default)
		}
	}
	if len(s.Steps) == 0 {
		return errors.New("steps: a scenario needs at least one step")
	}
	ids := map[string]int{}
	for i, step := range s.Steps {
		if err := step.validate(s.Params, ids, i); err != nil {
			return fmt.Errorf("steps[%d]: %w", i, err)
		}
		if step.ID != "" {
			ids[step.ID] = i
		}
	}
	return nil
}

func hasChoice(choices []Choice, value string) bool {
	for _, c := range choices {
		if c.Value == value {
			return true
		}
	}
	return false
}

// validate checks one step; earlier maps the ids of the steps before it.
func (s Step) validate(params Params, earlier map[string]int, index int) error {
	if s.ID != "" {
		if !stepID.MatchString(s.ID) {
			return fmt.Errorf("id %q: a step id is letters, digits, '_' and '-', not starting with a digit", s.ID)
		}
		if _, dup := earlier[s.ID]; dup {
			return fmt.Errorf("id %q is used by an earlier step", s.ID)
		}
	}
	kind := s.Kind()
	if kind == "" {
		return errors.New("a step has exactly one of sql, invoke, sqs, webhook, http or wait")
	}
	// Fields that belong to another kind are mistakes, not ignored.
	stray := map[string]bool{
		"payload": len(s.Payload) > 0 && kind != KindInvoke,
		"async":   s.Async && kind != KindInvoke,
		"groupId": s.GroupID != "" && kind != KindSQS,
		"dedupId": s.DedupID != "" && kind != KindSQS,
		"url":     s.URL != "" && kind != KindHTTP,
		"headers": len(s.Headers) > 0 && kind != KindHTTP,
		"body":    len(s.Body) > 0 && kind != KindSQS && kind != KindHTTP,
	}
	for _, field := range []string{"payload", "async", "groupId", "dedupId", "url", "headers", "body"} {
		if stray[field] {
			return fmt.Errorf("%s does not apply to a %s step", field, kind)
		}
	}
	refs := refChecker{params: params, earlier: earlier, index: index}
	switch kind {
	case KindSQL:
		for i, text := range s.SQL {
			if strings.TrimSpace(text) == "" {
				return fmt.Errorf("sql[%d] is empty", i)
			}
			stmt, err := scanSQL(text)
			if err != nil {
				return fmt.Errorf("sql[%d]: %w", i, err)
			}
			if err := refs.check(stmt.refs...); err != nil {
				return fmt.Errorf("sql[%d]: %w", i, err)
			}
		}
	case KindInvoke:
		if err := refs.text(s.Invoke); err != nil {
			return fmt.Errorf("invoke: %w", err)
		}
		if err := refs.json(s.Payload); err != nil {
			return fmt.Errorf("payload: %w", err)
		}
	case KindSQS:
		if len(s.Body) == 0 {
			return errors.New("an sqs step needs a body")
		}
		for field, text := range map[string]string{"sqs": s.SQS, "groupId": s.GroupID, "dedupId": s.DedupID} {
			if err := refs.text(text); err != nil {
				return fmt.Errorf("%s: %w", field, err)
			}
		}
		if err := refs.json(s.Body); err != nil {
			return fmt.Errorf("body: %w", err)
		}
	case KindWebhook:
		var req map[string]json.RawMessage
		if json.Unmarshal(s.Webhook, &req) != nil {
			return errors.New(`webhook is the webhook sender's request: {"provider": …, "event": …, "ref": …, "body": …} or an Events action: {"provider": …, "action": …, "fields": {…}}`)
		}
		var provider string
		if json.Unmarshal(req["provider"], &provider) != nil || provider == "" {
			return errors.New("webhook needs a provider")
		}
		if err := refs.json(s.Webhook); err != nil {
			return fmt.Errorf("webhook: %w", err)
		}
	case KindHTTP:
		if !httpMethod.MatchString(s.HTTP) {
			return fmt.Errorf("http is the method (GET, POST, …), not %q", s.HTTP)
		}
		if s.URL == "" {
			return errors.New("an http step needs a url")
		}
		if err := refs.text(s.URL); err != nil {
			return fmt.Errorf("url: %w", err)
		}
		// A URL fixed in the config is checked now; one built from a
		// template is checked when it is sent.
		if !strings.Contains(s.URL, "{{") {
			if _, err := checkLocalURL(s.URL, "http://127.0.0.1"); err != nil {
				return err
			}
		}
		for name, value := range s.Headers {
			if err := refs.text(value); err != nil {
				return fmt.Errorf("headers.%s: %w", name, err)
			}
		}
		if err := refs.json(s.Body); err != nil {
			return fmt.Errorf("body: %w", err)
		}
	case KindWait:
		w := s.Wait
		switch {
		case w.Seconds < 0 || w.TimeoutSeconds < 0 || w.IntervalSeconds < 0:
			return errors.New("wait: times cannot be negative")
		case (w.Seconds > 0) == (w.Until != ""):
			return errors.New(`wait is a number of seconds, {"seconds": n}, or {"until": "<query>", "timeoutSeconds": n}`)
		case w.Seconds > 0 && (w.TimeoutSeconds > 0 || w.IntervalSeconds > 0):
			return errors.New("wait: timeoutSeconds and intervalSeconds go with until")
		}
		if w.Until != "" {
			stmt, err := scanSQL(w.Until)
			if err != nil {
				return fmt.Errorf("wait.until: %w", err)
			}
			if err := refs.check(stmt.refs...); err != nil {
				return fmt.Errorf("wait.until: %w", err)
			}
		}
	}
	return nil
}

// refChecker checks that templates name a parameter or an earlier step.
type refChecker struct {
	params  Params
	earlier map[string]int
	index   int
}

func (c refChecker) check(refs ...ref) error {
	for _, r := range refs {
		switch r.root {
		case "params":
			if _, ok := c.params.Find(r.path[0]); !ok {
				return fmt.Errorf("%s: the scenario has no parameter %q", r, r.path[0])
			}
		case "steps":
			key := r.path[0]
			if n, err := strconv.Atoi(key); err == nil {
				if n < 0 || n >= c.index {
					return fmt.Errorf("%s: a step can only use the steps before it", r)
				}
			} else if _, ok := c.earlier[key]; !ok {
				return fmt.Errorf("%s: no earlier step has the id %q", r, key)
			}
		}
	}
	return nil
}

func (c refChecker) text(s string) error {
	refs, err := parseTemplates(s)
	if err != nil {
		return err
	}
	return c.check(refs...)
}

func (c refChecker) json(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	var first error
	walkStrings(v, func(s string) {
		if first == nil {
			first = c.text(s)
		}
	})
	return first
}

func walkStrings(v any, f func(string)) {
	switch v := v.(type) {
	case string:
		f(v)
	case []any:
		for _, e := range v {
			walkStrings(e, f)
		}
	case map[string]any:
		for _, e := range v {
			walkStrings(e, f)
		}
	}
}

// checkLocalURL resolves raw (a path is localaws's own) and refuses any
// host but this machine or localaws's own (base's: http://localaws:4566 in
// a Compose stack): a scenario is local by definition.
func checkLocalURL(raw, base string) (*url.URL, error) {
	if strings.HasPrefix(raw, "/") {
		raw = strings.TrimRight(base, "/") + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("url %s: only http and https URLs (or a path on localaws) are allowed", raw)
	}
	if !localHost(u.Hostname(), base) {
		return nil, fmt.Errorf("url %s: refusing a host that is not this machine (localhost, *.localhost, a loopback address or localaws's own host)", raw)
	}
	return u, nil
}

// localHost reports whether host is this machine or base's host.
func localHost(host, base string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if b, err := url.Parse(base); err == nil && b.Hostname() != "" && strings.EqualFold(b.Hostname(), host) {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
