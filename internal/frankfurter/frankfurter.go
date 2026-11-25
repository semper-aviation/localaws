// Package frankfurter is Frankfurter's exchange-rate API (api.frankfurter.dev,
// the European Central Bank's daily reference rates) with a rate table that
// never moves, so a price converted today converts the same tomorrow.
//
// It answers what the live v1 API answered on 2026-11-25:
//
//	GET /v1/latest?base=USD&symbols=GBP,EUR
//	  {"amount":1.0,"base":"USD","date":"2026-11-25","rates":{"EUR":0.91449,"GBP":0.76571}}
//	GET /v1/2026-10-31?base=USD   the same table, dated the working day asked for (or the one before)
//	GET /v1/currencies            {"AUD":"Australian Dollar", …}
//
// base (or from) defaults to EUR, symbols (or to) to every other currency;
// codes are read in any case. An unknown base, or symbols none of which is a
// currency, is 404 {"message":"not found"}; symbols naming only the base is
// 422 {"message":"bad currency pair"}; an amount that is not a number 422
// {"message":"invalid amount"}; a date that is none 422 {"message":"invalid
// date"}; a date before the ECB's first rates (1999-01-04) or after today
// 404. No key is needed, as with the live service.
package frankfurter

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Prefix is where the server mounts the fake; the API's /v1 follows it.
const Prefix = "/_frankfurter"

// TableDate is the day the live service published the rates in the table.
const TableDate = "2026-11-25"

// unitsPerUSD is the table: units of each currency per 1 US dollar, as
// /v1/latest?base=USD answered on TableDate. Every other pair is derived
// from it.
var unitsPerUSD = map[string]float64{
	"USD": 1,
	"AUD": 1.5221, "BRL": 5.9013, "CAD": 1.4258, "CHF": 0.83082, "CNY": 6.6757, "CZK": 22.346, "DKK": 6.8352,
	"EUR": 0.91449, "GBP": 0.76571, "HKD": 7.838, "HUF": 341.51, "IDR": 18341, "ILS": 3.3789, "INR": 92.24,
	"ISK": 125.47, "JPY": 159.32, "KRW": 1345.4, "MXN": 19.7, "MYR": 4.1195, "NOK": 9.8562, "NZD": 1.8332,
	"PHP": 63.61, "PLN": 4.0969, "RON": 4.8861, "SEK": 10.2775, "SGD": 1.2921, "THB": 34.13, "TRY": 50.678,
	"ZAR": 17.6968,
}

// names are the currencies as /v1/currencies lists them.
var names = map[string]string{
	"AUD": "Australian Dollar", "BRL": "Brazilian Real", "CAD": "Canadian Dollar", "CHF": "Swiss Franc",
	"CNY": "Chinese Renminbi Yuan", "CZK": "Czech Koruna", "DKK": "Danish Krone", "EUR": "Euro",
	"GBP": "British Pound", "HKD": "Hong Kong Dollar", "HUF": "Hungarian Forint", "IDR": "Indonesian Rupiah",
	"ILS": "Israeli New Shekel", "INR": "Indian Rupee", "ISK": "Icelandic Króna", "JPY": "Japanese Yen",
	"KRW": "South Korean Won", "MXN": "Mexican Peso", "MYR": "Malaysian Ringgit", "NOK": "Norwegian Krone",
	"NZD": "New Zealand Dollar", "PHP": "Philippine Peso", "PLN": "Polish Złoty", "RON": "Romanian Leu",
	"SEK": "Swedish Krona", "SGD": "Singapore Dollar", "THB": "Thai Baht", "TRY": "Turkish Lira",
	"USD": "United States Dollar", "ZAR": "South African Rand",
}

// firstDate is the first day the ECB published reference rates.
var firstDate = time.Date(1999, 1, 4, 0, 0, 0, 0, time.UTC)

const dateFormat = "2006-01-02"

// API serves the fixed table.
type API struct {
	// Now is the clock "latest" is dated by; time.Now when nil.
	Now func() time.Time
}

// New returns the fake.
func New() *API { return &API{} }

