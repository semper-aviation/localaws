package schedule

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	from := time.Date(2026, 10, 2, 7, 20, 30, 0, time.UTC) // a Friday
	cases := []struct {
		expr string
		want time.Time
	}{
		{"rate(1 minute)", from.Add(time.Minute)},
		{"rate(2 hours)", from.Add(2 * time.Hour)},
		{"cron(15 7 * * ? *)", time.Date(2026, 10, 3, 7, 15, 0, 0, time.UTC)},
		{"cron(0/15 * * * ? *)", time.Date(2026, 10, 2, 7, 30, 0, 0, time.UTC)},
		{"cron(0 6 * * ? *)", time.Date(2026, 10, 3, 6, 0, 0, 0, time.UTC)},
		{"cron(0 9 ? * MON-FRI *)", time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)},
		{"cron(0 9 ? * 2 *)", time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)}, // 2 = Monday
		{"cron(30 0 L * ? *)", time.Date(2026, 10, 31, 0, 30, 0, 0, time.UTC)},
		{"cron(0 12 1 JAN ? 2027)", time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)},
		{"cron(5,35 10-11 * * ? *)", time.Date(2026, 10, 2, 10, 5, 0, 0, time.UTC)},
		{"cron(0/30 20-2 ? * MON-FRI *)", time.Date(2026, 10, 2, 20, 0, 0, 0, time.UTC)},  // a range that wraps
		{"cron(15 10 ? * 6L 2026-2027)", time.Date(2026, 10, 30, 10, 15, 0, 0, time.UTC)}, // last Friday
		{"cron(0 12 ? * 3#2 *)", time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)},          // second Tuesday
		{"cron(0 12 ? * L *)", time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)},             // Saturday
		{"cron(0 12 3W * ? *)", time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)},            // Oct 3 is a Saturday
		{"cron(0 12 1W * ? *)", time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)},            // Nov 1 is a Sunday
		{"cron(0 12 31W * ? *)", time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)},          // Oct 31 is a Saturday
		{"cron(1/10 * * * ? *)", time.Date(2026, 10, 2, 7, 21, 0, 0, time.UTC)},
		{"cron(0/1 * * * ? *)", time.Date(2026, 10, 2, 7, 21, 0, 0, time.UTC)},  // every minute, not hourly
		{"cron(0 12 1/1 * ? *)", time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}, // every day, not monthly
		{"cron(0 22/1 * * ? *)", time.Date(2026, 10, 2, 22, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		t.Run(c.expr, func(t *testing.T) {
			expr, err := Parse(c.expr)
			if err != nil {
				t.Fatal(err)
			}
			if got := expr.Next(from); !got.Equal(c.want) {
				t.Fatalf("Next = %s, want %s", got, c.want)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	for _, expr := range []string{
		"cron(0 9 * * * *)",       // both day fields set
		"cron(0 9 ? * ? *)",       // neither day field set
		"cron(0 9 L * * *)",       // L still needs ? in day-of-week
		"cron(0 9 * * ?)",         // five fields
		"cron(0 9 ? * 3#1,6#3 *)", // # allows one expression only
		"cron(0 9 ? * 2#6 *)",     // no sixth Monday
		"cron(0 9 ? * MON/2 *)",   // day-of-week takes no /
		"cron(0 9 ? * 2W *)",      // W is for day-of-month
		"cron(0 9 1L * ? *)",      // nL is for day-of-week
		"cron(0 9 1#2 * ? *)",     // # is for day-of-week
		"cron(0 ? * * ? *)",       // ? is for the day fields
		"cron(61 9 * * ? *)",      // out of range
		"cron(0 9 * * ? 1969)",    // years start at 1970
		"rate(0 minutes)",         // non-positive
		"rate(5 fortnights)",      // unknown unit
		"rate(1 hours)",           // 1 takes the singular
		"rate(5 minute)",          // more than 1 takes the plural
		"at(2026-10-02T00:00:00)",
	} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded", expr)
		}
	}
}
