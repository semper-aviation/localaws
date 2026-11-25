package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
)

// Code that reads Frankfurter's base URL from its environment, and code that
// calls api.frankfurter.dev itself, reach the same fake: the variable ends
// in the API's /v1 and an intercepted request brings its own.
func TestFrankfurterIsReachedByVariableAndByHost(t *testing.T) {
	s, err := newTestServer(t, func(l *config.Local) {
		l.ServiceURLEnv = map[string]string{"FX_RATES_API_URL": "frankfurter"}
	})
	if err != nil {
		t.Fatal(err)
	}
	base := ""
	for _, v := range ServiceEnv(s.Local, nil, true) {
		if v.Key == "FX_RATES_API_URL" {
			base = v.Value
		}
	}
	if base != "http://127.0.0.1:4566/_frankfurter/v1" {
		t.Fatalf("FX_RATES_API_URL = %q", base)
	}
	rule, err := intercept.ParseTarget("api.frankfurter.dev", "frankfurter", intercept.Targets{Fakes: config.FakeMounts()})
	if err != nil {
		t.Fatal(err)
	}
	const request = "/latest?base=USD&symbols=GBP,EUR,AUD,CHF,JPY,CAD"
	for name, path := range map[string]string{
		"the variable": strings.TrimPrefix(base, "http://127.0.0.1:4566") + request,
		"the host":     rule.Prefix + "/v1" + request,
	} {
		var out struct {
			Base  string             `json:"base"`
			Date  string             `json:"date"`
			Rates map[string]float64 `json:"rates"`
		}
		raw := mustServe(t, s, http.MethodGet, path, "", http.StatusOK)
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("%s: %v: %s", name, err, raw)
		}
		if out.Base != "USD" || len(out.Date) != len("2026-11-25") || len(out.Rates) != 6 || out.Rates["GBP"] != 0.76571 {
			t.Errorf("%s: %s", name, raw)
		}
	}
}
