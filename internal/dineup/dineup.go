// Package dineup is the slice of DineUp's catering API a charter operator's
// back office calls (beta.dineup.com/api/v1): flights (a DineUp "flight" is
// one catering order for a departure; a DineUp "order" is one flyer's part
// of it), eligibility and restaurants, and the webhook deliveries DineUp
// sends as a flight's orders change, with the amount it counts as owed
// (invoiced_amount) and the delivery's sequence (webhook_sequence).
//
// The shapes are the ones Goodwin's DineUpClient and its tests read: a
// {data} envelope, Laravel pages ({data, meta: {current_page, last_page,
// per_page, total}}) and {message, errors} for a refusal. Nothing orders
// food here, so a flyer's order and its progress come from the console
// (SetOrder), and each delivery from Delivery.
package dineup

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prefix is where the server mounts the fake; DineUp's /api/v1 follows it.
const Prefix = "/_dineup"

// site is where the links of a flight point.
const site = "https://beta.dineup.com"

// LeadTime is how far ahead a departure must be for its catering to be
// ordered: order_by is this long before the departure, and a departure
// sooner than this from now is departure_too_soon.
const LeadTime = 24 * time.Hour

// OrderStatuses are the statuses of a flyer's order (DineUp's OrderStatus):
// pending and submitted before DineUp confirms it, then upcoming and
// in_transit, and the four that end it.
var OrderStatuses = []string{"pending", "submitted", "upcoming", "in_transit", "delivered", "delivery_failed", "returned", "cancelled"}

// Payers are who pays for an order. DineUp invoices the broker only for an
// order the broker pays.
var Payers = []string{"broker", "coordinator", "flyer"}

var aircraftClasses = []string{"light_jet", "midsize", "super_midsize", "heavy_jet"}

// Restaurant is a caterer at an airport.
type Restaurant struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// restaurants cater every airport that has catering.
var restaurants = []Restaurant{{ID: 7, Name: "Sky Kitchen"}, {ID: 8, Name: "Runway Deli"}}

// Order is one flyer's part of a flight.
type Order struct {
	ID           int    `json:"id"`
	Status       string `json:"status"`
	PaidBy       string `json:"paid_by"`
	FlyerName    string `json:"flyer_name"`
	RestaurantID int    `json:"restaurant_id"`
	// Amount is the order's total in dollars, as DineUp writes money: 64.13.
	Amount string `json:"order_amount"`
}

// Flight is a catering order for one departure, as the fake keeps it.
type Flight struct {
	ID                   int      `json:"id"`
	Code                 string   `json:"code"`
	JoinCode             string   `json:"join_code"`
	Cancelled            bool     `json:"cancelled"`
	ExternalReference    *string  `json:"external_reference"`
	FlightNumber         *string  `json:"flight_number"`
	FlightDate           string   `json:"flight_date"`
	FlightTime           string   `json:"flight_time"`
	DepartureAirport     *string  `json:"departure_airport"`
	ArrivalAirport       *string  `json:"arrival_airport"`
	DeliveryAddress      *string  `json:"delivery_address"`
	DeliveryLocationName *string  `json:"delivery_location_name"`
	AircraftClass        *string  `json:"aircraft_class"`
	DurationMinutes      *int     `json:"duration_minutes"`
	CoordinatorName      *string  `json:"coordinator_name"`
	CoordinatorEmail     *string  `json:"coordinator_email"`
	CoordinatorPhone     *string  `json:"coordinator_phone"`
	Orders               []*Order `json:"orders"`
	// WebhookSequence is the sequence of the last delivery planned for the
	// flight; 0 before the first.
	WebhookSequence int `json:"webhook_sequence"`
	// LinkSends are when the coordinator link was last e-mailed, for the
	// limit of 10 an hour.
	LinkSends []time.Time `json:"link_sends,omitempty"`
}

// API keeps the flights and serves DineUp's API.
type API struct {
	mu        sync.Mutex
	flights   []*Flight
	nextID    int
	nextOrder int
	// uncatered are the airports with no catering, by upper-case code.
	uncatered map[string]bool
	now       func() time.Time
	// OnChange is called after anything changes, for persistence.
	OnChange func()
}

