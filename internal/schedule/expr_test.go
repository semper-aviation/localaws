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
		"cron(0 9 * * * *)",   // both day fields set
		"cron(0 9 ? * ? *)",   // neither day field set
		"cron(0 9 * * ?)",     // five fields
		"cron(0 9 ? * 2#1 *)", // # is not supported
		"cron(61 9 * * ? *)",  // out of range
		"rate(0 minutes)",     // non-positive
		"rate(5 fortnights)",  // unknown unit
		"at(2026-10-02T00:00:00)",
	} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) succeeded", expr)
		}
	}
}
