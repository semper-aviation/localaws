package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

// The code reaches the DineUp fake by its base URL variable or by DineUp's
// own host, and the console's endpoints list what it made and move it on.
func TestDineUp(t *testing.T) {
	s, err := newTestServer(t, func(l *config.Local) {
		l.ServiceURLEnv = map[string]string{"DINEUP_API_BASE_URL": "dineup"}
		l.Webhooks = map[string]config.WebhookTarget{"dineup": {Function: "dineup-webhook-callback", SecretEnv: "DINEUP_WEBHOOK_SECRET"}}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.State.Close)
	base := ""
	for _, v := range ServiceEnv(s.Local, nil, true) {
		if v.Key == "DINEUP_API_BASE_URL" {
			base = v.Value
		}
	}
	if base != "http://127.0.0.1:4566/_dineup/api/v1" {
		t.Fatalf("DINEUP_API_BASE_URL = %q", base)
	}
	rule, err := intercept.ParseTarget("beta.dineup.com", "dineup", intercept.Targets{Fakes: config.FakeMounts()})
	if err != nil {
		t.Fatal(err)
	}
	// call asks the fake as DineUpClient does, with its key.
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = "127.0.0.1:4566"
		r.Header.Set("X-API-Key", "localaws-dineup")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	// Created through the variable's URL, read through the host's.
	code, made := call(http.MethodPost, strings.TrimPrefix(base, "http://127.0.0.1:4566")+"/flights",
		`{"external_reference":"tco1","flight_date":"2026-11-03","flight_time":"13:00","departure_airport":"KTEB","delivery_address":"1 Industrial Ave"}`)
	data, _ := made["data"].(map[string]any)
	if code != http.StatusCreated || data["status"] != "open" {
		t.Fatalf("%d %v", code, made)
	}
	id, _ := json.Marshal(data["id"])
	if code, out := call(http.MethodGet, rule.Prefix+"/api/v1/flights/"+string(id), ""); code != 200 || out["data"].(map[string]any)["external_reference"] != "tco1" {
		t.Fatalf("%d %v", code, out)
	}

	t.Run("an order through the Events API changes the flight even when its webhook has nowhere to go", func(t *testing.T) {
		raw := mustServe(t, s, http.MethodPost, "/_localaws/api/events/send", `{"provider":"dineup","action":"order","fields":{"flight":"tco1","status":"delivered","amount":"70.00"}}`, http.StatusOK)
		var res webhooks.ActResult
		if err := json.Unmarshal([]byte(raw), &res); err != nil || !strings.Contains(res.Summary, "the flight owes 70.00, but the webhook was not sent: webhooks.dineup.function: no function dineup-webhook-callback") {
			t.Fatalf("%v: %s", err, raw)
		}
		var list struct {
			Flights []struct {
				ID                int    `json:"id"`
				ExternalReference string `json:"externalReference"`
				InvoicedAmount    string `json:"invoicedAmount"`
				CateringStatus    string `json:"cateringStatus"`
				Orders            []struct {
					Status string `json:"status"`
				} `json:"orders"`
			} `json:"flights"`
			Uncatered []string `json:"uncatered"`
		}
		_ = json.Unmarshal([]byte(mustServe(t, s, http.MethodGet, "/_localaws/api/dineup", "", http.StatusOK)), &list)
		if len(list.Flights) != 1 || list.Flights[0].ExternalReference != "tco1" || list.Flights[0].InvoicedAmount != "70.00" || list.Flights[0].CateringStatus != "complete" ||
			len(list.Flights[0].Orders) != 1 || list.Flights[0].Orders[0].Status != "delivered" || strings.Join(list.Uncatered, " ") != "KXYZ" {
			t.Fatalf("list %+v", list)
		}
	})

	t.Run("an airport's catering is turned off and on", func(t *testing.T) {
		raw := mustServe(t, s, http.MethodPost, "/_localaws/api/dineup/airports", `{"code":"KTEB","catered":false}`, http.StatusOK)
		if !strings.Contains(raw, "KTEB") {
			t.Fatalf("%s", raw)
		}
		if _, out := call(http.MethodGet, "/_dineup/api/v1/eligibility?departure_airport=KTEB", ""); out["data"].(map[string]any)["eligible"] != false {
			t.Fatalf("%v", out)
		}
		mustServe(t, s, http.MethodPost, "/_localaws/api/dineup/airports", `{"code":"Teterboro","catered":false}`, http.StatusBadRequest)
	})

	t.Run("a reset forgets the flights", func(t *testing.T) {
		mustServe(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "dineup"}`, http.StatusOK)
		if raw := mustServe(t, s, http.MethodGet, "/_localaws/api/dineup", "", http.StatusOK); !strings.Contains(raw, `"flights": []`) {
			t.Fatalf("%s", raw)
		}
	})
}
