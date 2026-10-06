package increase

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// spec.json is cut from Increase's published OpenAPI spec
// (https://increase.com/openapi.json): the request schemas the fake checks
// bodies against, the example object each response starts from, and each
// transaction and pending-transaction source category's example. Starting
// from Increase's own examples keeps every field the SDK types promise.
//
//go:embed spec.json
var specJSON []byte

type spec struct {
	Requests map[string]map[string]any            `json:"requests"`
	Examples map[string]map[string]any            `json:"examples"`
	Sources  map[string]map[string]map[string]any `json:"sources"`
}

var theSpec = func() spec {
	var s spec
	if err := json.Unmarshal(specJSON, &s); err != nil {
		panic(fmt.Sprintf("increase: spec.json: %v", err))
	}
	return s
}()

func deepCopy(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// example is a fresh copy of Increase's example object of a type.
func example(name string) obj {
	ex, ok := theSpec.Examples[name]
	if !ok {
		panic("increase: no example for " + name)
	}
	return obj(deepCopy(ex).(map[string]any))
}

// sourceExample is a category's own source object, for a transaction or a
// pending transaction.
func sourceExample(parent, category string) map[string]any {
	ex, ok := theSpec.Sources[parent][category]
	if !ok {
		panic("increase: no " + parent + " source example for " + category)
	}
	return deepCopy(ex).(map[string]any)
}

// fieldError is one of invalid_parameters_error's errors.
type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

var dateRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// validate checks body against a request schema: the subset of JSON Schema
// Increase's request schemas use (type, properties, required, enum, string
// lengths and patterns, numeric bounds, items, anyOf, date formats).
func validate(schemaName string, body map[string]any) []fieldError {
	schema, ok := theSpec.Requests[schemaName]
	if !ok {
		panic("increase: no request schema " + schemaName)
	}
	var errs []fieldError
	check("", schema, body, &errs)
	sort.Slice(errs, func(i, j int) bool { return errs[i].Field < errs[j].Field })
	return errs
}

func check(field string, schema map[string]any, v any, errs *[]fieldError) {
	add := func(format string, args ...any) {
		name := field
		if name == "" {
			name = "body"
		}
		*errs = append(*errs, fieldError{Field: name, Message: fmt.Sprintf(format, args...)})
	}
	if alts, ok := schema["anyOf"].([]any); ok {
		for _, alt := range alts {
			var sub []fieldError
			check(field, alt.(map[string]any), v, &sub)
			if len(sub) == 0 {
				return
			}
		}
		add("does not match any of the allowed forms")
		return
	}
	if v == nil {
		if t, _ := schema["type"].(string); t == "null" || schema["nullable"] == true {
			return
		}
		add("must not be null")
		return
	}
	switch t, _ := schema["type"].(string); t {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			add("must be an object")
			return
		}
		for _, r := range asList(schema["required"]) {
			if _, present := m[r.(string)]; !present {
				*errs = append(*errs, fieldError{Field: join(field, r.(string)), Message: "is required"})
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for k, pv := range m {
			if ps, ok := props[k].(map[string]any); ok {
				check(join(field, k), ps, pv, errs)
			}
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			add("must be an array")
			return
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range list {
				check(fmt.Sprintf("%s[%d]", field, i), items, item, errs)
			}
		}
	case "string":
		s, ok := v.(string)
		if !ok {
			add("must be a string")
			return
		}
		n := len([]rune(s))
		if min, ok := schema["minLength"].(float64); ok && n < int(min) {
			add("must be at least %d characters", int(min))
		}
		if max, ok := schema["maxLength"].(float64); ok && n > int(max) {
			add("must be at most %d characters", int(max))
		}
		if p, ok := schema["pattern"].(string); ok {
			if re, err := regexp.Compile(p); err == nil && !re.MatchString(s) {
				add("must match %s", p)
			}
		}
		if enum := asList(schema["enum"]); len(enum) > 0 && !slices.Contains(enum, any(s)) {
			add("must be one of %s", joinAny(enum))
		}
		switch schema["format"] {
		case "date":
			if !dateRE.MatchString(s) {
				add("must be a date (YYYY-MM-DD)")
			}
		case "date-time":
			if _, err := time.Parse(time.RFC3339, s); err != nil {
				add("must be an ISO 8601 date-time")
			}
		}
	case "integer", "number":
		n, ok := v.(float64)
		if !ok || (t == "integer" && n != float64(int64(n))) {
			add("must be %s", map[string]string{"integer": "an integer", "number": "a number"}[t])
			return
		}
		if min, ok := schema["minimum"].(float64); ok && n < min {
			add("must be at least %v", min)
		}
		if max, ok := schema["maximum"].(float64); ok && n > max {
			add("must be at most %v", max)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			add("must be a boolean")
		}
	}
}

func asList(v any) []any { l, _ := v.([]any); return l }

func join(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

func joinAny(list []any) string {
	parts := make([]string, len(list))
	for i, v := range list {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, ", ")
}
