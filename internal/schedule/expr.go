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
	lastDay                bool // day-of-month L
	nearestWeekday         int  // day-of-month nW
	lastWeekday            int  // day-of-week nL: the month's last such day
	nthWeekday, nth        int  // day-of-week d#n: the month's nth such day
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
	unitName := fields[1]
	// EventBridge wants "1 hour" and "5 hours": rate(1 hours) and rate(5 hour)
	// are invalid.
	if plural := strings.HasSuffix(unitName, "s"); plural != (n > 1) {
		return nil, fmt.Errorf("%q: the unit must be singular for 1 and plural otherwise", expr)
	}
	var unit time.Duration
	switch strings.TrimSuffix(unitName, "s") {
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

// parseCron follows the wildcards EventBridge allows per field
// (https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-scheduled-rule-pattern.html):
// , - * / everywhere but day-of-week, which takes , - * ? L # instead, and
// day-of-month, which also takes ? L W.
func parseCron(expr string) (Expression, error) {
	fields := strings.Fields(expr[len("cron(") : len(expr)-1])
	if len(fields) != 6 {
		return nil, fmt.Errorf("cron expressions have six fields (minute hour day-of-month month day-of-week year): %q", expr)
	}
	c := &cron{raw: expr, years: map[int]bool{}}
	if err := fill(c.minutes[:], fields[0], 0, 59, nil, true); err != nil {
		return nil, fmt.Errorf("%q minutes: %w", expr, err)
	}
	if err := fill(c.hours[:], fields[1], 0, 23, nil, true); err != nil {
		return nil, fmt.Errorf("%q hours: %w", expr, err)
	}
	if err := c.parseDayOfMonth(fields[2]); err != nil {
		return nil, fmt.Errorf("%q day-of-month: %w", expr, err)
	}
	if err := fill(c.months[:], fields[3], 1, 12, monthNames, true); err != nil {
		return nil, fmt.Errorf("%q month: %w", expr, err)
	}
	if err := c.parseDayOfWeek(fields[4]); err != nil {
		return nil, fmt.Errorf("%q day-of-week: %w", expr, err)
	}
	if c.domAny == c.dowAny {
		return nil, fmt.Errorf("%q: exactly one of day-of-month and day-of-week must be ?", expr)
	}
	years := make([]bool, 2200)
	if err := fill(years, fields[5], 1970, 2199, nil, true); err != nil {
		return nil, fmt.Errorf("%q year: %w", expr, err)
	}
	for y, ok := range years {
		if ok {
			c.years[y] = true
		}
	}
	return c, nil
}

func (c *cron) parseDayOfMonth(field string) error {
	switch {
	case field == "?":
		c.domAny = true
	case field == "L":
		c.lastDay = true
	case strings.HasSuffix(field, "W"):
		n, err := strconv.Atoi(strings.TrimSuffix(field, "W"))
		if err != nil || n < 1 || n > 31 {
			return fmt.Errorf("bad W value %q", field)
		}
		c.nearestWeekday = n
	default:
		return fill(c.dom[:], field, 1, 31, nil, true)
	}
	return nil
}

func (c *cron) parseDayOfWeek(field string) error {
	switch {
	case field == "?":
		c.dowAny = true
	case field == "L":
		c.dow[7] = true // the last day of the week, every week
	case len(field) > 1 && strings.HasSuffix(field, "L"):
		day, err := value(strings.TrimSuffix(field, "L"), dayNames)
		if err != nil || day < 1 || day > 7 {
			return fmt.Errorf("bad L value %q", field)
		}
		c.lastWeekday = day
	case strings.Contains(field, "#"):
		// Only one expression may use #: "3#1,6#3" is invalid.
		d, n, _ := strings.Cut(field, "#")
		day, err := value(d, dayNames)
		nth, nerr := strconv.Atoi(n)
		if err != nil || nerr != nil || day < 1 || day > 7 || nth < 1 || nth > 5 {
			return fmt.Errorf("bad # value %q", field)
		}
		c.nthWeekday, c.nth = day, nth
	default:
		return fill(c.dow[:], field, 1, 7, dayNames, false)
	}
	return nil
}

func fill(set []bool, field string, lo, hi int, names map[string]int, steps bool) error {
	for _, part := range strings.Split(field, ",") {
		step, stepped := 1, false
		if base, s, ok := strings.Cut(part, "/"); ok {
			n, err := strconv.Atoi(s)
			if !steps || err != nil || n <= 0 {
				return fmt.Errorf("bad step %q", part)
			}
			step, stepped, part = n, true, base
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
			// N/step runs from N to the field's end; a bare N is just N.
			from = v
			if !stepped {
				to = v
			}
		}
		if from < lo || from > hi || to < lo || to > hi {
			return fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		var seq []int
		if from <= to {
			for v := from; v <= to; v++ {
				seq = append(seq, v)
			}
		} else { // a range may wrap: hours 20-2 run from 20:00 to 02:59
			for v := from; v <= hi; v++ {
				seq = append(seq, v)
			}
			for v := lo; v <= to; v++ {
				seq = append(seq, v)
			}
		}
		for i := 0; i < len(seq); i += step {
			set[seq[i]] = true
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
		return 0, fmt.Errorf("unsupported token %q (EventBridge allows , - * ? / L W and #)", s)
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
	last := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	weekday := int(t.Weekday()) + 1
	switch {
	case c.lastDay:
		return t.Day() == last
	case c.nearestWeekday > 0:
		return t.Day() == nearestWeekday(t, c.nearestWeekday, last)
	case !c.domAny:
		return c.dom[t.Day()]
	case c.lastWeekday > 0:
		return weekday == c.lastWeekday && t.Day()+7 > last
	case c.nth > 0:
		return weekday == c.nthWeekday && (t.Day()-1)/7+1 == c.nth
	}
	return c.dow[weekday]
}

// nearestWeekday is the weekday closest to day n of t's month, staying in
// the month; 0 when the month has no day n.
func nearestWeekday(t time.Time, n, last int) int {
	if n > last {
		return 0
	}
	switch time.Date(t.Year(), t.Month(), n, 0, 0, 0, 0, time.UTC).Weekday() {
	case time.Saturday:
		if n == 1 {
			return 3 // the Monday after
		}
		return n - 1
	case time.Sunday:
		if n == last {
			return n - 2 // the Friday before
		}
		return n + 1
	}
	return n
}