// New starts an empty DineUp. Every airport has catering but KXYZ.
func New() *API {
	return &API{nextID: 7001, nextOrder: 9001, uncatered: map[string]bool{"KXYZ": true}, now: time.Now}
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// --- errors

// refusal is an answer DineUp gives instead of data: {message} and, for a
// 422, the faults by field.
type refusal struct {
	status  int
	message string
	errors  map[string][]string
}

func (r *refusal) Error() string { return fmt.Sprintf("%d %s", r.status, r.message) }

func invalid(field, message string) *refusal {
	return &refusal{http.StatusUnprocessableEntity, message, map[string][]string{field: {message}}}
}

func notFound() *refusal { return &refusal{status: http.StatusNotFound, message: "Not found."} }

func (r *refusal) write(w http.ResponseWriter) {
	body := map[string]any{"message": r.message}
	if r.errors != nil {
		body["errors"] = r.errors
	}
	writeJSON(w, r.status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- the API

// ServeHTTP answers DineUp's API under Prefix: with or without /api/v1, so
// a base URL of either form works.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, Prefix), "/api/v1")
	if strings.TrimSpace(r.Header.Get("X-API-Key")) == "" {
		(&refusal{status: http.StatusUnauthorized, message: "Unauthenticated."}).write(w)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var (
		status = http.StatusOK
		data   any
		err    *refusal
	)
	switch {
	case path == "/flights" && r.Method == http.MethodPost:
		status, data, err = a.create(r)
	case path == "/flights" && r.Method == http.MethodGet:
		a.list(w, r)
		return
	case len(parts) == 2 && parts[0] == "flights" && r.Method == http.MethodGet:
		data, err = a.read(parts[1])
	case len(parts) == 2 && parts[0] == "flights" && r.Method == http.MethodPatch:
		data, err = a.update(parts[1], r)
	case len(parts) == 3 && parts[0] == "flights" && parts[2] == "send-link" && r.Method == http.MethodPost:
		data, err = a.sendLink(parts[1])
	case path == "/eligibility" && r.Method == http.MethodGet:
		data = a.eligibility(r)
	case path == "/restaurants" && r.Method == http.MethodGet:
		a.listRestaurants(w, r)
		return
	default:
		err = notFound()
	}
	if err != nil {
		// A repeated create answers 409 with the flight that has the reference.
		if err.status == http.StatusConflict && data != nil {
			writeJSON(w, err.status, map[string]any{"data": data})
			return
		}
		err.write(w)
		return
	}
	writeJSON(w, status, map[string]any{"data": data})
}

// fields is a request body's keys, each still JSON, so that a key that was
// not sent and a key sent as null differ, as PATCH needs.
type fields map[string]json.RawMessage

func readFields(r *http.Request) (fields, *refusal) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f := fields{}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return f, nil
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, &refusal{status: http.StatusUnprocessableEntity, message: "The request body is not a JSON object."}
	}
	return f, nil
}

// text reads a key that holds a string or null into dst; absent keys leave
// dst alone.
func (f fields) text(key string, dst **string) *refusal {
	raw, sent := f[key]
	if !sent {
		return nil
	}
	if string(raw) == "null" {
		*dst = nil
		return nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return invalid(key, fmt.Sprintf("The %s field must be a string.", strings.ReplaceAll(key, "_", " ")))
	}
	*dst = &v
	return nil
}

var (
	airportCode = regexp.MustCompile(`^[A-Za-z0-9]{3,4}$`)
	datePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	timePattern = regexp.MustCompile(`^\d{2}:\d{2}$`)
)

// knownAirport reports whether DineUp knows an airport: any ICAO or IATA
// code but ZZZZ, ICAO's own code for a place without one.
func knownAirport(code string) bool {
	return airportCode.MatchString(code) && !strings.EqualFold(code, "ZZZZ")
}

// findable reports whether DineUp can geocode a delivery address: any but
// one that names Nowhere.
func findable(address string) bool {
	return !strings.Contains(strings.ToLower(address), "nowhere")
}

// apply sets the flight details and coordinator fields a create or an
// update sent, refusing what DineUp refuses.
func (f fields) apply(flight *Flight) *refusal {
	next := *flight
	for key, dst := range map[string]**string{
		"flight_number": &next.FlightNumber, "departure_airport": &next.DepartureAirport, "arrival_airport": &next.ArrivalAirport,
		"delivery_address": &next.DeliveryAddress, "delivery_location_name": &next.DeliveryLocationName, "aircraft_class": &next.AircraftClass,
		"coordinator_name": &next.CoordinatorName, "coordinator_email": &next.CoordinatorEmail, "coordinator_phone": &next.CoordinatorPhone,
	} {
		if err := f.text(key, dst); err != nil {
			return err
		}
	}
	for key, code := range map[string]*string{"departure_airport": next.DepartureAirport, "arrival_airport": next.ArrivalAirport} {
		if _, sent := f[key]; sent && code != nil && !knownAirport(*code) {
			return invalid(key, "The selected "+strings.ReplaceAll(key, "_", " ")+" is invalid.")
		}
	}
	if _, sent := f["delivery_address"]; sent && next.DeliveryAddress != nil && !findable(*next.DeliveryAddress) {
		return invalid("delivery_address", "The delivery address could not be found.")
	}
	if _, sent := f["aircraft_class"]; sent && next.AircraftClass != nil && !slices.Contains(aircraftClasses, *next.AircraftClass) {
		return invalid("aircraft_class", "The selected aircraft class is invalid.")
	}
	if _, sent := f["coordinator_email"]; sent && next.CoordinatorEmail != nil && !strings.Contains(*next.CoordinatorEmail, "@") {
		return invalid("coordinator_email", "The coordinator email field must be a valid email address.")
	}
	if raw, sent := f["duration_minutes"]; sent {
		next.DurationMinutes = nil
		if string(raw) != "null" {
			var n int
			if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
				return invalid("duration_minutes", "The duration minutes field must be an integer.")
			}
			next.DurationMinutes = &n
		}
	}
	// The date and the time of the departure travel together.
	_, hasDate := f["flight_date"]
	_, hasTime := f["flight_time"]
	if hasDate != hasTime {
		return invalid(map[bool]string{true: "flight_time", false: "flight_date"}[hasDate], "The flight date and the flight time are sent together.")
	}
	if hasDate {
		var date, clock string
		if err := json.Unmarshal(f["flight_date"], &date); err != nil || !datePattern.MatchString(date) {
			return invalid("flight_date", "The flight date field must match the format Y-m-d.")
		}
		if err := json.Unmarshal(f["flight_time"], &clock); err != nil || !timePattern.MatchString(clock) {
			return invalid("flight_time", "The flight time field must match the format H:i.")
		}
		if _, err := time.Parse("2006-01-02 15:04", date+" "+clock); err != nil {
			return invalid("flight_date", "The flight date field must be a valid date.")
		}
		next.FlightDate, next.FlightTime = date, clock
	}
	*flight = next
	return nil
}

