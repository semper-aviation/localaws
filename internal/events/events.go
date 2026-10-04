// Package events is the slice of EventBridge localaws needs: rules with an
// event pattern or a schedule, delivering to a Lambda function or SQS queue.
package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/schedule"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Target is a rule target; exactly one of Function and Queue is set.
type Target struct {
	Function string
	Queue    string
	Input    *string
}

// Rule is a pattern rule, a schedule rule, or both.
type Rule struct {
	Name     string
	Pattern  map[string]any
	Schedule schedule.Expression
	// Enabled turns the schedule on; a pattern always routes. A rule with no
	// schedule is reported enabled.
	Enabled bool
	Targets []Target
}

// Bus routes events and fires schedules.
type Bus struct {
	Engine  *sqs.Engine
	Lambda  *lambda.Manager
	Region  string
	Account string

	mu    sync.Mutex
	rules []*Rule
	next  map[string]time.Time
}

// Add registers a rule.
func (b *Bus) Add(r *Rule) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rules = append(b.rules, r)
}

// Rules returns the registered rules.
func (b *Bus) Rules() []*Rule {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*Rule(nil), b.rules...)
}

// NextRun reports when a schedule rule fires next (zero if it is off).
func (b *Bus) NextRun(name string) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.next[name]
}

// Put delivers an event to every rule whose pattern matches it.
func (b *Bus) Put(event map[string]any) {
	for _, rule := range b.Rules() {
		if rule.Pattern == nil || !Matches(rule.Pattern, event) {
			continue
		}
		body, _ := json.Marshal(event)
		id, _ := event["id"].(string)
		if id == "" {
			id = sqs.NewID()
		}
		logx.Printf("eventbridge", "%s %s matched rule %s", event["source"], event["detail-type"], rule.Name)
		b.deliver(rule, body, id, "eventbridge rule "+rule.Name)
	}
}

func (b *Bus) deliver(rule *Rule, event []byte, eventID, source string) {
	for _, target := range rule.Targets {
		payload := event
		if target.Input != nil {
			payload = []byte(*target.Input)
		}
		switch {
		case target.Function != "":
			if err := b.Lambda.InvokeAsync(target.Function, payload, source, nil); err != nil {
				logx.Errorf("eventbridge", "rule %s: %v", rule.Name, err)
			}
		case target.Queue != "":
			in := sqs.SendInput{Body: string(payload)}
			// A FIFO queue needs a message group (the target's SqsParameters,
			// which the manifest doesn't carry, so the rule name) and a
			// deduplication id: the event's id, so each event arrives once.
			if cfg, ok := b.Engine.Config(target.Queue); ok && cfg.Fifo {
				in.GroupID, in.DeduplicationID = rule.Name, eventID
			}
			if _, err := b.Engine.Send(target.Queue, in); err != nil {
				logx.Errorf("eventbridge", "rule %s -> %s: %v", rule.Name, target.Queue, err)
			}
		}
	}
}

// ScheduledEvent is what EventBridge sends a scheduled rule's targets.
func (b *Bus) ScheduledEvent(rule string, at time.Time) []byte {
	_, event := b.scheduledEvent(rule, at)
	return event
}

