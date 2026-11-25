package dineup

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

type client struct {
	t   *testing.T
	api *API
}

// now is the clock the tests run on.
var now = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func newClient(t *testing.T) *client {
	a := New()
	a.now = func() time.Time { return now }
	return &client{t, a}
}

// do calls the fake as Goodwin's DineUpClient does: X-API-Key, a JSON body,
// the path after the base URL.
func (c *client) do(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, Prefix+"/api/v1"+path, bytes.NewReader(raw))
	req.Header.Set("X-API-Key", "key-123")
	req.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		c.t.Fatalf("%s %s answered %d %q: %v", method, path, w.Code, w.Body.String(), err)
	}
	return w.Code, out
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// order is a create as Goodwin sends one for a catering order.
func order(reference string) map[string]any {
	return map[string]any{
		"external_reference": reference, "flight_number": "GW123", "flight_date": "2026-11-03", "flight_time": "13:00",
		"departure_airport": "KTEB", "arrival_airport": "KVNY", "delivery_address": "1 Industrial Ave, Teterboro, NJ 07608",
		"delivery_location_name": "Meridian", "aircraft_class": "heavy_jet", "duration_minutes": 310,
		"coordinator_name": "Casey Coordinator", "coordinator_email": "casey@example.com", "coordinator_phone": "+15551239999",
	}
}

func (c *client) create(reference string) (id string, flight map[string]any) {
	c.t.Helper()
	code, out := c.do(http.MethodPost, "/flights", order(reference))
	if code != http.StatusCreated {
		c.t.Fatalf("create answered %d %v", code, out)
	}
	flight, _ = out["data"].(map[string]any)
	return jsonNumber(flight["id"]), flight
}

func jsonNumber(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// hasShape checks the keys Goodwin's schemas require, with their types:
// string, number, bool, array, object, and a ? for a key that may be null.
func hasShape(t *testing.T, what string, v any, shape map[string]string) {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, not an object", what, v)
	}
	for key, want := range shape {
		got, present := m[key]
		if !present {
			t.Errorf("%s has no %s", what, key)
			continue
		}
		nullable := strings.HasSuffix(want, "?")
		if got == nil {
			if !nullable {
				t.Errorf("%s.%s is null", what, key)
			}
			continue
		}
		kind := ""
		switch got.(type) {
		case string:
			kind = "string"
		case float64:
			kind = "number"
		case bool:
			kind = "bool"
		case []any:
			kind = "array"
		case map[string]any:
			kind = "object"
		}
		if kind != strings.TrimSuffix(want, "?") {
			t.Errorf("%s.%s is a %s, want %s", what, key, kind, want)
		}
	}
}

// What DineUpFlightSchema (a full flight), DineUpFlightSummarySchema (a list
// row) and DineUpFlightChargeSchema (the charge keys) read.
var (
	baseShape = map[string]string{
		"id": "number", "status": "string", "status_label": "string", "catering_status": "string?", "flight_number": "string?",
		"departs_at": "string?", "duration_minutes": "number?", "aircraft_class": "string?", "departure_airport": "object?", "arrival_airport": "object?",
		"delivery_address": "string?", "delivery_location_name": "string?", "coordinator_name": "string?", "orders": "array",
		"invoiced_amount": "string", "webhook_sequence": "number",
	}
	fullShape    = map[string]string{"is_complete": "bool", "missing": "array", "coordinator_email": "string?", "coordinator_phone": "string?", "restaurants": "array", "links": "object"}
	summaryShape = map[string]string{"external_reference": "string?", "order_count": "number"}
	orderShape   = map[string]string{"id": "number", "status": "string?", "status_label": "string?", "payment_status": "string?", "paid_by": "string",
		"flyer_name": "string?", "restaurant_id": "number?", "restrictions": "array", "order_amount": "string?", "products": "array"}
	amountText = regexp.MustCompile(`^\d{1,13}\.\d{2}$`)
)

