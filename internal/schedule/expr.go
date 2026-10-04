// Package schedule parses EventBridge schedule expressions and fires rules.
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Expression is a parsed rate(...) or cron(...) expression. Times are UTC,
// as in EventBridge.
type Expression interface {
	Next(after time.Time) time.Time
	String() string
}

type rate struct {
	every time.Duration
	raw   string
}

func (r rate) Next(after time.Time) time.Time { return after.Add(r.every) }
func (r rate) String() string                 { return r.raw }

type cron struct {
	minutes, hours, months [61]bool
	dom                    [32]bool
	dow                    [8]bool // 1=SUN .. 7=SAT
	years                  map[int]bool
	domAny, dowAny         bool
	lastDay                bool
	raw                    string
}

// Parse parses rate(N unit) or the six-field cron(min hour dom month dow year).
func Parse(expr string) (Expression, error) {
	expr = strings.TrimSpace(expr)
	switch {
	case strings.HasPrefix(expr, "rate(") && strings.HasSuffix(expr, ")"):
		return parseRate(expr)
	case strings.HasPrefix(expr, "cron(") && strings.HasSuffix(expr, ")"):
		return parseCron(expr)
	}
	return nil, fmt.Errorf("unsupported schedule expression %q", expr)
}

func parseRate(expr string) (Expression, error) {
	fields := strings.Fields(expr[len("rate(") : len(expr)-1])
	if len(fields) != 2 {
		return nil, fmt.Errorf("bad rate expression %q", expr)
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("bad rate value in %q", expr)
	}
	var unit time.Duration
	switch strings.TrimSuffix(fields[1], "s") {
	case "minute":
		unit = time.Minute
	case "hour":
		unit = time.Hour
	case "day":
		unit = 24 * time.Hour
	default:
		return nil, fmt.Errorf("bad rate unit in %q", expr)
	}
	return rate{every: time.Duration(n) * unit, raw: expr}, nil
}

var monthNames = map[string]int{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6, "JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12}
var dayNames = map[string]int{"SUN": 1, "MON": 2, "TUE": 3, "WED": 4, "THU": 5, "FRI": 6, "SAT": 7}

func parseCron(expr string) (Expression, error) {
	fields := strings.Fields(expr[len("cron(") : len(expr)-1])
	if len(fields) != 6 {
		return nil, fmt.Errorf("cron expressions have six fields (minute hour day-of-month month day-of-week year): %q", expr)
	}
	c := &cron{raw: expr, years: map[int]bool{}}
	if err := fill(c.minutes[:], fields[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("%q minutes: %w", expr, err)
	}
	if err := fill(c.hours[:], fields[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("%q hours: %w", expr, err)
	}
	switch fields[2] {
	case "?":
		c.domAny = true
	case "L":
		c.lastDay = true
	default:
		if err := fill(c.dom[:], fields[2], 1, 31, nil); err != nil {
			return nil, fmt.Errorf("%q day-of-month: %w", expr, err)
		}
	}
	if err := fill(c.months[:], fields[3], 1, 12, monthNames); err != nil {
		return nil, fmt.Errorf("%q month: %w", expr, err)
	}
	if fields[4] == "?" {
		c.dowAny = true
	} else if err := fill(c.dow[:], fields[4], 1, 7, dayNames); err != nil {
		return nil, fmt.Errorf("%q day-of-week: %w", expr, err)
	}
	if c.domAny == c.dowAny && !c.lastDay {
		return nil, fmt.Errorf("%q: exactly one of day-of-month and day-of-week must be ?", expr)
	}
	years := make([]bool, 2200)
	if err := fill(years, fields[5], 1970, 2199, nil); err != nil {
		return nil, fmt.Errorf("%q year: %w", expr, err)
	}
	for y, ok := range years {
		if ok {
			c.years[y] = true
		}
	}
	return c, nil
}

func fill(set []bool, field string, lo, hi int, names map[string]int) error {
	for _, part := range strings.Split(field, ",") {
		step := 1
		if base, s, ok := strings.Cut(part, "/"); ok {
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				return fmt.Errorf("bad step %q", part)
			}
			step, part = n, base
		}
		from, to := lo, hi
		switch {
		case part == "*":
		case strings.Contains(part, "-"):
			a, b, _ := strings.Cut(part, "-")
			var err error
			if from, err = value(a, names); err != nil {
				return err
			}
			if to, err = value(b, names); err != nil {
				return err
			}
		default:
			v, err := value(part, names)
			if err != nil {
				return err
			}
			from = v
			if step == 1 {
				to = v
			}
		}
		if from < lo || to > hi || from > to {
			return fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := from; v <= to; v += step {
			set[v] = true
		}
	}
	return nil
}

func value(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToUpper(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("unsupported token %q (localaws handles * ? , - / and L)", s)
	}
	return v, nil
}

func (c *cron) String() string { return c.raw }

// Next returns the first matching minute strictly after `after`.
func (c *cron) Next(after time.Time) time.Time {
	t := after.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.years[t.Year()] {
			t = time.Date(t.Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !c.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return limit
}

func (c *cron) dayMatches(t time.Time) bool {
	if c.lastDay {
		return t.AddDate(0, 0, 1).Month() != t.Month()
	}
	if c.domAny {
		return c.dow[int(t.Weekday())+1]
	}
	return c.dom[t.Day()]
}
