package webhooks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/dineup"
)

// dineupHeader is the form Goodwin's check requires of DineUp-Signature.
var dineupHeader = regexp.MustCompile(`^t=(\d+),v1=([0-9a-f]+)$`)

// verifyDineUp checks a delivery as Goodwin's verifyDineUpWebhookSignature
// does: the header's form, t within five minutes of now, and v1 the hex
// HMAC-SHA256 of "<t>.<raw body>" with the endpoint's secret.
func verifyDineUp(t *testing.T, req captured, secret string) {
	t.Helper()
	m := dineupHeader.FindStringSubmatch(req.headers.Get("DineUp-Signature"))
	if m == nil {
		t.Fatalf("DineUp-Signature %q has not the form t=<unix seconds>,v1=<hex>", req.headers.Get("DineUp-Signature"))
	}
	ts, _ := strconv.ParseInt(m[1], 10, 64)
	if d := time.Now().Unix() - ts; d < -300 || d > 300 {
		t.Fatalf("t=%d is outside the receiver's window", ts)
	}
	if m[2] != hmacHex(secret, m[1]+"."+req.body) {
		t.Fatalf("DineUp-Signature %q does not verify", req.headers.Get("DineUp-Signature"))
	}
}

// dineupBody is a delivery as Goodwin's envelope and charge schemas read it.
type dineupBody struct {
	ID       string `json:"id"`
	Event    string `json:"event"`
	Sequence int    `json:"sequence"`
	Subject  struct {
		Type string `json:"type"`
		ID   int    `json:"id"`
	} `json:"subject"`
	Flight *struct {
		ID                int    `json:"id"`
		Status            string `json:"status"`
		ExternalReference string `json:"external_reference"`
		InvoicedAmount    string `json:"invoiced_amount"`
		WebhookSequence   int    `json:"webhook_sequence"`
		Orders            []struct {
			ID     int    `json:"id"`
			Status string `json:"status"`
		} `json:"orders"`
	} `json:"flight"`
}