// create answers POST /flights: 201 with the new flight, or 409 with the
// live flight that already has the external reference.
func (a *API) create(r *http.Request) (int, any, *refusal) {
	f, bad := readFields(r)
	if bad != nil {
		return 0, nil, bad
	}
	flight := &Flight{Orders: []*Order{}}
	if err := f.text("external_reference", &flight.ExternalReference); err != nil {
		return 0, nil, err
	}
	if err := f.apply(flight); err != nil {
		return 0, nil, err
	}
	a.mu.Lock()
	if ref := flight.ExternalReference; ref != nil {
		// A cancel frees the reference.
		for _, other := range a.flights {
			if !other.Cancelled && other.ExternalReference != nil && *other.ExternalReference == *ref {
				data := a.resource(other)
				a.mu.Unlock()
				return 0, data, &refusal{status: http.StatusConflict, message: "A flight with this external reference already exists."}
			}
		}
	}
	flight.ID = a.nextID
	a.nextID++
	flight.Code, flight.JoinCode = newCode(), newCode()
	a.flights = append(a.flights, flight)
	data := a.resource(flight)
	a.mu.Unlock()
	a.changed()
	return http.StatusCreated, data, nil
}

func (a *API) read(id string) (any, *refusal) {
	a.mu.Lock()
	defer a.mu.Unlock()
	flight := a.byID(id)
	if flight == nil {
		return nil, notFound()
	}
	return a.resource(flight), nil
}

// update answers PATCH /flights/{flight}: only the keys sent change, and
// {"status": "cancelled"} cancels the flight and its unfinished orders,
// which cannot be undone and may be repeated.
func (a *API) update(id string, r *http.Request) (any, *refusal) {
	f, bad := readFields(r)
	if bad != nil {
		return nil, bad
	}
	a.mu.Lock()
	flight := a.byID(id)
	if flight == nil {
		a.mu.Unlock()
		return nil, notFound()
	}
	if raw, sent := f["status"]; sent {
		var status string
		if err := json.Unmarshal(raw, &status); err != nil || status != "cancelled" {
			a.mu.Unlock()
			return nil, invalid("status", "The selected status is invalid.")
		}
	}
	if err := f.apply(flight); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if _, sent := f["status"]; sent && !flight.Cancelled {
		flight.Cancelled = true
		for _, o := range flight.Orders {
			if !ended(o.Status) {
				o.Status = "cancelled"
			}
		}
	}
	data := a.resource(flight)
	a.mu.Unlock()
	a.changed()
	return data, nil
}

