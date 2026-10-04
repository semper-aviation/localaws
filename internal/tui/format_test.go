package tui

import "testing"

func TestMoney(t *testing.T) {
	for _, c := range []struct {
		minor    int64
		currency string
		want     string
	}{
		{123456, "usd", "$1,234.56"},
		{5, "usd", "$0.05"},
		{100000000, "USD", "$1,000,000.00"},
		{-250, "usd", "-$2.50"},
		{999, "eur", "9.99"},
	} {
		if got := money(c.minor, c.currency); got != c.want {
			t.Errorf("money(%d, %s) = %q, want %q", c.minor, c.currency, got, c.want)
		}
	}
}

func TestDuration(t *testing.T) {
	for ms, want := range map[int64]string{0: "0 ms", 999: "999 ms", 1520: "1.5 s", 61_000: "1m01s", 600_000: "10m00s"} {
		if got := duration(ms); got != want {
			t.Errorf("duration(%d) = %q, want %q", ms, got, want)
		}
	}
}

func TestLayoutSharesSpareWidthAmongFlexColumns(t *testing.T) {
	cols := []column{{width: 10}, {width: 10, flex: 1}, {width: 10, flex: 3}}
	got := layout(cols, 10+10+10+2*columnGap+40)
	if got[0] != 10 || got[1] != 20 || got[2] != 40 {
		t.Errorf("widths = %v", got)
	}
}

func TestFitTruncatesAndPads(t *testing.T) {
	if got := fit("payment-update-notifications", 10, false); got != "payment-u…" {
		t.Errorf("truncated = %q", got)
	}
	if got := fit("42", 5, true); got != "   42" {
		t.Errorf("right-aligned = %q", got)
	}
	if got := fit("a\nb", 4, false); got != "a b " {
		t.Errorf("newline = %q", got)
	}
}
