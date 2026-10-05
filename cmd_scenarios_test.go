package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestScenarioRunFollowsTheRunToItsEnd(t *testing.T) {
	f := newFakeServer(t, map[string]string{
		"POST /_localaws/api/scenarios/ach-status/run": `{"id": "0123456789abcdef", "scenario": "ach-status", "status": "running",
			"steps": [{"index": 0, "kind": "sql", "title": "sql UPDATE payments …", "status": "running"}, {"index": 1, "kind": "invoke", "title": "invoke notify", "status": "pending"}]}`,
		"GET /_localaws/api/scenarios/runs/0123456789abcdef": `{"id": "0123456789abcdef", "scenario": "ach-status", "status": "failed",
			"error": "step 1 (invoke notify): notify failed: TypeError: boom",
			"steps": [{"index": 0, "kind": "sql", "title": "sql UPDATE payments …", "status": "ok", "summary": "1 row returned, 1 row affected", "durationMs": 4,
			           "output": {"rows": [{"id": 7, "amount": 125.50, "status": "settled"}]}},
			          {"index": 1, "kind": "invoke", "title": "invoke notify", "status": "failed", "error": "notify failed: TypeError: boom", "durationMs": 9}],
			"invocations": [{"id": "req-1", "function": "notify-sandbox", "source": "scenario run 01234567 step 1", "status": "error", "step": 1}]}`,
	})
	c := &client{base: f.URL}
	var out bytes.Buffer
	err := c.runScenario("ach-status", map[string]string{"transferId": "ach_1"}, false, false, &out)
	if err == nil || err.Error() != "scenario ach-status failed: step 1 (invoke notify): notify failed: TypeError: boom" {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{
		"[ok]     0  sql UPDATE payments … — 1 row returned, 1 row affected (4 ms)",
		`rows [{"amount":125.50,"id":7,"status":"settled"}]`,
		"[failed] 1  invoke notify (9 ms)\n         notify failed: TypeError: boom",
		"req-1  step 1   error   notify-sandbox",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if n := f.count("GET /_localaws/api/scenarios/runs/0123456789abcdef"); n != 1 {
		t.Errorf("polled %d times, want 1", n)
	}
}

func TestScenarioRunTakesKeyValueParameters(t *testing.T) {
	c := &client{base: stoppedURL(t)}
	if err := c.scenario([]string{"run", "ach-status", "transferId"}); err == nil || !strings.Contains(err.Error(), `parameters are key=value, not "transferId"`) {
		t.Fatalf("err = %v", err)
	}
}