// sendLink answers POST /flights/{flight}/send-link: the coordinator is
// e-mailed the flight's link, at most 10 times an hour.
func (a *API) sendLink(id string) (any, *refusal) {
	a.mu.Lock()
	flight := a.byID(id)
	if flight == nil {
		a.mu.Unlock()
		return nil, notFound()
	}
	if flight.CoordinatorEmail == nil || *flight.CoordinatorEmail == "" {
		a.mu.Unlock()
		return nil, &refusal{status: http.StatusUnprocessableEntity, message: "The flight has no coordinator e-mail."}
	}
	hourAgo := a.now().Add(-time.Hour)
	flight.LinkSends = slices.DeleteFunc(flight.LinkSends, func(t time.Time) bool { return t.Before(hourAgo) })
	if len(flight.LinkSends) >= 10 {
		a.mu.Unlock()
		return nil, &refusal{status: http.StatusTooManyRequests, message: "Too Many Attempts."}
	}
	flight.LinkSends = append(flight.LinkSends, a.now())
	a.mu.Unlock()
	a.changed()
	return map[string]any{"sent": true}, nil
}

// maxIDs is DineUp's maximum of ids[] or external_references[] in one call.
const maxIDs = 100

// list answers GET /flights: the flights with one of external_references[]
// or ids[] (all of them without either), a page at a time.
func (a *API) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	references, ids := q["external_references[]"], q["ids[]"]
	for key, values := range map[string][]string{"external_references": references, "ids": ids} {
		if len(values) > maxIDs {
			invalid(key, fmt.Sprintf("The %s field must not have more than %d items.", strings.ReplaceAll(key, "_", " "), maxIDs)).write(w)
			return
		}
	}
	a.mu.Lock()
	rows := []any{}
	for _, flight := range a.flights {
		if len(references) > 0 && (flight.ExternalReference == nil || !slices.Contains(references, *flight.ExternalReference)) {
			continue
		}
		if len(ids) > 0 && !slices.Contains(ids, strconv.Itoa(flight.ID)) {
			continue
		}
		rows = append(rows, a.summary(flight))
	}
	a.mu.Unlock()
	writePage(w, r, rows)
}

func (a *API) listRestaurants(w http.ResponseWriter, r *http.Request) {
	rows := []any{}
	for _, restaurant := range a.restaurantsAt(r.URL.Query().Get("airport")) {
		rows = append(rows, restaurant)
	}
	writePage(w, r, rows)
}

// writePage answers one Laravel page of rows: per_page of them (25 unless
// given, 100 at most), with the page counts in meta.
func writePage(w http.ResponseWriter, r *http.Request, rows []any) {
	q := r.URL.Query()
	perPage, page := 25, 1
	if n, err := strconv.Atoi(q.Get("per_page")); err == nil && n > 0 {
		perPage = min(n, 100)
	}
	if n, err := strconv.Atoi(q.Get("page")); err == nil && n > 0 {
		page = n
	}
	last := max(1, (len(rows)+perPage-1)/perPage)
	start := min((page-1)*perPage, len(rows))
	end := min(start+perPage, len(rows))
	writeJSON(w, http.StatusOK, map[string]any{
		"data": rows[start:end],
		"meta": map[string]any{"current_page": page, "last_page": last, "per_page": perPage, "total": len(rows)},
	})
}

// restaurantsAt are the caterers at an airport: none where DineUp does not
// know the airport or has no catering.
func (a *API) restaurantsAt(code string) []Restaurant {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restaurantsAtLocked(code)
}

func (a *API) restaurantsAtLocked(code string) []Restaurant {
	if !knownAirport(code) || a.uncatered[strings.ToUpper(code)] {
		return []Restaurant{}
	}
	return restaurants
}

// minuteFormat is how the eligibility answer writes a time on the
// departure airport's clock.
const minuteFormat = "2006-01-02T15:04"

