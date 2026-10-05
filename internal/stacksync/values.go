package stacksync

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// kind is how a column's values are converted.
type kind int

const (
	kindText kind = iota
	kindInteger
	kindNumber
	kindDate
	kindTimestamp
	kindBool
	kindJSON
	kindOther
)

// kindOf classifies a column by its type (format_type without a modifier)
// and pg_type.typcategory.
func kindOf(typeName, category string) kind {
	switch typeName {
	case "smallint", "integer", "bigint":
		return kindInteger
	case "date":
		return kindDate
	case "timestamp without time zone", "timestamp with time zone":
		return kindTimestamp
	case "boolean":
		return kindBool
	case "json", "jsonb":
		return kindJSON
	}
	switch category {
	case "N":
		return kindNumber
	case "S":
		return kindText
	}
	return kindOther
}

// toColumn turns a HubSpot property value into the text Postgres casts to
// the column's type; nil is NULL. HubSpot sends every value as a string and
// clears one with "", which is NULL for anything but text.
func toColumn(k kind, v string) (*string, error) {
	if k == kindText {
		return &v, nil
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	out := v
	switch k {
	case kindInteger:
		if _, err := strconv.ParseInt(v, 10, 64); err == nil {
			break
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f != math.Trunc(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%q is not a whole number", v)
		}
		out = strconv.FormatFloat(f, 'f', -1, 64)
	case kindNumber:
		if f, err := strconv.ParseFloat(v, 64); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%q is not a number", v)
		}
	case kindDate:
		// HubSpot gives a date as YYYY-MM-DD or as midnight UTC in epoch
		// milliseconds; a datetime counts as its UTC date.
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
			out = time.UnixMilli(ms).UTC().Format(time.DateOnly)
		} else if t, ok := parseTime(v); ok {
			out = t.UTC().Format(time.DateOnly)
		} else {
			return nil, fmt.Errorf("%q is not a date", v)
		}
	case kindTimestamp:
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
			out = time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
		} else if t, ok := parseTime(v); ok {
			out = t.UTC().Format(time.RFC3339Nano)
		} else {
			return nil, fmt.Errorf("%q is not a date and time", v)
		}
	case kindBool:
		switch strings.ToLower(v) {
		case "true":
			out = "true"
		case "false":
			out = "false"
		default:
			return nil, fmt.Errorf("%q is not true or false", v)
		}
	case kindJSON:
		if !json.Valid([]byte(v)) {
			raw, _ := json.Marshal(v)
			out = string(raw)
		}
	}
	return &out, nil
}

// parseTime reads the forms HubSpot and row_to_json write dates and times
// in. A time without a zone is UTC.
func parseTime(v string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", time.DateOnly} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// toProperty turns a value from row_to_json into HubSpot's string form:
// numbers as Postgres wrote them, dates YYYY-MM-DD, booleans true/false.
func toProperty(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	default:
		raw, _ := json.Marshal(t)
		return string(raw)
	}
}

// decodeRow reads a change-log new_val (or a row_to_json) keeping numbers
// exact.
func decodeRow(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var row map[string]any
	if err := dec.Decode(&row); err != nil {
		return nil, err
	}
	return row, nil
}