func TestDineUpWebhooks(t *testing.T) {
	// A sender whose DineUp holds the flight of one Goodwin catering order.
	setup := func(t *testing.T) (*Sender, *[]captured, string) {
		s, _, got := newTestSender(t,
			map[string]config.WebhookTarget{"dineup": {Function: "dineup-webhook-callback", SecretEnv: "DINEUP_WEBHOOK_SECRET"}},
			map[string][]string{"dineup-webhook-callback-sandbox": {"DINEUP_WEBHOOK_SECRET=localaws-dineup-secret"}})
		s.DineUp = dineup.New()
		r := httptest.NewRequest(http.MethodPost, dineup.Prefix+"/api/v1/flights", strings.NewReader(
			`{"external_reference":"tco1","flight_date":"2026-11-03","flight_time":"13:00","departure_airport":"KTEB","delivery_address":"1 Industrial Ave","coordinator_name":null,"coordinator_email":null,"coordinator_phone":null}`))
		r.Header.Set("X-API-Key", "key-123")
		w := httptest.NewRecorder()
		s.DineUp.ServeHTTP(w, r)
		var made struct {
			Data struct {
				ID int `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != 201 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return s, got, strconv.Itoa(made.Data.ID)
	}
	body := func(t *testing.T, req captured) dineupBody {
		t.Helper()
		var b dineupBody
		if err := json.Unmarshal([]byte(req.body), &b); err != nil {
			t.Fatalf("%v: %s", err, req.body)
		}
		return b
	}

	t.Run("an order placed and delivered sends two signed deliveries with the amount owed and the sequence", func(t *testing.T) {
		s, got, id := setup(t)

		res := act(t, s, "dineup", "order", map[string]string{"flight": "tco1"})

		if len(res.Results) != 1 || res.Results[0].Function != "dineup-webhook-callback-sandbox" || res.Results[0].Event != "order.created" || res.Results[0].Status != 200 ||
			!strings.Contains(res.Summary, "dineup order.created → 200") {
			t.Fatalf("result %+v", res)
		}
		first := (*got)[0]
		verifyDineUp(t, first, "localaws-dineup-secret")
		placed := body(t, first)
		if first.path != "/lambda-url/dineup-webhook-callback-sandbox/" || first.headers.Get("Content-Type") != "application/json" || first.headers.Get("DineUp-Delivery") != placed.ID ||
			placed.Event != "order.created" || placed.Sequence != 1 || placed.Flight == nil || strconv.Itoa(placed.Flight.ID) != id || placed.Flight.ExternalReference != "tco1" ||
			placed.Flight.Status != "open" || placed.Flight.InvoicedAmount != "64.13" || placed.Flight.WebhookSequence != 1 || len(placed.Flight.Orders) != 1 ||
			placed.Flight.Orders[0].Status != "upcoming" || placed.Subject.Type != "order" || placed.Subject.ID != placed.Flight.Orders[0].ID {
			t.Fatalf("delivery %s", first.body)
		}

		act(t, s, "dineup", "order", map[string]string{"flight": id, "order": strconv.Itoa(placed.Flight.Orders[0].ID), "status": "delivered", "amount": "70.00"})
		verifyDineUp(t, (*got)[1], "localaws-dineup-secret")
		delivered := body(t, (*got)[1])
		if delivered.Event != "order.updated" || delivered.Sequence != 2 || delivered.ID == placed.ID || delivered.Flight.InvoicedAmount != "70.00" ||
			delivered.Flight.WebhookSequence != 2 || len(delivered.Flight.Orders) != 1 || delivered.Flight.Orders[0].Status != "delivered" {
			t.Fatalf("delivery %s", (*got)[1].body)
		}
	})

	t.Run("an order changed without its webhook leaves the amount for a read to find", func(t *testing.T) {
		s, got, _ := setup(t)
		res := act(t, s, "dineup", "order", map[string]string{"flight": "tco1", "status": "delivered", "noWebhook": "true"})
		if len(res.Results) != 0 || len(*got) != 0 || !strings.Contains(res.Summary, "the flight owes 64.13; no webhook sent") {
			t.Fatalf("result %+v, posted %d", res, len(*got))
		}
		// The lost delivery was planned: the flight's sequence moved on.
		if f := s.DineUp.Flights()[0]; f.InvoicedAmount != "64.13" || f.WebhookSequence != 1 {
			t.Fatalf("flight %+v", f)
		}
	})

	t.Run("a delivery about a flight as it is, late or with another amount", func(t *testing.T) {
		s, got, id := setup(t)
		act(t, s, "dineup", "order", map[string]string{"flight": id, "status": "delivered"})
		act(t, s, "dineup", "deliver", map[string]string{"flight": "tco1", "event": "flight.updated"})
		act(t, s, "dineup", "deliver", map[string]string{"flight": "tco1", "sequence": "1", "invoicedAmount": "10.00"})
		// The generic command builds one too.
		send(t, s, Request{Provider: "dineup", Ref: "latest"})
		again, late, generic := body(t, (*got)[1]), body(t, (*got)[2]), body(t, (*got)[3])
		if again.Event != "flight.updated" || again.Sequence != 2 || again.Flight.InvoicedAmount != "64.13" || again.Subject.Type != "flight" {
			t.Fatalf("delivery %s", (*got)[1].body)
		}
		if late.Sequence != 1 || late.Flight.WebhookSequence != 1 || late.Flight.InvoicedAmount != "10.00" {
			t.Fatalf("a late delivery %s", (*got)[2].body)
		}
		if generic.Event != "order.updated" || generic.Sequence != 3 || generic.Flight.InvoicedAmount != "64.13" {
			t.Fatalf("the generic delivery %s", (*got)[3].body)
		}
		for _, req := range *got {
			verifyDineUp(t, req, "localaws-dineup-secret")
		}
	})

	t.Run("a ping, and a body of one's own", func(t *testing.T) {
		s, got, _ := setup(t)
		act(t, s, "dineup", "ping", nil)
		ping := body(t, (*got)[0])
		verifyDineUp(t, (*got)[0], "localaws-dineup-secret")
		if ping.Event != "ping" || ping.Sequence != 0 || ping.Flight != nil || (*got)[0].headers.Get("DineUp-Delivery") != ping.ID {
			t.Fatalf("ping %s", (*got)[0].body)
		}
		own := `{"id":"4f1c2d3e-5a6b-4c7d-8e9f-0a1b2c3d4e5f","event":"order.updated","occurred_at":"2026-11-03T13:05:42+00:00","sequence":4,"flight":null}`
		act(t, s, "dineup", "raw", map[string]string{"event": "order.updated", "body": own})
		verifyDineUp(t, (*got)[1], "localaws-dineup-secret")
		if (*got)[1].body != own || (*got)[1].headers.Get("DineUp-Delivery") != "4f1c2d3e-5a6b-4c7d-8e9f-0a1b2c3d4e5f" {
			t.Fatalf("posted %s", (*got)[1].body)
		}
	})

	t.Run("the Events tab offers the flights the code made", func(t *testing.T) {
		s, _, id := setup(t)
		catalog := s.Catalog()
		var names []string
		for _, a := range catalog[0].Actions {
			names = append(names, a.Name)
		}
		if catalog[0].Provider != "dineup" || catalog[0].Error != "" || catalog[0].Target != "dineup-webhook-callback-sandbox" || strings.Join(names, " ") != "order deliver ping raw" {
			t.Fatalf("catalog %+v", catalog[0])
		}
		if flight := catalog[0].Actions[0].Fields[0]; flight.Name != "flight" || flight.Value != id || !strings.Contains(flight.Options[0].Label, "tco1") {
			t.Fatalf("the flight field is not filled from the flights: %+v", flight)
		}
	})

	t.Run("refuses what it cannot build, sending nothing", func(t *testing.T) {
		s, got, id := setup(t)
		for want, req := range map[string]ActRequest{
			"no flight tco404":             {Provider: "dineup", Action: "order", Fields: map[string]string{"flight": "tco404"}},
			"an order's status is one of":  {Provider: "dineup", Action: "order", Fields: map[string]string{"flight": id, "status": "eaten"}},
			"order is an order id":         {Provider: "dineup", Action: "order", Fields: map[string]string{"flight": id, "order": "first"}},
			"sequence is a whole number":   {Provider: "dineup", Action: "deliver", Fields: map[string]string{"flight": id, "sequence": "next"}},
			"an amount is dollars":         {Provider: "dineup", Action: "deliver", Fields: map[string]string{"flight": id, "invoicedAmount": "10"}},
			`dineup has no action "cater"`: {Provider: "dineup", Action: "cater"},
		} {
			if _, err := s.Act(context.Background(), req); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%+v: %v, want %q", req, err, want)
			}
		}
		if len(*got) != 0 {
			t.Fatalf("posted %d", len(*got))
		}
	})

	t.Run("an order still changes when its webhook cannot be sent", func(t *testing.T) {
		s, got, id := setup(t)
		s.Targets["dineup"] = config.WebhookTarget{Function: "gone", SecretEnv: "DINEUP_WEBHOOK_SECRET"}
		res := act(t, s, "dineup", "order", map[string]string{"flight": id})
		if len(*got) != 0 || !strings.Contains(res.Summary, "but the webhook was not sent: webhooks.dineup.function: no function gone") || len(s.DineUp.Flights()[0].Orders) != 1 {
			t.Fatalf("summary %q", res.Summary)
		}
	})
}