// eligibility answers GET /eligibility with DineUp's documented reasons:
// unknown_airport, no_catering, delivery_address_not_found and
// departure_too_soon. Not eligible is a normal answer.
func (a *API) eligibility(r *http.Request) any {
	q := r.URL.Query()
	departure := q.Get("departure_airport")
	reasons := []any{}
	reason := func(code, message string) {
		reasons = append(reasons, map[string]string{"code": code, "message": message})
	}
	out := map[string]any{
		"warnings": []any{}, "departure_airport": nil, "arrival_airport": nil, "restaurant_count": 0,
		"delivery_address": nil, "earliest_departure": nil, "departs_at": nil, "order_by": nil,
	}
	caterers := a.restaurantsAt(departure)
	switch {
	case !knownAirport(departure):
		reason("unknown_airport", "We do not know this departure airport.")
	case len(caterers) == 0:
		out["departure_airport"] = airportRef(&departure)
		reason("no_catering", "No catering is available at this airport.")
	default:
		out["departure_airport"] = airportRef(&departure)
		out["restaurant_count"] = len(caterers)
	}
	if arrival := q.Get("arrival_airport"); knownAirport(arrival) {
		out["arrival_airport"] = airportRef(&arrival)
	}
	// Without an airport or a caterer there is nothing to examine the
	// address and the time against.
	if len(reasons) == 0 {
		if address := q.Get("delivery_address"); address != "" {
			if findable(address) {
				out["delivery_address"] = address
			} else {
				reason("delivery_address_not_found", "We could not find the delivery address.")
			}
		}
		earliest := a.now().UTC().Add(LeadTime)
		out["earliest_departure"] = earliest.Format(minuteFormat)
		if date := q.Get("flight_date"); date != "" {
			clock := q.Get("flight_time")
			if clock == "" {
				clock = "00:00"
			}
			if departs, err := time.Parse("2006-01-02 15:04", date+" "+clock); err == nil {
				out["departs_at"] = departs.Format(minuteFormat)
				out["order_by"] = departs.Add(-LeadTime).Format(minuteFormat)
				if departs.Before(earliest) {
					reason("departure_too_soon", "The departure is too soon to arrange catering.")
				}
			}
		}
	}
	out["eligible"], out["reasons"] = len(reasons) == 0, reasons
	return out
}

// --- shapes

// airportRef is an airport as a flight names it. The id is made from the
// code, so the same airport always has the same one.
func airportRef(code *string) any {
	if code == nil || *code == "" {
		return nil
	}
	upper := strings.ToUpper(*code)
	id := 0
	for _, c := range upper {
		id = id*37 + int(c)
	}
	ref := map[string]any{"id": id % 100000, "icao_code": nil, "iata_code": nil, "name": upper + " Airport"}
	if len(upper) == 4 {
		ref["icao_code"] = upper
		if upper[0] == 'K' {
			ref["iata_code"] = upper[1:]
		}
	} else {
		ref["iata_code"] = upper
	}
	return ref
}

// label is a status as DineUp shows it: In transit.
func label(status string) string {
	words := strings.ReplaceAll(status, "_", " ")
	if words == "" {
		return ""
	}
	return strings.ToUpper(words[:1]) + words[1:]
}

func ended(status string) bool {
	return slices.Contains([]string{"delivered", "delivery_failed", "returned", "cancelled"}, status)
}

// missing names the details a flight still lacks before it takes orders.
func (f *Flight) missing() []string {
	out := []string{}
	if f.DepartureAirport == nil {
		out = append(out, "departure_airport")
	}
	if f.FlightDate == "" {
		out = append(out, "flight_date")
	}
	if f.DeliveryAddress == nil {
		out = append(out, "delivery_address")
	}
	return out
}

// status is whether the flight takes orders: pending until it has every
// required detail, then open; cancelled for good.
func (f *Flight) status() string {
	switch {
	case f.Cancelled:
		return "cancelled"
	case len(f.missing()) > 0:
		return "pending"
	}
	return "open"
}

// cateringStatus is DineUp's rollup of the delivery progress.
func (f *Flight) cateringStatus() string {
	if f.Cancelled {
		return "cancelled"
	}
	if len(f.missing()) > 0 {
		return "awaiting_details"
	}
	live, delivered := 0, 0
	inTransit, unconfirmed, attention := false, false, false
	for _, o := range f.Orders {
		switch o.Status {
		case "cancelled":
			continue
		case "delivery_failed", "returned":
			attention = true
		case "delivered":
			delivered++
		case "in_transit":
			inTransit = true
		case "pending", "submitted":
			unconfirmed = true
		}
		live++
	}
	switch {
	case live == 0, unconfirmed:
		return "awaiting_orders"
	case attention:
		return "needs_attention"
	case delivered == live:
		return "complete"
	case inTransit:
		return "in_transit"
	}
	return "scheduled"
}