func (a *API) today() time.Time {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	y, m, d := now().UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Rate is how many units of currency one unit of base buys, rounded as the
// live service rounds; ok is false for a code the table lacks.
func Rate(base, currency string) (rate float64, ok bool) {
	b, okBase := unitsPerUSD[strings.ToUpper(base)]
	c, okCurrency := unitsPerUSD[strings.ToUpper(currency)]
	if !okBase || !okCurrency {
		return 0, false
	}
	return round(c / b), true
}

// ServeHTTP answers /v1/latest, /v1/{date} and /v1/currencies under Prefix.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, Prefix), "/")
	version, rest, _ := strings.Cut(path, "/")
	if version != "v1" || rest == "" || strings.Contains(rest, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"status": 404, "message": "not found"})
		return
	}
	if rest == "currencies" {
		writeJSON(w, http.StatusOK, names)
		return
	}
	date := a.today()
	if rest != "latest" {
		asked, err := time.Parse(dateFormat, rest)
		if err != nil {
			status, message := http.StatusUnprocessableEntity, "invalid date"
			if strings.Contains(rest, "..") {
				// A time series (2026-01-01..2026-01-31) is not served.
				status, message = http.StatusNotFound, "not found"
			}
			writeMessage(w, status, message)
			return
		}
		if asked.Before(firstDate) || asked.After(date) {
			writeMessage(w, http.StatusNotFound, "not found")
			return
		}
		date = asked
	}
	q := r.URL.Query()
	amount := 1.0
	if raw := q.Get("amount"); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsInf(v, 0) || math.IsNaN(v) {
			writeMessage(w, http.StatusUnprocessableEntity, "invalid amount")
			return
		}
		amount = v
	}
	base := strings.ToUpper(first(q.Get("base"), q.Get("from"), "EUR"))
	perBase, ok := unitsPerUSD[base]
	if !ok {
		writeMessage(w, http.StatusNotFound, "not found")
		return
	}
	rates := map[string]float64{}
	if symbols := first(q.Get("symbols"), q.Get("to")); symbols != "" {
		onlyBase := false
		for _, s := range strings.Split(symbols, ",") {
			s = strings.ToUpper(strings.TrimSpace(s))
			if s == base {
				onlyBase = true
				continue
			}
			// A code the table lacks is left out, as the live service does.
			if per, ok := unitsPerUSD[s]; ok {
				rates[s] = round(amount * per / perBase)
			}
		}
		if len(rates) == 0 {
			if onlyBase {
				writeMessage(w, http.StatusUnprocessableEntity, "bad currency pair")
			} else {
				writeMessage(w, http.StatusNotFound, "not found")
			}
			return
		}
	} else {
		for s, per := range unitsPerUSD {
			if s != base {
				rates[s] = round(amount * per / perBase)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"amount": decimal(amount),
		"base":   base,
		"date":   workingDay(date).Format(dateFormat),
		"rates":  rates,
	})
}

// workingDay is day, or the Friday before a Saturday or Sunday: the ECB
// publishes no rates at the weekend, so the live service answers the last
// working day's.
func workingDay(day time.Time) time.Time {
	switch day.Weekday() {
	case time.Saturday:
		return day.AddDate(0, 0, -1)
	case time.Sunday:
		return day.AddDate(0, 0, -2)
	}
	return day
}

// round keeps the decimals the live service keeps for a value's size:
// 18341, 1345.4, 63.61, 1.5221, 0.83082.
func round(v float64) float64 {
	places := 6
	switch {
	case v > 5000:
		places = 0
	case v > 80:
		places = 2
	case v > 20:
		places = 3
	case v > 1:
		places = 4
	case v > 0.0001:
		places = 5
	}
	scale := math.Pow(10, float64(places))
	return math.Round(v*scale) / scale
}

// decimal writes a number with a decimal point, as the live service writes
// amount (1.0, not 1).
type decimal float64

func (d decimal) MarshalJSON() ([]byte, error) {
	s := strconv.FormatFloat(float64(d), 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return []byte(s), nil
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func writeMessage(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
