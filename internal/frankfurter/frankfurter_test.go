package frankfurter

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

type answer struct {
	Amount  float64            `json:"amount"`
	Base    string             `json:"base"`
	Date    string             `json:"date"`
	Rates   map[string]float64 `json:"rates"`
	Message string             `json:"message"`
}

// wednesday is the clock the tests run on: 2026-11-25, a working day.
var wednesday = time.Date(2026, 11, 25, 9, 30, 0, 0, time.UTC)

// get asks the fake as an HTTP client does, with the path after the mount.
func get(t *testing.T, now time.Time, path string) (int, answer, string) {
	t.Helper()
	a := New()
	a.Now = func() time.Time { return now }
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Prefix+path, nil))
	var out answer
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s answered %d %q: %v", path, w.Code, w.Body.String(), err)
	}
	return w.Code, out, w.Body.String()
}

// The request Goodwin's MarketRateService makes, and what it then checks:
// 200, base USD, a YYYY-MM-DD date, and a positive rate for each currency.
func TestLatestForUSDAnswersEverySymbolAsked(t *testing.T) {
	code, out, raw := get(t, wednesday, "/v1/latest?base=USD&symbols=GBP,EUR,AUD,CHF,JPY,CAD")
	if code != 200 || out.Base != "USD" || out.Amount != 1 {
		t.Fatalf("%d %+v", code, out)
	}
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(out.Date) || out.Date != "2026-11-25" {
		t.Fatalf("date %q, want today's", out.Date)
	}
	want := map[string]float64{"AUD": 1.5221, "CAD": 1.4258, "CHF": 0.83082, "EUR": 0.91449, "GBP": 0.76571, "JPY": 159.32}
	if len(out.Rates) != len(want) {
		t.Fatalf("rates %v", out.Rates)
	}
	for currency, rate := range want {
		if out.Rates[currency] != rate {
			t.Errorf("%s = %v, want %v", currency, out.Rates[currency], rate)
		}
	}
	// The live service writes the amount with its decimal point.
	if !strings.HasPrefix(raw, `{"amount":1.0,"base":"USD","date":"2026-11-25","rates":{"AUD":1.5221,`) {
		t.Errorf("body %s", raw)
	}
}

func TestRatesAreTheSameEveryDay(t *testing.T) {
	_, today, _ := get(t, wednesday, "/v1/latest?base=USD")
	_, later, _ := get(t, wednesday.AddDate(1, 2, 3), "/v1/latest?base=USD")
	if len(today.Rates) != len(unitsPerUSD)-1 || today.Rates["USD"] != 0 {
		t.Fatalf("every currency but the base: %v", today.Rates)
	}
	for currency, rate := range today.Rates {
		if later.Rates[currency] != rate {
			t.Errorf("%s moved from %v to %v", currency, rate, later.Rates[currency])
		}
	}
	if later.Date == today.Date {
		t.Errorf("the date should follow the clock: %s", later.Date)
	}
}

func TestDateFollowsTheRequest(t *testing.T) {
	cases := []struct {
		name, path string
		now        time.Time
		want       string
	}{
		{"latest on a working day", "/v1/latest", wednesday, "2026-11-25"},
		{"latest on a Saturday is Friday's", "/v1/latest", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC), "2026-11-27"},
		{"latest on a Sunday is Friday's", "/v1/latest", time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), "2026-11-27"},
		{"latest late in the day elsewhere is still UTC's day", "/v1/latest", time.Date(2026, 11, 25, 23, 30, 0, 0, time.FixedZone("EST", -5*3600)), "2026-11-26"},
		{"a past working day", "/v1/2026-10-29", wednesday, "2026-10-29"},
		{"a past Saturday is its Friday", "/v1/2026-10-31?base=USD&symbols=GBP", wednesday, "2026-10-30"},
		{"today by date", "/v1/2026-11-25", wednesday, "2026-11-25"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, _ := get(t, c.now, c.path)
			if code != 200 || out.Date != c.want {
				t.Fatalf("%d date %q, want %q", code, out.Date, c.want)
			}
		})
	}
}

func TestCrossRatesComeFromTheUSDTable(t *testing.T) {
	_, eur, _ := get(t, wednesday, "/v1/latest")
	if eur.Base != "EUR" || eur.Rates["EUR"] != 0 {
		t.Fatalf("the default base is EUR: %+v", eur)
	}
	// 1 / 0.91449, 0.76571 / 0.91449 and 159.32 / 0.91449, to the decimals
	// the live service keeps for each size.
	for currency, want := range map[string]float64{"USD": 1.0935, "GBP": 0.83731, "JPY": 174.22, "IDR": 20056} {
		if eur.Rates[currency] != want {
			t.Errorf("EUR→%s = %v, want %v", currency, eur.Rates[currency], want)
		}
	}
	// A pair and its inverse agree to the rounding.
	there, _ := Rate("GBP", "CHF")
	back, _ := Rate("CHF", "GBP")
	if math.Abs(there*back-1) > 1e-4 {
		t.Errorf("GBP→CHF %v × CHF→GBP %v = %v", there, back, there*back)
	}
	if _, ok := Rate("USD", "XXX"); ok {
		t.Error("XXX is not a currency")
	}

	_, ten, raw := get(t, wednesday, "/v1/latest?amount=10&from=usd&to=gbp")
	if ten.Base != "USD" || ten.Amount != 10 || ten.Rates["GBP"] != 7.6571 || !strings.Contains(raw, `"amount":10.0`) {
		t.Errorf("amount, and the from/to names in any case: %s", raw)
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name, path string
		status     int
		message    string
	}{
		{"an unknown base", "/v1/latest?base=XXX", 404, "not found"},
		{"symbols that are no currency", "/v1/latest?base=USD&symbols=ZZZ", 404, "not found"},
		{"only the base as a symbol", "/v1/latest?base=USD&symbols=USD", 422, "bad currency pair"},
		{"an amount that is no number", "/v1/latest?base=USD&amount=abc", 422, "invalid amount"},
		{"a date that is none", "/v1/2026-13-45", 422, "invalid date"},
		{"a day before the ECB's first rates", "/v1/1990-01-01", 404, "not found"},
		{"a day that has not come", "/v1/2030-01-01?base=USD&symbols=GBP", 404, "not found"},
		{"a time series", "/v1/2026-01-01..2026-01-31", 404, "not found"},
		{"another path", "/v1/nope/more", 404, "not found"},
		{"another version", "/v2/latest", 404, "not found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, _ := get(t, wednesday, c.path)
			if code != c.status || out.Message != c.message {
				t.Fatalf("%d %q, want %d %q", code, out.Message, c.status, c.message)
			}
		})
	}

	// A symbol the table lacks is left out; the rest still answer, so a
	// caller that needs every currency has to check, as Goodwin's does.
	code, out, _ := get(t, wednesday, "/v1/latest?base=USD&symbols=GBP,ZZZ")
	if code != 200 || len(out.Rates) != 1 || out.Rates["GBP"] != 0.76571 {
		t.Fatalf("%d %+v", code, out)
	}
}

func TestCurrencies(t *testing.T) {
	a := New()
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Prefix+"/v1/currencies", nil))
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if out["USD"] != "United States Dollar" || out["JPY"] != "Japanese Yen" {
		t.Fatalf("%v", out)
	}
	// Every currency with a rate has a name, and the other way round.
	for code := range unitsPerUSD {
		if out[code] == "" {
			t.Errorf("%s has a rate but no name", code)
		}
	}
	if len(out) != len(unitsPerUSD) {
		t.Errorf("%d names for %d rates", len(out), len(unitsPerUSD))
	}
}