// InvoicedAmount is what DineUp counts as owed by the broker for the
// flight, in dollars: the orders the broker pays that DineUp confirmed and
// that were not cancelled. A failed or returned delivery still counts.
func (f *Flight) InvoicedAmount() string {
	cents := 0
	for _, o := range f.Orders {
		if o.PaidBy != "broker" || slices.Contains([]string{"pending", "submitted", "cancelled"}, o.Status) {
			continue
		}
		cents += centsOf(o.Amount)
	}
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

var amountPattern = regexp.MustCompile(`^\d{1,13}\.\d{2}$`)

func centsOf(amount string) int {
	whole, fraction, _ := strings.Cut(amount, ".")
	w, _ := strconv.Atoi(whole)
	c, _ := strconv.Atoi(fraction)
	return w*100 + c
}

func (f *Flight) departsAt() any {
	if f.FlightDate == "" {
		return nil
	}
	return f.FlightDate + "T" + f.FlightTime + ":00+00:00"
}

func (f *Flight) arrivesAt() any {
	if f.FlightDate == "" || f.DurationMinutes == nil {
		return nil
	}
	departs, err := time.Parse("2006-01-02 15:04", f.FlightDate+" "+f.FlightTime)
	if err != nil {
		return nil
	}
	return departs.Add(time.Duration(*f.DurationMinutes) * time.Minute).Format("2006-01-02T15:04:05+00:00")
}

func (a *API) orderJSON(o *Order) map[string]any {
	return map[string]any{
		"id": o.ID, "status": o.Status, "status_label": label(o.Status), "is_complete": true, "missing": []string{},
		"payment_status": nil, "paid_by": o.PaidBy, "flyer_name": o.FlyerName, "flyer_email": nil, "flyer_phone": nil,
		"restaurant_id": o.RestaurantID, "restrictions": []any{}, "coordinator_note": nil, "order_amount": o.Amount,
		"products": []any{map[string]any{"product_id": 1, "name": "Catering", "price": o.Amount, "quantity": 1}},
	}
}

// base is what a full flight and a flight in a list both have, with the
// two charge keys.
func (a *API) base(f *Flight) map[string]any {
	orders := make([]any, len(f.Orders))
	for i, o := range f.Orders {
		orders[i] = a.orderJSON(o)
	}
	return map[string]any{
		"id": f.ID, "status": f.status(), "status_label": label(f.status()), "catering_status": f.cateringStatus(),
		"flight_number": f.FlightNumber, "departs_at": f.departsAt(), "arrives_at": f.arrivesAt(), "duration_minutes": f.DurationMinutes,
		"aircraft_class": f.AircraftClass, "departure_airport": airportRef(f.DepartureAirport), "arrival_airport": airportRef(f.ArrivalAirport),
		"delivery_address": f.DeliveryAddress, "delivery_location_name": f.DeliveryLocationName, "coordinator_name": f.CoordinatorName,
		"external_reference": f.ExternalReference, "orders": orders, "broker_id": 1, "access": "owned",
		"invoiced_amount": f.InvoicedAmount(), "webhook_sequence": f.WebhookSequence,
	}
}

// summary is a flight in the GET /flights list and in a webhook delivery
// (FlightSummaryResource).
func (a *API) summary(f *Flight) map[string]any {
	out := a.base(f)
	out["order_count"] = len(f.Orders)
	return out
}

// resource is a flight as GET, POST and PATCH answer it (FlightResource),
// codes and links included.
func (a *API) resource(f *Flight) map[string]any {
	out := a.base(f)
	missing := f.missing()
	caterers := []Restaurant{}
	if f.DepartureAirport != nil {
		caterers = a.restaurantsAtLocked(*f.DepartureAirport)
	}
	for k, v := range map[string]any{
		"code": f.Code, "join_code": f.JoinCode, "is_complete": len(missing) == 0, "missing": missing,
		"coordinator_email": f.CoordinatorEmail, "coordinator_phone": f.CoordinatorPhone, "alcohol_enabled": false, "external_notes": nil,
		"restrictions": []any{}, "restaurants": caterers,
		"links": map[string]any{"link": site + "/f/" + f.Code, "join_link": site + "/j/" + f.JoinCode, "tracking_url": site + "/f/" + f.Code + "/track"},
	} {
		out[k] = v
	}
	return out
}

func (a *API) byID(id string) *Flight {
	for _, f := range a.flights {
		if strconv.Itoa(f.ID) == id {
			return f
		}
	}
	return nil
}

// find is the flight ref names: an id, an external reference (the newest
// flight that has it), or the newest flight for "" and "latest".
func (a *API) find(ref string) *Flight {
	if ref == "" || ref == "latest" {
		if len(a.flights) == 0 {
			return nil
		}
		return a.flights[len(a.flights)-1]
	}
	if f := a.byID(ref); f != nil {
		return f
	}
	for i := len(a.flights) - 1; i >= 0; i-- {
		if r := a.flights[i].ExternalReference; r != nil && *r == ref {
			return a.flights[i]
		}
	}
	return nil
}

func noFlight(ref string) error {
	if ref == "" || ref == "latest" {
		return errors.New("the local DineUp has no flight yet: the code makes one with POST /flights")
	}
	return fmt.Errorf("no flight %s in the local DineUp (an id or an external reference)", ref)
}

// --- the console

// FlightView is a flight for the console's listings.
type FlightView struct {
	ID                int      `json:"id"`
	ExternalReference string   `json:"externalReference"`
	Status            string   `json:"status"`
	CateringStatus    string   `json:"cateringStatus"`
	DepartureAirport  string   `json:"departureAirport"`
	DepartsAt         string   `json:"departsAt"`
	InvoicedAmount    string   `json:"invoicedAmount"`
	WebhookSequence   int      `json:"webhookSequence"`
	Orders            []*Order `json:"orders"`
}

func view(f *Flight) FlightView {
	v := FlightView{ID: f.ID, Status: f.status(), CateringStatus: f.cateringStatus(), InvoicedAmount: f.InvoicedAmount(), WebhookSequence: f.WebhookSequence, Orders: []*Order{}}
	if f.ExternalReference != nil {
		v.ExternalReference = *f.ExternalReference
	}
	if f.DepartureAirport != nil {
		v.DepartureAirport = *f.DepartureAirport
	}
	if f.FlightDate != "" {
		v.DepartsAt = f.FlightDate + " " + f.FlightTime
	}
	for _, o := range f.Orders {
		c := *o
		v.Orders = append(v.Orders, &c)
	}
	return v
}

// Flights lists the flights, newest first.
func (a *API) Flights() []FlightView {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []FlightView{}
	for i := len(a.flights) - 1; i >= 0; i-- {
		out = append(out, view(a.flights[i]))
	}
	return out
}

// Uncatered lists the airports with no catering.
func (a *API) Uncatered() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.uncatered))
	for code := range a.uncatered {
		out = append(out, code)
	}
	slices.Sort(out)
	return out
}

