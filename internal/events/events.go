// Package events is the slice of EventBridge localaws needs: rules with an
// event pattern or a schedule, delivering to a Lambda function or SQS queue.
package events

import (
	"context"
	"encoding/json"
	"fmt"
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

// Rule is a pattern rule or a schedule rule.
type Rule struct {
	Name     string
	Pattern  map[string]any
	Schedule schedule.Expression
	Enabled  bool
	Targets  []Target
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
		logx.Printf("eventbridge", "%s %s matched rule %s", event["source"], event["detail-type"], rule.Name)
		b.deliver(rule, body, "eventbridge rule "+rule.Name)
	}
}

func (b *Bus) deliver(rule *Rule, event []byte, source string) {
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
			if _, err := b.Engine.Send(target.Queue, sqs.SendInput{Body: string(payload)}); err != nil {
				logx.Errorf("eventbridge", "rule %s -> %s: %v", rule.Name, target.Queue, err)
			}
		}
	}
}

// ScheduledEvent is what EventBridge sends a scheduled rule's targets.
func (b *Bus) ScheduledEvent(rule string, at time.Time) []byte {
	event, _ := json.Marshal(map[string]any{
		"version":     "0",
		"id":          sqs.NewID(),
		"detail-type": "Scheduled Event",
		"source":      "aws.events",
		"account":     b.Account,
		"time":        at.UTC().Format(time.RFC3339),
		"region":      b.Region,
		"resources":   []string{fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", b.Region, b.Account, rule)},
		"detail":      map[string]any{},
	})
	return event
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
	for {
		next := rule.Schedule.Next(time.Now())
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
		logx.Printf("schedule", "%s fired (%s)", rule.Name, rule.Schedule)
		b.deliver(rule, b.ScheduledEvent(rule.Name, next), "schedule "+rule.Schedule.String())
	}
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

// Matches applies an EventBridge event pattern to an event.
func Matches(pattern map[string]any, event map[string]any) bool {
	for key, want := range pattern {
		value, present := event[key]
		switch w := want.(type) {
		case map[string]any:
			nested, ok := value.(map[string]any)
			if !present || !ok || !Matches(w, nested) {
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

func matchesAny(options []any, value any, present bool) bool {
	values := []any{value}
	if list, ok := value.([]any); ok {
		values = list
	}
	for _, option := range options {
		if rule, ok := option.(map[string]any); ok {
			if exists, ok := rule["exists"].(bool); ok {
				if exists == present {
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

func matchOne(option, value any) bool {
	rule, isRule := option.(map[string]any)
	if !isRule {
		return equal(option, value)
	}
	s, isString := value.(string)
	if prefix, ok := rule["prefix"]; ok {
		if p, ok := prefix.(string); ok {
			return isString && strings.HasPrefix(s, p)
		}
		if m, ok := prefix.(map[string]any); ok {
			p, _ := m["equals-ignore-case"].(string)
			return isString && strings.HasPrefix(strings.ToLower(s), strings.ToLower(p))
		}
	}
	if suffix, ok := rule["suffix"].(string); ok {
		return isString && strings.HasSuffix(s, suffix)
	}
	if v, ok := rule["equals-ignore-case"].(string); ok {
		return isString && strings.EqualFold(s, v)
	}
	if pattern, ok := rule["wildcard"].(string); ok {
		return isString && wildcard(pattern, s)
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
		n, ok := value.(float64)
		if !ok {
			return false
		}
		for i := 0; i+1 < len(numeric); i += 2 {
			op, _ := numeric[i].(string)
			bound, _ := numeric[i+1].(float64)
			if !compare(op, n, bound) {
				return false
			}
		}
		return true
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
	return fmt.Sprint(a) == fmt.Sprint(b) && fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b)
}

func wildcard(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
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