func TestCreateReadUpdateCancel(t *testing.T) {
	c := newClient(t)
	id, flight := c.create("tco1")

	hasShape(t, "a created flight", flight, baseShape)
	hasShape(t, "a created flight", flight, fullShape)
	hasShape(t, "its links", flight["links"], map[string]string{"join_link": "string", "link": "string", "tracking_url": "string"})
	hasShape(t, "its departure airport", flight["departure_airport"], map[string]string{"id": "number", "icao_code": "string?", "iata_code": "string?", "name": "string?"})
	if flight["status"] != "open" || flight["status_label"] != "Open" || flight["is_complete"] != true || flight["catering_status"] != "awaiting_orders" ||
		flight["departs_at"] != "2026-11-03T13:00:00+00:00" || flight["arrives_at"] != "2026-11-03T18:10:00+00:00" || flight["external_reference"] != "tco1" ||
		dig(flight, "departure_airport", "icao_code") != "KTEB" || dig(flight, "departure_airport", "iata_code") != "TEB" || flight["invoiced_amount"] != "0.00" ||
		flight["webhook_sequence"] != float64(0) || len(flight["restaurants"].([]any)) != 2 || !strings.HasPrefix(dig(flight, "links", "join_link").(string), "https://beta.dineup.com/j/") {
		t.Fatalf("flight %v", flight)
	}

	t.Run("a repeated create answers 409 with the same flight and makes nothing", func(t *testing.T) {
		code, out := c.do(http.MethodPost, "/flights", order("tco1"))
		if code != http.StatusConflict || jsonNumber(dig(out, "data", "id")) != id || dig(out, "data", "status") != "open" || dig(out, "data", "links", "join_link") == nil {
			t.Fatalf("%d %v", code, out)
		}
		if len(c.api.Flights()) != 1 {
			t.Fatal("the repeat made a second flight")
		}
	})

	t.Run("reads it back", func(t *testing.T) {
		code, out := c.do(http.MethodGet, "/flights/"+id, nil)
		if code != 200 || dig(out, "data", "coordinator_email") != "casey@example.com" || dig(out, "data", "delivery_location_name") != "Meridian" {
			t.Fatalf("%d %v", code, out)
		}
		if code, out := c.do(http.MethodGet, "/flights/1", nil); code != 404 || out["message"] == "" {
			t.Fatalf("an unknown flight: %d %v", code, out)
		}
	})

	t.Run("an update changes only the keys sent, and null clears one", func(t *testing.T) {
		code, out := c.do(http.MethodPatch, "/flights/"+id, map[string]any{"coordinator_name": "Robin", "coordinator_phone": nil, "flight_date": "2026-11-04", "flight_time": "09:30"})
		data := out["data"]
		if code != 200 || dig(data, "coordinator_name") != "Robin" || dig(data, "coordinator_phone") != nil || dig(data, "coordinator_email") != "casey@example.com" ||
			dig(data, "departs_at") != "2026-11-04T09:30:00+00:00" || dig(data, "flight_number") != "GW123" {
			t.Fatalf("%d %v", code, out)
		}
		hasShape(t, "an updated flight", data, fullShape)
	})

	t.Run("refuses what DineUp refuses, with the fault by field", func(t *testing.T) {
		for field, body := range map[string]map[string]any{
			"delivery_address":  {"delivery_address": "1 Nowhere Road"},
			"aircraft_class":    {"aircraft_class": "airliner"},
			"departure_airport": {"departure_airport": "ZZZZ"},
			"flight_time":       {"flight_date": "2026-11-04"},
			"status":            {"status": "open"},
			"coordinator_email": {"coordinator_email": "casey"},
		} {
			code, out := c.do(http.MethodPatch, "/flights/"+id, body)
			if faults, _ := dig(out, "errors", field).([]any); code != 422 || out["message"] == "" || len(faults) != 1 {
				t.Errorf("%s: %d %v", field, code, out)
			}
		}
		if code, out := c.do(http.MethodPost, "/flights", map[string]any{"external_reference": "tco9", "delivery_address": "Nowhere"}); code != 422 || len(c.api.Flights()) != 1 {
			t.Errorf("a create with an address DineUp cannot find: %d %v", code, out)
		}
	})

	t.Run("a cancel ends the flight and its unfinished orders, frees the reference, and may be repeated", func(t *testing.T) {
		c.api.SetOrder(id, OrderInput{Status: "delivered"})
		c.api.SetOrder(id, OrderInput{Status: "upcoming"})
		for range 2 {
			code, out := c.do(http.MethodPatch, "/flights/"+id, map[string]any{"status": "cancelled"})
			orders, _ := dig(out, "data", "orders").([]any)
			if code != 200 || dig(out, "data", "status") != "cancelled" || dig(out, "data", "catering_status") != "cancelled" || len(orders) != 2 ||
				dig(orders[0], "status") != "delivered" || dig(orders[1], "status") != "cancelled" || dig(out, "data", "invoiced_amount") != "64.13" {
				t.Fatalf("%d %v", code, out)
			}
		}
		again, flight := c.create("tco1")
		if again == id || flight["status"] != "open" {
			t.Fatalf("a create after the cancel should make a new flight: %s %v", again, flight)
		}
	})

	t.Run("a request without a key is refused", func(t *testing.T) {
		w := httptest.NewRecorder()
		c.api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Prefix+"/api/v1/flights", nil))
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"message"`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})
}

func TestAFlightWithoutItsDetailsIsPending(t *testing.T) {
	c := newClient(t)
	code, out := c.do(http.MethodPost, "/flights", map[string]any{"external_reference": "tco2", "departure_airport": "TEB"})
	data := out["data"]
	missing, _ := dig(data, "missing").([]any)
	if code != 201 || dig(data, "status") != "pending" || dig(data, "is_complete") != false || len(missing) != 2 || dig(data, "catering_status") != "awaiting_details" ||
		dig(data, "departs_at") != nil || dig(data, "departure_airport", "iata_code") != "TEB" || dig(data, "departure_airport", "icao_code") != nil || dig(data, "arrival_airport") != nil {
		t.Fatalf("%d %v", code, out)
	}
	hasShape(t, "a pending flight", data, baseShape)
}

func TestListByExternalReferences(t *testing.T) {
	c := newClient(t)
	first, _ := c.create("tco1")
	c.create("tco2")
	c.do(http.MethodPatch, "/flights/"+first, map[string]any{"status": "cancelled"})
	second, _ := c.create("tco1")
	c.api.SetOrder(second, OrderInput{Status: "delivered"})

	// As readAllPages asks: the references, 100 a page, the page.
	code, out := c.do(http.MethodGet, "/flights?external_references%5B%5D=tco1&external_references%5B%5D=tco404&per_page=100&page=1", nil)
	rows, _ := out["data"].([]any)
	if code != 200 || len(rows) != 2 || jsonNumber(dig(rows[0], "id")) != first || jsonNumber(dig(rows[1], "id")) != second {
		t.Fatalf("%d %v", code, out)
	}
	if dig(out, "meta", "current_page") != float64(1) || dig(out, "meta", "last_page") != float64(1) || dig(out, "meta", "per_page") != float64(100) || dig(out, "meta", "total") != float64(2) {
		t.Fatalf("meta %v", out["meta"])
	}
	for _, row := range rows {
		hasShape(t, "a list row", row, baseShape)
		hasShape(t, "a list row", row, summaryShape)
		if dig(row, "code") != nil || dig(row, "links") != nil {
			t.Errorf("a list row should not carry the flight's codes: %v", row)
		}
	}
	live := rows[1]
	orders, _ := dig(live, "orders").([]any)
	if len(orders) != 1 || dig(live, "order_count") != float64(1) || dig(live, "invoiced_amount") != "64.13" || !amountText.MatchString(dig(live, "invoiced_amount").(string)) {
		t.Fatalf("row %v", live)
	}
	hasShape(t, "an order", orders[0], orderShape)
	hasShape(t, "its product", dig(orders[0], "products").([]any)[0], map[string]string{"name": "string", "price": "string", "quantity": "number"})

	t.Run("pages", func(t *testing.T) {
		code, out := c.do(http.MethodGet, "/flights?per_page=2&page=2", nil)
		rows, _ := out["data"].([]any)
		if code != 200 || len(rows) != 1 || dig(out, "meta", "last_page") != float64(2) || dig(out, "meta", "current_page") != float64(2) {
			t.Fatalf("%d %v", code, out)
		}
		if _, out := c.do(http.MethodGet, "/flights?ids%5B%5D="+second, nil); len(out["data"].([]any)) != 1 {
			t.Fatalf("by id: %v", out)
		}
	})
	t.Run("refuses more than 100 references in one call", func(t *testing.T) {
		query := strings.Repeat("external_references%5B%5D=x&", 101)
		if code, out := c.do(http.MethodGet, "/flights?"+query, nil); code != 422 {
			t.Fatalf("%d %v", code, out)
		}
	})
}

// The 15 cases of the charge contract Goodwin shares with DineUp, by what
// the orders are: the amount owed is the broker's confirmed orders that
// were not cancelled.
func TestInvoicedAmountFollowsTheOrders(t *testing.T) {
	type o = OrderInput
	cases := []struct {
		name   string
		orders []o
		want   string
		status string
	}{
		{"no order", nil, "0.00", "awaiting_orders"},
		{"a pending order is not confirmed", []o{{Status: "pending"}}, "0.00", "awaiting_orders"},
		{"a submitted order is not confirmed", []o{{Status: "submitted"}}, "0.00", "awaiting_orders"},
		{"an upcoming order", []o{{Status: "upcoming"}}, "64.13", "scheduled"},
		{"an upcoming and a delivered order", []o{{Status: "upcoming"}, {Status: "delivered", Amount: "53.30"}}, "117.43", "scheduled"},
		{"a cancelled order does not count", []o{{Status: "cancelled"}, {Status: "upcoming", Amount: "53.30"}}, "53.30", "scheduled"},
		{"both cancelled", []o{{Status: "cancelled"}, {Status: "cancelled"}}, "0.00", "awaiting_orders"},
		{"in transit beside a delivered order", []o{{Status: "in_transit", Amount: "80.36"}, {Status: "delivered"}}, "144.49", "in_transit"},
		{"an order its flyer pays is not invoiced", []o{{Status: "delivered", PaidBy: "flyer"}}, "0.00", "complete"},
		{"a failed delivery still counts", []o{{Status: "delivery_failed", Amount: "53.30"}, {Status: "delivered"}}, "117.43", "needs_attention"},
		{"a returned delivery still counts", []o{{Status: "returned", Amount: "53.30"}, {Status: "delivered"}}, "117.43", "needs_attention"},
		{"every order delivered", []o{{Status: "delivered"}}, "64.13", "complete"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t)
			id, _ := c.create("tco1")
			for _, in := range tc.orders {
				if _, _, created, err := c.api.SetOrder(id, in); err != nil || !created {
					t.Fatal(err)
				}
			}
			_, out := c.do(http.MethodGet, "/flights/"+id, nil)
			if dig(out, "data", "invoiced_amount") != tc.want || dig(out, "data", "catering_status") != tc.status {
				t.Fatalf("owed %v (%v), want %s (%s)", dig(out, "data", "invoiced_amount"), dig(out, "data", "catering_status"), tc.want, tc.status)
			}
		})
	}
}

func TestSetOrder(t *testing.T) {
	c := newClient(t)
	id, _ := c.create("tco1")
	flight, placed, created, err := c.api.SetOrder("tco1", OrderInput{})
	if err != nil || !created || placed.Status != "upcoming" || placed.Amount != "64.13" || placed.PaidBy != "broker" || flight.InvoicedAmount != "64.13" || jsonNumber(flight.ID) != id {
		t.Fatalf("%+v %+v %v", flight, placed, err)
	}
	flight, moved, created, err := c.api.SetOrder("latest", OrderInput{ID: placed.ID, Status: "delivered", Amount: "70.00", FlyerName: "Sam Flyer"})
	if err != nil || created || moved.ID != placed.ID || moved.Status != "delivered" || moved.FlyerName != "Sam Flyer" || moved.PaidBy != "broker" || flight.InvoicedAmount != "70.00" || len(flight.Orders) != 1 {
		t.Fatalf("%+v %+v %v", flight, moved, err)
	}
	for want, in := range map[string]OrderInput{
		"an order's status is one of": {Status: "eaten"},
		"an order is paid by one of":  {PaidBy: "nobody"},
		"an amount is dollars":        {Amount: "64.1"},
		"has no order 5":              {ID: 5},
	} {
		if _, _, _, err := c.api.SetOrder(id, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", in, err, want)
		}
	}
	if _, _, _, err := c.api.SetOrder("tco404", OrderInput{}); err == nil || !strings.Contains(err.Error(), "no flight tco404") {
		t.Errorf("error %v", err)
	}
}

func TestSendLink(t *testing.T) {
	c := newClient(t)
	id, _ := c.create("tco1")
	for i := range 10 {
		if code, out := c.do(http.MethodPost, "/flights/"+id+"/send-link", nil); code != 200 || dig(out, "data", "sent") != true {
			t.Fatalf("send %d: %d %v", i, code, out)
		}
	}
	if code, out := c.do(http.MethodPost, "/flights/"+id+"/send-link", nil); code != 429 || out["message"] == "" {
		t.Fatalf("the 11th send in an hour: %d %v", code, out)
	}
	c.api.now = func() time.Time { return now.Add(61 * time.Minute) }
	if code, _ := c.do(http.MethodPost, "/flights/"+id+"/send-link", nil); code != 200 {
		t.Fatalf("an hour later: %d", code)
	}
	c.do(http.MethodPatch, "/flights/"+id, map[string]any{"coordinator_email": nil})
	if code, out := c.do(http.MethodPost, "/flights/"+id+"/send-link", nil); code != 422 || out["message"] != "The flight has no coordinator e-mail." {
		t.Fatalf("without a coordinator e-mail: %d %v", code, out)
	}
}

func TestEligibility(t *testing.T) {
	c := newClient(t)
	shape := map[string]string{"eligible": "bool", "reasons": "array", "earliest_departure": "string?", "order_by": "string?"}
	codes := func(out map[string]any) string {
		var names []string
		for _, r := range dig(out, "data", "reasons").([]any) {
			hasShape(t, "a reason", r, map[string]string{"code": "string", "message": "string"})
			names = append(names, dig(r, "code").(string))
		}
		return strings.Join(names, " ")
	}

	// As Goodwin asks: the query without the values it does not have.
	code, out := c.do(http.MethodGet, "/eligibility?departure_airport=KTEB&flight_date=2026-11-03&flight_time=13%3A00", nil)
	hasShape(t, "an eligibility answer", out["data"], shape)
	if code != 200 || dig(out, "data", "eligible") != true || codes(out) != "" || dig(out, "data", "order_by") != "2026-11-02T13:00" ||
		dig(out, "data", "earliest_departure") != "2026-11-02T12:00" || dig(out, "data", "departs_at") != "2026-11-03T13:00" || dig(out, "data", "restaurant_count") != float64(2) {
		t.Fatalf("%d %v", code, out)
	}

	for name, tc := range map[string]struct{ query, reasons string }{
		"an airport DineUp does not know":   {"departure_airport=ZZZZ&delivery_address=Nowhere&flight_date=2026-11-01", "unknown_airport"},
		"an airport with no catering":       {"departure_airport=KXYZ&delivery_address=Nowhere&flight_date=2026-11-01", "no_catering"},
		"an address it cannot find":         {"departure_airport=KTEB&delivery_address=1+Nowhere+Road", "delivery_address_not_found"},
		"a departure inside the lead time":  {"departure_airport=KTEB&flight_date=2026-11-02&flight_time=11%3A59", "departure_too_soon"},
		"both the address and the time":     {"departure_airport=KTEB&delivery_address=Nowhere&flight_date=2026-11-01&flight_time=13%3A00", "delivery_address_not_found departure_too_soon"},
		"a departure just past the lead":    {"departure_airport=KTEB&delivery_address=1+Industrial+Ave&flight_date=2026-11-02&flight_time=12%3A00", ""},
		"no departure airport in the query": {"flight_date=2026-11-03", "unknown_airport"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := c.do(http.MethodGet, "/eligibility?"+tc.query, nil)
			hasShape(t, "an eligibility answer", out["data"], shape)
			if code != 200 || codes(out) != tc.reasons || dig(out, "data", "eligible") != (tc.reasons == "") {
				t.Fatalf("%d reasons %q, want %q: %v", code, codes(out), tc.reasons, out)
			}
		})
	}
}

func TestRestaurantsAndCatering(t *testing.T) {
	c := newClient(t)
	code, out := c.do(http.MethodGet, "/restaurants?airport=KTEB&per_page=100&page=1", nil)
	rows, _ := out["data"].([]any)
	if code != 200 || len(rows) != 2 || dig(rows[0], "id") != float64(7) || dig(rows[0], "name") != "Sky Kitchen" || dig(out, "meta", "last_page") != float64(1) {
		t.Fatalf("%d %v", code, out)
	}
	if _, out := c.do(http.MethodGet, "/restaurants?airport=KXYZ", nil); len(out["data"].([]any)) != 0 {
		t.Fatalf("KXYZ has no catering: %v", out)
	}

	if err := c.api.SetCatered("kteb", false); err != nil {
		t.Fatal(err)
	}
	if _, out := c.do(http.MethodGet, "/eligibility?departure_airport=KTEB", nil); dig(out, "data", "eligible") != false || strings.Join(c.api.Uncatered(), " ") != "KTEB KXYZ" {
		t.Fatalf("after turning KTEB's catering off: %v, %v", out, c.api.Uncatered())
	}
	_ = c.api.SetCatered("KTEB", true)
	if _, out := c.do(http.MethodGet, "/eligibility?departure_airport=KTEB", nil); dig(out, "data", "eligible") != true {
		t.Fatalf("after turning it back on: %v", out)
	}
	if err := c.api.SetCatered("Teterboro", false); err == nil {
		t.Fatal("took a name for an airport code")
	}
}

// envelope is a delivery as DineUpWebhookEnvelopeSchema reads it.
type envelope struct {
	ID         string         `json:"id"`
	Event      string         `json:"event"`
	OccurredAt string         `json:"occurred_at"`
	Sequence   *int           `json:"sequence"`
	Flight     map[string]any `json:"flight"`
	Subject    map[string]any `json:"subject"`
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func delivery(t *testing.T, a *API, in DeliveryInput) envelope {
	t.Helper()
	raw, id, err := a.Delivery(in)
	if err != nil {
		t.Fatal(err)
	}
	var e envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	if e.ID != id || !uuidPattern.MatchString(id) || e.OccurredAt != "2026-11-01T12:00:00Z" || e.Sequence == nil {
		t.Fatalf("envelope %s", raw)
	}
	return e
}

func TestDeliveries(t *testing.T) {
	c := newClient(t)
	id, _ := c.create("tco1")
	_, placed, _, _ := c.api.SetOrder(id, OrderInput{Status: "delivered"})

	first := delivery(t, c.api, DeliveryInput{Ref: "tco1", SubjectType: "order", SubjectID: placed.ID})
	hasShape(t, "a delivery's flight", first.Flight, baseShape)
	hasShape(t, "a delivery's flight", first.Flight, summaryShape)
	if first.Event != "order.updated" || *first.Sequence != 1 || first.Flight["webhook_sequence"] != float64(1) || first.Flight["invoiced_amount"] != "64.13" ||
		first.Flight["external_reference"] != "tco1" || jsonNumber(first.Flight["id"]) != id || first.Flight["status"] != "open" ||
		dig(first.Flight["orders"].([]any)[0], "status") != "delivered" || first.Subject["type"] != "order" || first.Subject["id"] != float64(placed.ID) {
		t.Fatalf("delivery %+v", first)
	}

	second := delivery(t, c.api, DeliveryInput{Ref: id, Event: "flight.updated"})
	if second.ID == first.ID || second.Event != "flight.updated" || *second.Sequence != 2 || second.Subject["type"] != "flight" {
		t.Fatalf("each delivery has its own id and the flight's next sequence: %+v", second)
	}
	// The list shows the sequence of the last delivery planned.
	_, out := c.do(http.MethodGet, "/flights?external_references%5B%5D=tco1", nil)
	if dig(out["data"].([]any)[0], "webhook_sequence") != float64(2) {
		t.Fatalf("list %v", out)
	}

	t.Run("a sequence and an amount of one's own are for that delivery only", func(t *testing.T) {
		one := 1
		late := delivery(t, c.api, DeliveryInput{Ref: id, Sequence: &one, InvoicedAmount: "10.00"})
		if *late.Sequence != 1 || late.Flight["webhook_sequence"] != float64(1) || late.Flight["invoiced_amount"] != "10.00" {
			t.Fatalf("delivery %+v", late)
		}
		if next := delivery(t, c.api, DeliveryInput{Ref: id}); *next.Sequence != 3 || next.Flight["invoiced_amount"] != "64.13" {
			t.Fatalf("the flight's own sequence and amount should be untouched: %+v", next)
		}
	})

	t.Run("a ping names no flight", func(t *testing.T) {
		raw, pingID, err := c.api.Ping()
		var e envelope
		_ = json.Unmarshal(raw, &e)
		if err != nil || e.Event != "ping" || e.Sequence == nil || *e.Sequence != 0 || e.Flight != nil || e.ID != pingID || !strings.Contains(string(raw), `"flight":null`) {
			t.Fatalf("ping %s", raw)
		}
	})

	t.Run("refuses a flight it lacks and values that are none", func(t *testing.T) {
		minus := -1
		for want, in := range map[string]DeliveryInput{
			"no flight 404":            {Ref: "404"},
			"an amount is dollars":     {Ref: id, InvoicedAmount: "ten"},
			"a sequence cannot be neg": {Ref: id, Sequence: &minus},
		} {
			if _, _, err := c.api.Delivery(in); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%+v: %v, want %q", in, err, want)
			}
		}
		if _, _, err := New().Delivery(DeliveryInput{}); err == nil || !strings.Contains(err.Error(), "has no flight yet") {
			t.Errorf("error %v", err)
		}
	})
}

func TestSnapshotRestoreAndReset(t *testing.T) {
	c := newClient(t)
	id, _ := c.create("tco1")
	c.api.SetOrder(id, OrderInput{Status: "delivered"})
	delivery(t, c.api, DeliveryInput{Ref: id})
	_ = c.api.SetCatered("KVNY", false)
	raw, _ := json.Marshal(c.api.Snapshot())

	again := newClient(t)
	if err := again.api.Restore(raw); err != nil {
		t.Fatal(err)
	}
	_, out := again.do(http.MethodGet, "/flights/"+id, nil)
	if dig(out, "data", "invoiced_amount") != "64.13" || dig(out, "data", "webhook_sequence") != float64(1) || dig(out, "data", "external_reference") != "tco1" ||
		strings.Join(again.api.Uncatered(), " ") != "KVNY KXYZ" {
		t.Fatalf("restored %v, uncatered %v", out, again.api.Uncatered())
	}
	// Ids go on from where they were.
	if next, _ := again.create("tco2"); next == id {
		t.Fatal("a flight made after a restart reused an id")
	}
	_, later, _, _ := again.api.SetOrder(id, OrderInput{})
	if first := again.api.Flights()[1].Orders[0]; later.ID == first.ID {
		t.Fatal("an order made after a restart reused an id")
	}

	changed := 0
	again.api.OnChange = func() { changed++ }
	again.api.Reset()
	if len(again.api.Flights()) != 0 || strings.Join(again.api.Uncatered(), " ") != "KXYZ" || changed != 1 {
		t.Fatalf("after a reset: %v %v", again.api.Flights(), again.api.Uncatered())
	}
}