// SetCatered says whether an airport has catering.
func (a *API) SetCatered(code string, catered bool) error {
	if !knownAirport(code) {
		return fmt.Errorf("%q is not an airport code (ICAO or IATA)", code)
	}
	a.mu.Lock()
	if catered {
		delete(a.uncatered, strings.ToUpper(code))
	} else {
		a.uncatered[strings.ToUpper(code)] = true
	}
	a.mu.Unlock()
	a.changed()
	return nil
}

// OrderInput is a flyer's order to add to a flight or, with ID, to change.
// Empty fields keep what the order has; a new order is the broker's, for
// $64.13, upcoming.
type OrderInput struct {
	ID        int
	Status    string
	Amount    string
	PaidBy    string
	FlyerName string
}

// SetOrder adds a flyer's order to the flight ref names, or changes one,
// as the flyers and the caterer do at DineUp. created says which.
func (a *API) SetOrder(ref string, in OrderInput) (flight FlightView, order Order, created bool, err error) {
	if in.Status != "" && !slices.Contains(OrderStatuses, in.Status) {
		return flight, order, false, fmt.Errorf("an order's status is one of %s, not %q", strings.Join(OrderStatuses, ", "), in.Status)
	}
	if in.PaidBy != "" && !slices.Contains(Payers, in.PaidBy) {
		return flight, order, false, fmt.Errorf("an order is paid by one of %s, not %q", strings.Join(Payers, ", "), in.PaidBy)
	}
	if in.Amount != "" && !amountPattern.MatchString(in.Amount) {
		return flight, order, false, fmt.Errorf("an amount is dollars with two decimals (64.13), not %q", in.Amount)
	}
	a.mu.Lock()
	f := a.find(ref)
	if f == nil {
		a.mu.Unlock()
		return flight, order, false, noFlight(ref)
	}
	var o *Order
	if in.ID != 0 {
		for _, candidate := range f.Orders {
			if candidate.ID == in.ID {
				o = candidate
			}
		}
		if o == nil {
			a.mu.Unlock()
			return flight, order, false, fmt.Errorf("flight %d has no order %d", f.ID, in.ID)
		}
	} else {
		o = &Order{ID: a.nextOrder, Status: "upcoming", Amount: "64.13", PaidBy: "broker", FlyerName: "Pat Flyer", RestaurantID: restaurants[0].ID}
		a.nextOrder++
		f.Orders = append(f.Orders, o)
		created = true
	}
	o.Status, o.Amount = orDefault(in.Status, o.Status), orDefault(in.Amount, o.Amount)
	o.PaidBy, o.FlyerName = orDefault(in.PaidBy, o.PaidBy), orDefault(in.FlyerName, o.FlyerName)
	flight, order = view(f), *o
	a.mu.Unlock()
	a.changed()
	return flight, order, created, nil
}