func (b *Bus) scheduledEvent(rule string, at time.Time) (string, []byte) {
	id := sqs.NewID()
	event, _ := json.Marshal(map[string]any{
		"version":     "0",
		"id":          id,
		"detail-type": "Scheduled Event",
		"source":      "aws.events",
		"account":     b.Account,
		"time":        at.UTC().Format(time.RFC3339),
		"region":      b.Region,
		"resources":   []string{fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", b.Region, b.Account, rule)},
		"detail":      map[string]any{},
	})
	return id, event
}

// RunSchedules fires enabled schedule rules until ctx is done.
func (b *Bus) RunSchedules(ctx context.Context) {
	for _, rule := range b.Rules() {
		if rule.Schedule == nil || !rule.Enabled {
			continue
		}
		go b.runSchedule(ctx, rule)
	}
}

func (b *Bus) runSchedule(ctx context.Context, rule *Rule) {
	var fired time.Time
	for {
		next := nextSlot(rule.Schedule, time.Now(), fired)
		b.mu.Lock()
		if b.next == nil {
			b.next = map[string]time.Time{}
		}
		b.next[rule.Name] = next
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		fired = next
		logx.Printf("schedule", "%s fired (%s)", rule.Name, rule.Schedule)
		id, event := b.scheduledEvent(rule.Name, next)
		b.deliver(rule, event, id, "schedule "+rule.Schedule.String())
	}
}

// nextSlot is the schedule's next slot after now, and after the slot last
// fired: a timer can wake a little before the wall clock reaches its slot,
// and Next(now) would then return that slot again.
func nextSlot(expr schedule.Expression, now, fired time.Time) time.Time {
	if fired.After(now) {
		now = fired
	}
	return expr.Next(now)
}

// RunNow fires the schedule rules that target function, synchronously, and
// returns the invocation results.
func (b *Bus) RunNow(ctx context.Context, function string) ([]*lambda.Result, error) {
	resolved, ok := b.Lambda.Resolve(function)
	if !ok {
		return nil, fmt.Errorf("unknown function %s", function)
	}
	var results []*lambda.Result
	for _, rule := range b.Rules() {
		if rule.Schedule == nil {
			continue
		}
		for _, target := range rule.Targets {
			if target.Function != resolved {
				continue
			}
			payload := b.ScheduledEvent(rule.Name, time.Now())
			if target.Input != nil {
				payload = []byte(*target.Input)
			}
			res, err := b.Lambda.Invoke(ctx, resolved, payload, "schedule "+rule.Schedule.String()+" (run now)")
			if err != nil {
				return results, err
			}
			results = append(results, res)
		}
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("no schedule rule targets %s", resolved)
	}
	return results, nil
}

// Matches applies an EventBridge event pattern to an event, with the
// comparison operators EventBridge documents
// (https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-create-pattern-operators.html).
func Matches(pattern map[string]any, event map[string]any) bool {
	for key, want := range pattern {
		if key == "$or" {
			alternatives, _ := want.([]any)
			if !matchesOneOf(alternatives, event) {
				return false
			}
			continue
		}
		value, present := event[key]
		switch w := want.(type) {
		case map[string]any:
			// EventBridge matches leaf paths: under a missing (or non-object)
			// node no field exists, so only {"exists": false} can hold there.
			nested, ok := value.(map[string]any)
			if !ok {
				nested = map[string]any{}
			}
			if !Matches(w, nested) {
				return false
			}
		case []any:
			if !matchesAny(w, value, present) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func matchesOneOf(alternatives []any, event map[string]any) bool {
	for _, alternative := range alternatives {
		if p, ok := alternative.(map[string]any); ok && Matches(p, event) {
			return true
		}
	}
	return false
}

func matchesAny(options []any, value any, present bool) bool {
	values := []any{value}
	if list, ok := value.([]any); ok {
		values = list
	}
	for _, option := range options {
		if rule, ok := option.(map[string]any); ok {
			if exists, ok := rule["exists"].(bool); ok {
				// exists only sees leaf nodes; an object is not one.
				_, isObject := value.(map[string]any)
				if exists == (present && !isObject) {
					return true
				}
				continue
			}
		}
		if !present {
			continue
		}
		for _, v := range values {
			if matchOne(option, v) {
				return true
			}
		}
	}
	return false
}

var stringOps = []string{"prefix", "suffix", "equals-ignore-case", "wildcard"}

func matchOne(option, value any) bool {
	rule, isRule := option.(map[string]any)
	if !isRule {
		return equal(option, value)
	}
	if but, ok := rule["anything-but"]; ok {
		switch b := but.(type) {
		case []any:
			for _, x := range b {
				if equal(x, value) {
					return false
				}
			}
			return true
		case map[string]any:
			return !matchOne(b, value)
		default:
			return !equal(b, value)
		}
	}
	if numeric, ok := rule["numeric"].([]any); ok {
		n, ok := number(value)
		if !ok {
			return false
		}
		for i := 0; i+1 < len(numeric); i += 2 {
			op, _ := numeric[i].(string)
			bound, ok := number(numeric[i+1])
			if !ok || !compare(op, n, bound) {
				return false
			}
		}
		return true
	}
	if cidr, ok := rule["cidr"].(string); ok {
		s, _ := value.(string)
		_, network, err := net.ParseCIDR(cidr)
		ip := net.ParseIP(s)
		return err == nil && ip != nil && network.Contains(ip)
	}
	s, isString := value.(string)
	for _, op := range stringOps {
		if operand, ok := rule[op]; ok {
			return isString && stringOp(op, operand, s)
		}
	}
	return false
}

// stringOp applies a string operator. Its operand is a string, a list of
// strings (as anything-but takes them), or, for prefix and suffix,
// {"equals-ignore-case": string}.
func stringOp(op string, operand any, s string) bool {
	switch o := operand.(type) {
	case []any:
		for _, x := range o {
			if stringOp(op, x, s) {
				return true
			}
		}
	case map[string]any:
		v, ok := o["equals-ignore-case"].(string)
		switch {
		case ok && op == "prefix":
			return strings.HasPrefix(strings.ToLower(s), strings.ToLower(v))
		case ok && op == "suffix":
			return strings.HasSuffix(strings.ToLower(s), strings.ToLower(v))
		}
	case string:
		switch op {
		case "prefix":
			return strings.HasPrefix(s, o)
		case "suffix":
			return strings.HasSuffix(s, o)
		case "equals-ignore-case":
			return strings.EqualFold(s, o)
		case "wildcard":
			return wildcard(o, s)
		}
	}
	return false
}

func compare(op string, n, bound float64) bool {
	switch op {
	case "=":
		return n == bound
	case "<":
		return n < bound
	case "<=":
		return n <= bound
	case ">":
		return n > bound
	case ">=":
		return n >= bound
	}
	return false
}

func equal(a, b any) bool {
	// A pattern's numbers decode as float64, while an event built in Go (S3's
	// object size) may carry an int64.
	if x, ok := number(a); ok {
		y, ok := number(b)
		return ok && x == y
	}
	return fmt.Sprint(a) == fmt.Sprint(b) && fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b)
}

// number reads any Go or JSON number as the float64 EventBridge compares
// numbers as.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// wildcard matches s against pattern, where * stands for any run of
// characters and \* and \\ for a literal * and \.
func wildcard(pattern, s string) bool {
	var parts []string
	var part strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern) && (pattern[i+1] == '*' || pattern[i+1] == '\\'):
			part.WriteByte(pattern[i+1])
			i++
		case c == '*':
			parts = append(parts, part.String())
			part.Reset()
		default:
			part.WriteByte(c)
		}
	}
	parts = append(parts, part.String())
	if len(parts) == 1 {
		return parts[0] == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}
