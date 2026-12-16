package server

import (
	"testing"
	"time"
)

func TestIdleTimeout(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		minutes *float64
		want    time.Duration
	}{
		{nil, 0}, {f(0), 0}, {f(-1), 0}, {f(10), 10 * time.Minute}, {f(0.5), 30 * time.Second},
	} {
		if got := idleTimeout(c.minutes); got != c.want {
			t.Errorf("idleTimeout(%v) = %v, want %v", c.minutes, got, c.want)
		}
	}
}