// DeliveryInput describes one webhook delivery about a flight. Ref is the
// flight (an id, an external reference, or the newest). Event is DineUp's
// name for what changed (order.updated by default). Sequence and
// InvoicedAmount, when set, replace the flight's own in this delivery only,
// to send one out of order or with another amount; otherwise the delivery
// takes the flight's next sequence.
type DeliveryInput struct {
	Ref            string
	Event          string
	Sequence       *int
	InvoicedAmount string
	// SubjectType and SubjectID name what changed: an order or the flight.
	SubjectType string
	SubjectID   int
}

// Delivery builds the body of a webhook delivery: {id, event, occurred_at,
// sequence, subject, changed, flight}, the flight as GET /flights lists it.
// It returns the delivery's id, which the DineUp-Delivery header repeats.
func (a *API) Delivery(in DeliveryInput) (body []byte, deliveryID string, err error) {
	if in.InvoicedAmount != "" && !amountPattern.MatchString(in.InvoicedAmount) {
		return nil, "", fmt.Errorf("an amount is dollars with two decimals (64.13), not %q", in.InvoicedAmount)
	}
	if in.Sequence != nil && *in.Sequence < 0 {
		return nil, "", errors.New("a sequence cannot be negative")
	}
	a.mu.Lock()
	f := a.find(in.Ref)
	if f == nil {
		a.mu.Unlock()
		return nil, "", noFlight(in.Ref)
	}
	sequence := f.WebhookSequence + 1
	if in.Sequence != nil {
		sequence = *in.Sequence
	} else {
		f.WebhookSequence = sequence
	}
	flight := a.summary(f)
	flight["webhook_sequence"] = sequence
	if in.InvoicedAmount != "" {
		flight["invoiced_amount"] = in.InvoicedAmount
	}
	subject := map[string]any{"type": "flight", "id": f.ID}
	if in.SubjectType != "" {
		subject = map[string]any{"type": in.SubjectType, "id": in.SubjectID}
	}
	a.mu.Unlock()
	if in.Sequence == nil {
		a.changed()
	}
	return a.envelope(orDefault(in.Event, "order.updated"), sequence, subject, flight)
}

// Ping builds the body of a test delivery: no flight, sequence 0.
func (a *API) Ping() (body []byte, deliveryID string, err error) {
	return a.envelope("ping", 0, nil, nil)
}

func (a *API) envelope(event string, sequence int, subject, flight map[string]any) ([]byte, string, error) {
	id := newUUID()
	body := map[string]any{
		"id": id, "event": event, "occurred_at": a.now().UTC().Format("2006-01-02T15:04:05Z"), "sequence": sequence,
		"flight": nil,
	}
	if flight != nil {
		body["flight"], body["subject"], body["changed"] = flight, subject, []string{"invoiced_amount"}
	}
	raw, err := json.Marshal(body)
	return raw, id, err
}

// --- persistence

type snapshot struct {
	Flights   []*Flight `json:"flights"`
	NextID    int       `json:"nextId"`
	NextOrder int       `json:"nextOrder"`
	Uncatered []string  `json:"uncatered"`
}

// Snapshot is what survives a restart.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	uncatered := make([]string, 0, len(a.uncatered))
	for code := range a.uncatered {
		uncatered = append(uncatered, code)
	}
	slices.Sort(uncatered)
	raw, _ := json.Marshal(snapshot{a.flights, a.nextID, a.nextOrder, uncatered})
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, f := range s.Flights {
		if f.Orders == nil {
			f.Orders = []*Order{}
		}
	}
	a.flights = s.Flights
	a.nextID, a.nextOrder = max(s.NextID, a.nextID), max(s.NextOrder, a.nextOrder)
	if s.Uncatered != nil {
		a.uncatered = map[string]bool{}
		for _, code := range s.Uncatered {
			a.uncatered[code] = true
		}
	}
	return nil
}

// Reset forgets every flight and gives every airport but KXYZ its catering
// back.
func (a *API) Reset() {
	a.mu.Lock()
	fresh := New()
	a.flights, a.nextID, a.nextOrder, a.uncatered = nil, fresh.nextID, fresh.nextOrder, fresh.uncatered
	a.mu.Unlock()
	a.changed()
}

func newCode() string {
	raw := make([]byte, 6)
	_, _ = rand.Read(raw)
	return strings.ToUpper(hex.EncodeToString(raw))
}

// newUUID is a version 4 UUID, as DineUp's delivery ids are.
func newUUID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
