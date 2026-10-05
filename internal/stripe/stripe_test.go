package stripe

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// call sends one request, with an Idempotency-Key when key is set.
func call(t *testing.T, api *API, path string, form url.Values, key string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func post(t *testing.T, api *API, path string, form url.Values) (int, map[string]any) {
	t.Helper()
	rec, out := call(t, api, path, form, "")
	return rec.Code, out
}

// at follows keys into nested JSON objects; nil when a step is missing.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// recorder keeps events as the webhook function would read them (JSON).
type recorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *recorder) add(e Event) {
	raw, _ := json.Marshal(e.Object)
	e.Object = nil
	_ = json.Unmarshal(raw, &e.Object)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// wait returns the first n events once they have arrived.
func (r *recorder) wait(t *testing.T, n int) []Event {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := append([]Event(nil), r.events...)
		r.mu.Unlock()
		if len(got) >= n {
			return got[:n]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d events", n)
	return nil
}

func kinds(events []Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Type
	}
	return out
}

func hold(token string) url.Values {
	return url.Values{
		"amount": {"12345"}, "currency": {"usd"}, "confirm": {"true"}, "capture_method": {"manual"},
		"confirmation_token": {token}, "metadata[proposalId]": {"prop_1"}, "metadata[client]": {"client_1"},
	}
}

// unconfirmed is a manual intent created without confirming it.
func unconfirmed() url.Values {
	return url.Values{"amount": {"12345"}, "currency": {"usd"}, "capture_method": {"manual"}, "metadata[proposalId]": {"prop_1"}}
}

func TestPaymentIntents(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("a confirmed manual intent is held for capture", func(t *testing.T) {
		api := New()
		code, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		if code != 200 || intent["status"] != "requires_capture" || intent["amount_capturable"] != float64(12345) {
			t.Fatalf("%d %v", code, intent)
		}
		if md := intent["metadata"].(map[string]any); md["proposalId"] != "prop_1" || md["client"] != "client_1" {
			t.Fatalf("metadata %v", md)
		}
		if pm, _ := intent["payment_method"].(string); !strings.HasPrefix(pm, "pm_") {
			t.Fatalf("payment_method %v", intent["payment_method"])
		}

		code, captured := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		if code != 200 || captured["status"] != "succeeded" || captured["amount_received"] != float64(12345) {
			t.Fatalf("%d %v", code, captured)
		}
		code, cancel := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/cancel", url.Values{})
		if code != 400 || at(cancel, "error", "code") != "payment_intent_unexpected_state" {
			t.Fatalf("cancel after capture: %d %v", code, cancel)
		}
	})

	t.Run("3-D Secure needs action", func(t *testing.T) {
		_, out := post(t, New(), "/v1/payment_intents", hold("ctoken_3ds"))
		if out["status"] != "requires_action" || out["next_action"] == nil || out["latest_charge"] != nil {
			t.Fatalf("%v", out)
		}
	})

	t.Run("an automatic intent succeeds at once", func(t *testing.T) {
		form := hold("ctoken_ok")
		form.Set("capture_method", "automatic")
		_, out := post(t, New(), "/v1/payment_intents", form)
		if out["status"] != "succeeded" || out["amount_received"] != float64(12345) {
			t.Fatalf("%v", out)
		}
	})

	t.Run("an intent with no capture_method captures asynchronously, Stripe's default", func(t *testing.T) {
		form := hold("ctoken_ok")
		form.Del("capture_method")
		_, out := post(t, New(), "/v1/payment_intents", form)
		if out["capture_method"] != "automatic_async" || out["status"] != "succeeded" || out["amount_received"] != float64(12345) {
			t.Fatalf("%v", out)
		}
	})

	t.Run("a new intent has Stripe's null fields", func(t *testing.T) {
		_, out := post(t, New(), "/v1/payment_intents", unconfirmed())
		for _, key := range []string{"canceled_at", "cancellation_reason", "processing", "statement_descriptor", "transfer_group"} {
			if v, has := out[key]; !has || v != nil {
				t.Fatalf("%s = %v (present: %v)", key, v, has)
			}
		}
	})

	t.Run("a partial capture receives only what it captures", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{"amount_to_capture": {"10000"}})
		if code != 200 || out["status"] != "succeeded" || out["amount_received"] != float64(10000) || out["amount_capturable"] != float64(0) {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("capturing more than is held is refused and keeps the hold", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{"amount_to_capture": {"12346"}})
		if code != 400 || at(out, "error", "param") != "amount_to_capture" || at(out, "error", "payment_intent", "amount_capturable") != float64(12345) {
			t.Fatalf("%d %v", code, out)
		}
		if got, _ := api.Get(intent["id"].(string)); got["status"] != "requires_capture" {
			t.Fatalf("the intent changed: %v", got)
		}
	})

	t.Run("a cancel records its reason and time", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/cancel", url.Values{"cancellation_reason": {"requested_by_customer"}})
		if code != 200 || out["status"] != "canceled" || out["cancellation_reason"] != "requested_by_customer" || out["canceled_at"] == nil {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a payment_method in the request is used over the confirmation token", func(t *testing.T) {
		form := hold("ctoken_decline")
		form.Set("payment_method", "pm_card_visa")
		code, out := post(t, New(), "/v1/payment_intents", form)
		if code != 200 || out["status"] != "requires_capture" || out["payment_method"] != "pm_card_visa" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a confirm can change the capture method", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/confirm", url.Values{"confirmation_token": {"ctoken_ok"}, "capture_method": {"automatic"}})
		if code != 200 || out["capture_method"] != "automatic" || out["status"] != "succeeded" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an update applies the amount and payment method a later confirmation uses", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		id := intent["id"].(string)
		code, updated := post(t, api, "/v1/payment_intents/"+id, url.Values{"amount": {"20000"}, "payment_method": {"pm_card_visa"}, "capture_method": {"automatic"}, "metadata[note]": {"x"}})
		if code != 200 || updated["amount"] != float64(20000) || updated["payment_method"] != "pm_card_visa" || updated["capture_method"] != "automatic" || updated["status"] != "requires_confirmation" {
			t.Fatalf("%d %v", code, updated)
		}
		code, confirmed := post(t, api, "/v1/payment_intents/"+id+"/confirm", url.Values{})
		if code != 200 || confirmed["status"] != "succeeded" || confirmed["amount_received"] != float64(20000) {
			t.Fatalf("%d %v", code, confirmed)
		}
	})

	t.Run("an update refuses an amount Stripe would", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		for value, want := range map[string]string{"49": "amount_too_small", "12.5": "parameter_invalid_integer", "": "parameter_invalid_empty"} {
			code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string), url.Values{"amount": {value}})
			if code != 400 || at(out, "error", "code") != want {
				t.Errorf("amount %q: %d %v", value, code, out)
			}
		}
		if got, _ := api.Get(intent["id"].(string)); got["amount"] != int64(12345) {
			t.Fatalf("amount %v", got["amount"])
		}
	})

	t.Run("an update clears the last payment error", func(t *testing.T) {
		api := New()
		_, declined := post(t, api, "/v1/payment_intents", hold("ctoken_decline"))
		id := at(declined, "error", "payment_intent", "id").(string)
		_, updated := post(t, api, "/v1/payment_intents/"+id, url.Values{"metadata[note]": {"retry"}})
		if updated["last_payment_error"] != nil {
			t.Fatalf("last_payment_error %v", updated["last_payment_error"])
		}
	})

	t.Run("an intent created with a payment method confirms with it later", func(t *testing.T) {
		api := New()
		form := unconfirmed()
		form.Set("payment_method", "pm_card_visa")
		_, intent := post(t, api, "/v1/payment_intents", form)
		if intent["status"] != "requires_confirmation" {
			t.Fatalf("%v", intent)
		}
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/confirm", url.Values{})
		if code != 200 || out["status"] != "requires_capture" || out["payment_method"] != "pm_card_visa" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an empty metadata value unsets its key", func(t *testing.T) {
		api := New()
		form := hold("ctoken_ok")
		form.Set("metadata[clientEmail]", "")
		_, intent := post(t, api, "/v1/payment_intents", form)
		if md := intent["metadata"].(map[string]any); !reflect.DeepEqual(md, map[string]any{"proposalId": "prop_1", "client": "client_1"}) {
			t.Fatalf("metadata after create %v", md)
		}
		_, updated := post(t, api, "/v1/payment_intents/"+intent["id"].(string), url.Values{"metadata[client]": {""}, "metadata[note]": {"x"}})
		if md := updated["metadata"].(map[string]any); !reflect.DeepEqual(md, map[string]any{"proposalId": "prop_1", "note": "x"}) {
			t.Fatalf("metadata after update %v", md)
		}
	})

	t.Run("an empty description is unset rather than refused", func(t *testing.T) {
		form := hold("ctoken_ok")
		form.Set("description", "")
		code, out := post(t, New(), "/v1/payment_intents", form)
		if code != 200 || out["description"] != nil {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an http return_url is kept", func(t *testing.T) {
		form := hold("ctoken_ok")
		form.Set("return_url", "http://localhost:3000/proposal/p1/checkout?redirect=true&paymentmethod=cc")
		code, out := post(t, New(), "/v1/payment_intents", form)
		if code != 200 || out["return_url"] != "http://localhost:3000/proposal/p1/checkout?redirect=true&paymentmethod=cc" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("intents and their charges survive a restart", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		raw, _ := json.Marshal(api.Snapshot())
		restored, events := New(), &recorder{}
		restored.OnEvent = events.add
		if err := restored.Restore(raw); err != nil {
			t.Fatal(err)
		}
		got, ok := restored.Get(intent["id"].(string))
		if !ok || got["status"] != "requires_capture" {
			t.Fatalf("%v %v", ok, got)
		}
		post(t, restored, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		captured := events.wait(t, 1)[0]
		if captured.Type != "charge.captured" || captured.Object["id"] != intent["latest_charge"] || at(captured.Object, "metadata", "proposalId") != "prop_1" {
			t.Fatalf("%s %v", captured.Type, captured.Object)
		}
	})
}

func TestValidation(t *testing.T) {
	logx.SetQuiet(true)

	refused := []struct {
		name    string
		confirm bool // sent to /confirm on an unconfirmed intent rather than to create
		edit    func(url.Values)
		code    any
		param   any
	}{
		{"an empty confirmation_token", false, func(f url.Values) { f.Set("confirmation_token", "") }, "parameter_invalid_empty", "confirmation_token"},
		{"an empty statement_descriptor_suffix", false, func(f url.Values) { f.Set("statement_descriptor_suffix", "") }, "parameter_invalid_empty", "statement_descriptor_suffix"},
		{"an empty currency", false, func(f url.Values) { f.Set("currency", "") }, "parameter_invalid_empty", "currency"},
		{"a missing amount", false, func(f url.Values) { f.Del("amount") }, "parameter_missing", "amount"},
		{"an amount in fractions of a cent", false, func(f url.Values) { f.Set("amount", "12345.5") }, "parameter_invalid_integer", "amount"},
		{"an amount under $0.50", false, func(f url.Values) { f.Set("amount", "49") }, "amount_too_small", "amount"},
		{"an amount of more than eight digits", false, func(f url.Values) { f.Set("amount", "100000000") }, "amount_too_large", "amount"},
		{"a capture_method Stripe does not have", false, func(f url.Values) { f.Set("capture_method", "later") }, nil, "capture_method"},
		{"a return_url without confirm=true", false, func(f url.Values) {
			f.Del("confirm")
			f.Set("return_url", "https://example.test/checkout")
		}, nil, "return_url"},
		{"a return_url with no scheme", false, func(f url.Values) { f.Set("return_url", "undefined/proposal/p1/checkout") }, "url_invalid", "return_url"},
		{"a return_url that is not http", false, func(f url.Values) { f.Set("return_url", "ftp://example.test/checkout") }, "url_invalid", "return_url"},
		{"confirming with nothing to pay with", false, func(f url.Values) { f.Del("confirmation_token") }, "payment_intent_unexpected_state", nil},
		{"an empty payment_method on confirm", true, func(f url.Values) { f.Set("payment_method", "") }, "parameter_invalid_empty", "payment_method"},
		{"a capture_method Stripe does not have on confirm", true, func(f url.Values) {
			f.Set("confirmation_token", "ctoken_ok")
			f.Set("capture_method", "later")
		}, nil, "capture_method"},
		{"a return_url with no scheme on confirm", true, func(f url.Values) {
			f.Set("confirmation_token", "ctoken_ok")
			f.Set("return_url", "/proposal/p1/checkout")
		}, "url_invalid", "return_url"},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			api := New()
			path, form := "/v1/payment_intents", hold("ctoken_ok")
			if tc.confirm {
				_, intent := post(t, api, path, unconfirmed())
				path, form = path+"/"+intent["id"].(string)+"/confirm", url.Values{}
			}
			tc.edit(form)
			code, out := post(t, api, path, form)
			if code != 400 || at(out, "error", "type") != "invalid_request_error" || at(out, "error", "code") != tc.code || at(out, "error", "param") != tc.param {
				t.Fatalf("%d %v", code, out)
			}
			intents := api.List()
			if tc.confirm && (len(intents) != 1 || intents[0]["status"] != "requires_payment_method") {
				t.Fatalf("the intent changed: %v", intents)
			}
			if !tc.confirm && len(intents) != 0 {
				t.Fatalf("created %v", intents)
			}
		})
	}

	t.Run("accepts the smallest and largest amounts Stripe allows", func(t *testing.T) {
		for _, amount := range []string{"50", "99999999"} {
			form := hold("ctoken_ok")
			form.Set("amount", amount)
			if code, out := post(t, New(), "/v1/payment_intents", form); code != 200 {
				t.Fatalf("amount %s: %d %v", amount, code, out)
			}
		}
	})

	actions := []struct {
		name, action, param, value string
		code                       any
	}{
		{"a cancellation_reason Stripe does not have", "cancel", "cancellation_reason", "changed_mind", nil},
		{"an amount_to_capture in fractions of a cent", "capture", "amount_to_capture", "100.5", "parameter_invalid_integer"},
		{"an amount_to_capture of 0", "capture", "amount_to_capture", "0", "parameter_invalid_integer"},
		{"a negative amount_to_capture", "capture", "amount_to_capture", "-5", "parameter_invalid_integer"},
		{"an update with a parameter Stripe does not take", "", "amount_to_refund", "100", "parameter_unknown"},
		{"an update of the amount once held", "", "amount", "500", "payment_intent_unexpected_state"},
	}
	for _, tc := range actions {
		t.Run("refuses "+tc.name+" and leaves the intent", func(t *testing.T) {
			api := New()
			_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
			path := "/v1/payment_intents/" + intent["id"].(string)
			if tc.action != "" {
				path += "/" + tc.action
			}
			param := any(tc.param)
			if tc.code == "payment_intent_unexpected_state" {
				param = nil
			}
			code, out := post(t, api, path, url.Values{tc.param: {tc.value}})
			if code != 400 || at(out, "error", "type") != "invalid_request_error" || at(out, "error", "code") != tc.code || at(out, "error", "param") != param {
				t.Fatalf("%d %v", code, out)
			}
			if got, _ := api.Get(intent["id"].(string)); got["status"] != "requires_capture" || got["amount"] != int64(12345) {
				t.Fatalf("the intent changed: %v", got)
			}
		})
	}

	t.Run("an empty parameter gets Stripe's message", func(t *testing.T) {
		form := hold("ctoken_ok")
		form.Set("confirmation_token", "")
		_, out := post(t, New(), "/v1/payment_intents", form)
		want := "You passed an empty string for 'confirmation_token'. We assume empty values are an attempt to unset a parameter; however 'confirmation_token' cannot be unset. You should remove 'confirmation_token' from your request or supply a non-empty value."
		if got := at(out, "error", "message"); got != want {
			t.Fatalf("message %q", got)
		}
	})

	t.Run("confirming an intent with no payment method is refused with the intent", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/confirm", url.Values{})
		want := "You cannot confirm this PaymentIntent because it's missing a payment method. You can either update the PaymentIntent with a payment method and then confirm it again, or confirm it again directly with a payment method or ConfirmationToken."
		if code != 400 || at(out, "error", "code") != "payment_intent_unexpected_state" || at(out, "error", "message") != want || at(out, "error", "payment_intent", "status") != "requires_payment_method" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a repeated parameter is checked and used with its last value, as Stripe reads it", func(t *testing.T) {
		form := hold("ctoken_ok")
		form["amount"] = []string{"1", "5000"}
		if code, out := post(t, New(), "/v1/payment_intents", form); code != 200 || out["amount"] != float64(5000) || out["amount_capturable"] != float64(5000) {
			t.Fatalf("%d %v", code, out)
		}
		form["amount"] = []string{"5000", "1"}
		if code, out := post(t, New(), "/v1/payment_intents", form); code != 400 || at(out, "error", "code") != "amount_too_small" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a refused request is not saved against its idempotency key", func(t *testing.T) {
		api := New()
		form := hold("ctoken_ok")
		form.Set("confirmation_token", "")
		if rec, _ := call(t, api, "/v1/payment_intents", form, "key-1"); rec.Code != 400 {
			t.Fatalf("first %d", rec.Code)
		}
		rec, out := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		if rec.Code != 200 || out["status"] != "requires_capture" {
			t.Fatalf("retry %d %v", rec.Code, out)
		}
	})
}

func TestCardErrors(t *testing.T) {
	logx.SetQuiet(true)

	cases := []struct {
		name, token, code string
		declineCode       any
		message           string
	}{
		{"insufficient funds", "ctoken_insufficient_funds", "card_declined", "insufficient_funds", "Your card has insufficient funds."},
		{"a lost card", "ctoken_lost_card", "card_declined", "lost_card", "Your card was declined."},
		{"a stolen card", "ctoken_stolen_card", "card_declined", "stolen_card", "Your card was declined."},
		{"an expired card", "ctoken_expired_card", "expired_card", nil, "Your card has expired."},
		{"an incorrect CVC", "ctoken_incorrect_cvc", "incorrect_cvc", nil, "Your card's security code is incorrect."},
		{"a processing error", "ctoken_processing_error", "processing_error", nil, "An error occurred while processing your card. Try again in a little bit."},
		{"a generic decline", "ctoken_decline", "card_declined", "generic_decline", "Your card was declined."},
		{"a specific decline named alongside a generic one", "ctoken_decline_insufficient_funds", "card_declined", "insufficient_funds", "Your card has insufficient funds."},
	}
	for _, tc := range cases {
		t.Run(tc.name+" answers 402 with the card and the intent it left", func(t *testing.T) {
			code, out := post(t, New(), "/v1/payment_intents", hold(tc.token))
			e := out["error"]
			if code != 402 || at(e, "type") != "card_error" || at(e, "code") != tc.code || at(e, "decline_code") != tc.declineCode || at(e, "message") != tc.message {
				t.Fatalf("%d %v", code, out)
			}
			if at(e, "payment_method", "object") != "payment_method" || at(e, "payment_method", "card", "brand") != "visa" || at(e, "payment_method", "card", "last4") != "4242" {
				t.Fatalf("payment_method %v", at(e, "payment_method"))
			}
			pi := at(e, "payment_intent")
			if at(pi, "status") != "requires_payment_method" || at(pi, "payment_method") != nil {
				t.Fatalf("payment_intent %v", pi)
			}
			if at(pi, "last_payment_error", "code") != tc.code || at(pi, "last_payment_error", "payment_method", "card", "brand") != "visa" {
				t.Fatalf("last_payment_error %v", at(pi, "last_payment_error"))
			}
			if charge, _ := at(e, "charge").(string); !strings.HasPrefix(charge, "ch_") || charge != at(pi, "latest_charge") {
				t.Fatalf("charge %v, latest_charge %v", at(e, "charge"), at(pi, "latest_charge"))
			}
		})
	}

	testMethods := []struct {
		pm, code    string
		declineCode any
	}{
		{"pm_card_visa_chargeDeclined", "card_declined", "generic_decline"},
		{"pm_card_visa_chargeDeclinedInsufficientFunds", "card_declined", "insufficient_funds"},
		{"pm_card_visa_chargeDeclinedLostCard", "card_declined", "lost_card"},
		{"pm_card_visa_chargeDeclinedStolenCard", "card_declined", "stolen_card"},
		{"pm_card_chargeDeclinedExpiredCard", "expired_card", nil},
		{"pm_card_chargeDeclinedIncorrectCvc", "incorrect_cvc", nil},
		{"pm_card_chargeDeclinedProcessingError", "processing_error", nil},
	}
	for _, tc := range testMethods {
		t.Run("Stripe's test payment method "+tc.pm+" fails as documented", func(t *testing.T) {
			form := hold("")
			form.Del("confirmation_token")
			form.Set("payment_method", tc.pm)
			code, out := post(t, New(), "/v1/payment_intents", form)
			if code != 402 || at(out, "error", "code") != tc.code || at(out, "error", "decline_code") != tc.declineCode {
				t.Fatalf("%d %v", code, out)
			}
		})
	}

	t.Run("Stripe's 3-D Secure test payment method needs action", func(t *testing.T) {
		form := hold("")
		form.Del("confirmation_token")
		form.Set("payment_method", "pm_card_threeDSecure2Required")
		if code, out := post(t, New(), "/v1/payment_intents", form); code != 200 || out["status"] != "requires_action" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a declined confirm answers 402 too", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/confirm", url.Values{"confirmation_token": {"ctoken_decline"}})
		if code != 402 || at(out, "error", "decline_code") != "generic_decline" || at(out, "error", "payment_intent", "status") != "requires_payment_method" {
			t.Fatalf("%d %v", code, out)
		}
	})
}

func TestEvents(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("a hold reports its uncaptured charge, then the capture", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))

		got := events.wait(t, 3)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "charge.succeeded", "payment_intent.amount_capturable_updated"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if got[0].Object["status"] != "requires_payment_method" {
			t.Fatalf("payment_intent.created shows status %v, not the status at creation", got[0].Object["status"])
		}
		charge := got[1].Object
		want := map[string]any{
			"id": intent["latest_charge"], "object": "charge", "amount": float64(12345), "amount_captured": float64(0),
			"amount_refunded": float64(0), "captured": false, "currency": "usd", "status": "succeeded", "paid": true,
			"livemode": false, "payment_intent": intent["id"], "payment_method": intent["payment_method"],
			"failure_code": nil, "failure_message": nil, "balance_transaction": nil, "refunded": false, "disputed": false,
		}
		for k, v := range want {
			if charge[k] != v {
				t.Fatalf("charge %s = %v, want %v (%v)", k, charge[k], v, charge)
			}
		}
		if at(charge, "metadata", "proposalId") != "prop_1" || at(charge, "outcome", "type") != "authorized" || at(charge, "outcome", "network_status") != "approved_by_network" {
			t.Fatalf("charge %v", charge)
		}
		if at(charge, "payment_method_details", "type") != "card" || at(charge, "payment_method_details", "card", "brand") != "visa" {
			t.Fatalf("payment_method_details %v", charge["payment_method_details"])
		}
		if got[2].Object["status"] != "requires_capture" {
			t.Fatalf("amount_capturable_updated %v", got[2].Object)
		}

		post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		got = events.wait(t, 5)[3:]
		if !reflect.DeepEqual(kinds(got), []string{"charge.captured", "payment_intent.succeeded"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[0].Object; c["id"] != intent["latest_charge"] || c["captured"] != true || c["amount_captured"] != float64(12345) {
			t.Fatalf("charge.captured %v", c)
		}
		if txn, _ := got[0].Object["balance_transaction"].(string); !strings.HasPrefix(txn, "txn_") {
			t.Fatalf("captured charge's balance_transaction %v", got[0].Object["balance_transaction"])
		}
		if got[1].Object["status"] != "succeeded" || got[1].Object["amount_received"] != float64(12345) {
			t.Fatalf("payment_intent.succeeded %v", got[1].Object)
		}
	})

	t.Run("an automatic payment reports a captured charge and success", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		form := hold("ctoken_ok")
		form.Set("capture_method", "automatic")
		post(t, api, "/v1/payment_intents", form)

		got := events.wait(t, 3)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "charge.succeeded", "payment_intent.succeeded"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[1].Object; c["captured"] != true || c["amount_captured"] != float64(12345) {
			t.Fatalf("charge %v", c)
		}
		if txn, _ := got[1].Object["balance_transaction"].(string); !strings.HasPrefix(txn, "txn_") {
			t.Fatalf("balance_transaction %v", got[1].Object["balance_transaction"])
		}
		if got[2].Object["status"] != "succeeded" {
			t.Fatalf("payment_intent.succeeded %v", got[2].Object)
		}
	})

	t.Run("an asynchronous capture reports its balance transaction in a later charge.updated", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		form := hold("ctoken_ok")
		form.Set("capture_method", "automatic_async")
		post(t, api, "/v1/payment_intents", form)

		got := events.wait(t, 4)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "charge.succeeded", "payment_intent.succeeded", "charge.updated"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[1].Object; c["captured"] != true || c["amount_captured"] != float64(12345) || c["balance_transaction"] != nil {
			t.Fatalf("charge.succeeded %v", c)
		}
		updated := got[3]
		if txn, _ := updated.Object["balance_transaction"].(string); !strings.HasPrefix(txn, "txn_") || updated.Object["id"] != got[1].Object["id"] {
			t.Fatalf("charge.updated %v", updated.Object)
		}
		if v, has := updated.PreviousAttributes["balance_transaction"]; !has || v != nil || len(updated.PreviousAttributes) != 1 {
			t.Fatalf("previous_attributes %v", updated.PreviousAttributes)
		}
	})

	t.Run("canceling a hold refunds its charge", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/cancel", url.Values{})

		got := events.wait(t, 5)[3:]
		if !reflect.DeepEqual(kinds(got), []string{"charge.refunded", "payment_intent.canceled"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[0].Object; c["id"] != intent["latest_charge"] || c["refunded"] != true || c["amount_refunded"] != float64(12345) || c["captured"] != false {
			t.Fatalf("charge.refunded %v", c)
		}
		if pi := got[1].Object; pi["status"] != "canceled" || pi["amount_capturable"] != float64(0) {
			t.Fatalf("payment_intent.canceled %v", pi)
		}
	})

	t.Run("events name the request and idempotency key that caused them", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		rec, _ := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")

		requestID := rec.Header().Get("Request-Id")
		if !strings.HasPrefix(requestID, "req_") {
			t.Fatalf("Request-Id %q", requestID)
		}
		for _, e := range events.wait(t, 3) {
			if e.RequestID != requestID || e.IdempotencyKey != "key-1" {
				t.Fatalf("%s names request %q and key %q", e.Type, e.RequestID, e.IdempotencyKey)
			}
		}
	})

	t.Run("a decline reports a failed charge and a failed payment", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		post(t, api, "/v1/payment_intents", hold("ctoken_insufficient_funds"))

		got := events.wait(t, 3)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "charge.failed", "payment_intent.payment_failed"}) {
			t.Fatalf("events %v", kinds(got))
		}
		charge := got[1].Object
		if charge["status"] != "failed" || charge["paid"] != false || charge["captured"] != false ||
			charge["failure_code"] != "card_declined" || charge["failure_message"] != "Your card has insufficient funds." {
			t.Fatalf("charge %v", charge)
		}
		wantOutcome := map[string]any{"type": "issuer_declined", "network_status": "declined_by_network", "reason": "insufficient_funds", "risk_level": "normal", "seller_message": "The bank returned the decline code `insufficient_funds`."}
		if !reflect.DeepEqual(charge["outcome"], wantOutcome) {
			t.Fatalf("outcome %v", charge["outcome"])
		}
		if got[2].Object["status"] != "requires_payment_method" || at(got[2].Object, "last_payment_error", "decline_code") != "insufficient_funds" {
			t.Fatalf("payment_intent.payment_failed %v", got[2].Object)
		}
	})

	t.Run("a generic decline's charge says the bank gave no details", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		post(t, api, "/v1/payment_intents", hold("ctoken_decline"))

		charge := events.wait(t, 2)[1].Object
		if at(charge, "outcome", "reason") != "generic_decline" || at(charge, "outcome", "seller_message") != "The bank did not return any further details with this decline." {
			t.Fatalf("outcome %v", charge["outcome"])
		}
	})

	t.Run("3-D Secure reports only that action is required", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		post(t, api, "/v1/payment_intents", hold("ctoken_3ds"))

		if got := kinds(events.wait(t, 2)); !reflect.DeepEqual(got, []string{"payment_intent.created", "payment_intent.requires_action"}) {
			t.Fatalf("events %v", got)
		}
	})

	t.Run("a cancel reports the canceled intent", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/cancel", url.Values{})

		got := events.wait(t, 2)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "payment_intent.canceled"}) || got[1].Object["status"] != "canceled" {
			t.Fatalf("events %v %v", kinds(got), got[1].Object)
		}
	})
}

func TestNextOutcome(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("applies to one confirmation, whatever its token", func(t *testing.T) {
		api := New()
		if err := api.SetNext("insufficient_funds"); err != nil {
			t.Fatal(err)
		}
		code, out := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		if code != 402 || at(out, "error", "decline_code") != "insufficient_funds" {
			t.Fatalf("%d %v", code, out)
		}
		if api.Next() != "" {
			t.Fatalf("still pending: %q", api.Next())
		}
		if code, out := post(t, api, "/v1/payment_intents", hold("ctoken_ok")); code != 200 || out["status"] != "requires_capture" {
			t.Fatalf("second confirmation %d %v", code, out)
		}
	})

	t.Run("succeed overrides a declining token", func(t *testing.T) {
		api := New()
		_ = api.SetNext("succeed")
		if code, out := post(t, api, "/v1/payment_intents", hold("ctoken_decline")); code != 200 || out["status"] != "requires_capture" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("waits for a confirmation when the intent is created unconfirmed", func(t *testing.T) {
		api := New()
		_ = api.SetNext("decline")
		_, intent := post(t, api, "/v1/payment_intents", unconfirmed())
		if api.Next() != "decline" {
			t.Fatalf("pending %q", api.Next())
		}
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/confirm", url.Values{"confirmation_token": {"ctoken_ok"}})
		if code != 402 || at(out, "error", "decline_code") != "generic_decline" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("refuses an outcome it does not know", func(t *testing.T) {
		api := New()
		err := api.SetNext("approve")
		if err == nil || !strings.Contains(err.Error(), `unknown outcome "approve"`) {
			t.Fatalf("error %v", err)
		}
		if api.Next() != "" {
			t.Fatalf("pending %q", api.Next())
		}
	})
}

func TestIdempotency(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("a repeated request gets the first answer without acting again", func(t *testing.T) {
		api := New()
		first, intent := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		again, replayed := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		if again.Code != 200 || replayed["id"] != intent["id"] || again.Header().Get("Idempotent-Replayed") != "true" || again.Header().Get("Idempotency-Key") != "key-1" {
			t.Fatalf("%d %v %v", again.Code, again.Header(), replayed)
		}
		if first.Header().Get("Idempotent-Replayed") != "" {
			t.Fatal("the first answer says it was replayed")
		}
		if n := len(api.List()); n != 1 {
			t.Fatalf("%d intents", n)
		}
	})

	t.Run("a repeated declined request gets the same decline", func(t *testing.T) {
		api := New()
		_, first := call(t, api, "/v1/payment_intents", hold("ctoken_decline"), "key-1")
		again, replayed := call(t, api, "/v1/payment_intents", hold("ctoken_decline"), "key-1")
		if again.Code != 402 || at(replayed, "error", "charge") != at(first, "error", "charge") {
			t.Fatalf("%d %v", again.Code, replayed)
		}
		if n := len(api.List()); n != 1 {
			t.Fatalf("%d intents", n)
		}
	})

	mismatches := []struct {
		name string
		path string
		form url.Values
	}{
		{"different parameters", "/v1/payment_intents", func() url.Values { f := hold("ctoken_ok"); f.Set("amount", "999"); return f }()},
		{"a different endpoint", "/v1/payment_intents/pi_1/cancel", url.Values{}},
	}
	for _, tc := range mismatches {
		t.Run("reusing a key with "+tc.name+" is an idempotency_error", func(t *testing.T) {
			api := New()
			call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
			rec, out := call(t, api, tc.path, tc.form, "key-1")
			want := "Keys for idempotent requests can only be used with the same parameters they were first used with. Try using a key other than 'key-1' if you meant to execute a different request."
			if rec.Code != 400 || at(out, "error", "type") != "idempotency_error" || at(out, "error", "message") != want {
				t.Fatalf("%d %v", rec.Code, out)
			}
			if n := len(api.List()); n != 1 {
				t.Fatalf("%d intents", n)
			}
		})
	}

	t.Run("a repeat while the first is still running gets a 409 that is not saved", func(t *testing.T) {
		api := New()
		running, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		api.OnChange = func() { // runs inside the first request
			once.Do(func() { close(running); <-release })
		}
		firstDone := make(chan map[string]any)
		go func() {
			_, out := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
			firstDone <- out
		}()
		<-running

		rec, out := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		if rec.Code != 409 || at(out, "error", "code") != "idempotency_key_in_use" {
			t.Fatalf("concurrent repeat %d %v", rec.Code, out)
		}
		close(release)
		first := <-firstDone

		again, replayed := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		if again.Code != 200 || replayed["id"] != first["id"] || again.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("retry after the first finished %d %v", again.Code, replayed)
		}
		if n := len(api.List()); n != 1 {
			t.Fatalf("%d intents", n)
		}
	})

	t.Run("a key longer than 255 characters is an idempotency_error", func(t *testing.T) {
		api := New()
		rec, out := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), strings.Repeat("k", 256))
		if rec.Code != 400 || at(out, "error", "type") != "idempotency_error" || len(api.List()) != 0 {
			t.Fatalf("%d %v", rec.Code, out)
		}
		if rec, _ := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), strings.Repeat("k", 255)); rec.Code != 200 {
			t.Fatalf("a 255-character key: %d", rec.Code)
		}
	})

	t.Run("a key is forgotten after 24 hours", func(t *testing.T) {
		api := New()
		_, first := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		api.keys["key-1"].at = time.Now().Add(-25 * time.Hour)
		again, second := call(t, api, "/v1/payment_intents", hold("ctoken_ok"), "key-1")
		if second["id"] == first["id"] || again.Header().Get("Idempotent-Replayed") != "" || len(api.List()) != 2 {
			t.Fatalf("%v %v", again.Header(), second)
		}
	})

	t.Run("requests without a key each run", func(t *testing.T) {
		api := New()
		post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		if n := len(api.List()); n != 2 {
			t.Fatalf("%d intents", n)
		}
	})
}

func TestFormNesting(t *testing.T) {
	cases := []struct {
		name, body string
		want       map[string]any
	}{
		{"maps, indexed lists and appended lists",
			"metadata[a]=1&metadata[b][c]=2&payment_method_types[0]=card&payment_method_types[1]=link&expand[]=latest_charge",
			map[string]any{
				"metadata":             map[string]any{"a": "1", "b": map[string]any{"c": "2"}},
				"payment_method_types": []any{"card", "link"},
				"expand":               []any{"latest_charge"},
			}},
		{"metadata keys that are numbers", "metadata[0]=zero&metadata[123]=n",
			map[string]any{"metadata": map[string]any{"0": "zero", "123": "n"}}},
		{"metadata mixing number and name keys", "metadata[0]=zero&metadata[tripId]=t1",
			map[string]any{"metadata": map[string]any{"0": "zero", "tripId": "t1"}}},
		{"nested metadata keys that are numbers", "payment_method_data[metadata][7]=x",
			map[string]any{"payment_method_data": map[string]any{"metadata": map[string]any{"7": "x"}}}},
		{"more than ten list items, in index order", "items[2]=c&items[10]=k&items[0]=a&items[1]=b&items[3]=d&items[4]=e&items[5]=f&items[6]=g&items[7]=h&items[8]=i&items[9]=j",
			map[string]any{"items": []any{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}}},
		{"a list of objects", "items[0][price]=p1&items[1][price]=p2&items[1][quantity]=2",
			map[string]any{"items": []any{map[string]any{"price": "p1"}, map[string]any{"price": "p2", "quantity": "2"}}}},
		{"a repeated parameter, taking the last value", "amount=5000&amount=1&expand[]=a&expand[]=b",
			map[string]any{"amount": "1", "expand": []any{"a", "b"}}},
	}
	for _, c := range cases {
		values, err := readForm(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body)))
		if err != nil {
			t.Fatal(err)
		}
		if got := nest(values); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v", c.name, got)
		}
	}
}

// json round-trips an object the way the webhook function reads it.
func asJSON(v any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func automatic(token string) url.Values {
	form := hold(token)
	form.Set("capture_method", "automatic")
	return form
}

func TestExternalActions(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("a partial refund reports the charge, the refund and its reference number", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		id := intent["id"].(string)

		res, err := api.Refund(id, 2345, "requested_by_customer")
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.refunded", "refund.created", "charge.refund.updated", "refund.updated"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		charge := asJSON(res.Events[0].Object)
		if charge["id"] != intent["latest_charge"] || charge["amount_refunded"] != float64(2345) || charge["refunded"] != false {
			t.Fatalf("charge.refunded %v", charge)
		}
		refund := asJSON(res.Events[1].Object)
		want := map[string]any{"object": "refund", "amount": float64(2345), "charge": intent["latest_charge"], "payment_intent": id,
			"currency": "usd", "reason": "requested_by_customer", "status": "succeeded"}
		for k, v := range want {
			if refund[k] != v {
				t.Errorf("refund %s = %v, want %v", k, refund[k], v)
			}
		}
		if at(refund, "destination_details", "card", "reference_status") != "pending" || at(refund, "destination_details", "card", "reference") != nil {
			t.Fatalf("refund.created destination_details %v", refund["destination_details"])
		}
		updated := asJSON(res.Events[2].Object)
		if updated["id"] != refund["id"] || at(updated, "destination_details", "card", "reference_status") != "available" {
			t.Fatalf("charge.refund.updated %v", updated)
		}
		if at(asJSON(res.Events[2].PreviousAttributes), "destination_details", "card", "reference_status") != "pending" {
			t.Fatalf("previous_attributes %v", res.Events[2].PreviousAttributes)
		}
		if !strings.HasPrefix(res.Events[0].RequestID, "req_") {
			t.Fatalf("a Dashboard refund names no request: %q", res.Events[0].RequestID)
		}
		if left := api.Refundable(id); left != 10000 {
			t.Fatalf("refundable %d", left)
		}
	})

	t.Run("a refund with no amount refunds the rest, and nothing is left after", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		id := intent["id"].(string)
		if _, err := api.Refund(id, 345, ""); err != nil {
			t.Fatal(err)
		}

		res, err := api.Refund(id, 0, "")
		if err != nil {
			t.Fatal(err)
		}

		if charge := asJSON(res.Events[0].Object); charge["amount_refunded"] != float64(12345) || charge["refunded"] != true {
			t.Fatalf("charge %v", charge)
		}
		if refund := asJSON(res.Object); refund["amount"] != float64(12000) || refund["reason"] != nil {
			t.Fatalf("refund %v", refund)
		}
		if _, err := api.Refund(id, 0, ""); err == nil || !strings.Contains(err.Error(), "has already been refunded") {
			t.Fatalf("a third refund: %v", err)
		}
	})

	refusals := []struct {
		name   string
		form   url.Values
		amount int64
		reason string
		want   string
	}{
		{"more than was captured", automatic("ctoken_ok"), 12346, "", "Refund amount ($123.46) is greater than unrefunded amount on charge ($123.45)"},
		{"an uncaptured hold", hold("ctoken_ok"), 0, "", "has no captured charge"},
		{"an unknown reason", automatic("ctoken_ok"), 0, "changed_mind", `reason "changed_mind" is not one of`},
	}
	for _, c := range refusals {
		t.Run("a refund of "+c.name+" is refused and changes nothing", func(t *testing.T) {
			api := New()
			_, intent := post(t, api, "/v1/payment_intents", c.form)
			_, err := api.Refund(intent["id"].(string), c.amount, c.reason)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if got, _ := api.Get(intent["id"].(string)); got["status"] != intent["status"] {
				t.Fatalf("the intent changed: %v", got)
			}
			if raw, _ := json.Marshal(api.Snapshot()); strings.Contains(string(raw), `"object":"refund"`) {
				t.Fatalf("a refund was kept: %s", raw)
			}
		})
	}

	t.Run("a dispute withdraws the amount and fee, and blocks a refund", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		id := intent["id"].(string)

		res, err := api.Dispute(id, "product_not_received")
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.dispute.created", "charge.dispute.funds_withdrawn"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		dispute := asJSON(res.Events[0].Object)
		want := map[string]any{"object": "dispute", "amount": float64(12345), "charge": intent["latest_charge"], "payment_intent": id,
			"reason": "product_not_received", "status": "needs_response", "is_charge_refundable": false}
		for k, v := range want {
			if dispute[k] != v {
				t.Errorf("dispute %s = %v, want %v", k, dispute[k], v)
			}
		}
		txns, _ := dispute["balance_transactions"].([]any)
		if len(txns) != 1 || at(txns[0], "amount") != float64(-12345) || at(txns[0], "fee") != float64(1500) || at(txns[0], "net") != float64(-13845) {
			t.Fatalf("balance_transactions %v", dispute["balance_transactions"])
		}
		if res.Events[0].RequestID != "" {
			t.Fatalf("a chargeback names request %q", res.Events[0].RequestID)
		}
		if _, err := api.Refund(id, 0, ""); err == nil || !strings.Contains(err.Error(), "has been charged back") {
			t.Fatalf("refund of a disputed charge: %v", err)
		}
		if _, err := api.Dispute(id, ""); err == nil {
			t.Fatal("a second dispute was opened")
		}
	})

	t.Run("a won dispute goes under review, closes and reinstates the funds", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		id := intent["id"].(string)
		_, _ = api.Dispute(id, "")

		res, err := api.CloseDispute(id, "won")
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.dispute.updated", "charge.dispute.closed", "charge.dispute.funds_reinstated"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		if s := asJSON(res.Events[0].Object)["status"]; s != "under_review" || res.Events[0].PreviousAttributes["status"] != "needs_response" {
			t.Fatalf("charge.dispute.updated status %v, previous %v", s, res.Events[0].PreviousAttributes)
		}
		if s := asJSON(res.Events[1].Object)["status"]; s != "won" {
			t.Fatalf("charge.dispute.closed status %v", s)
		}
		txns, _ := asJSON(res.Events[2].Object)["balance_transactions"].([]any)
		if len(txns) != 2 || at(txns[1], "amount") != float64(12345) {
			t.Fatalf("balance_transactions %v", txns)
		}
		if _, err := api.CloseDispute(id, "lost"); err == nil || !strings.Contains(err.Error(), "already closed") {
			t.Fatalf("closing twice: %v", err)
		}
	})

	t.Run("a lost dispute only closes", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		_, _ = api.Dispute(intent["id"].(string), "")

		res, err := api.CloseDispute(intent["id"].(string), "lost")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.dispute.closed"}) || asJSON(res.Object)["status"] != "lost" {
			t.Fatalf("events %v %v", kinds(res.Events), res.Object)
		}
	})

	t.Run("a processing debit reports pending, then succeeds when the bank pays", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		code, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_processing"))
		if code != 200 || intent["status"] != "processing" || intent["amount_received"] != float64(0) {
			t.Fatalf("%d %v", code, intent)
		}
		got := events.wait(t, 3)
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "charge.pending", "payment_intent.processing"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[1].Object; c["status"] != "pending" || c["paid"] != false || at(c, "payment_method_details", "type") != "us_bank_account" {
			t.Fatalf("charge.pending %v", c)
		}

		res, err := api.Settle(intent["id"].(string), true, "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.succeeded", "payment_intent.succeeded"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		if c := asJSON(res.Events[0].Object); c["status"] != "succeeded" || c["captured"] != true || c["amount_captured"] != float64(12345) {
			t.Fatalf("charge.succeeded %v", c)
		}
		if pi := asJSON(res.Events[1].Object); pi["status"] != "succeeded" || pi["amount_received"] != float64(12345) {
			t.Fatalf("payment_intent.succeeded %v", pi)
		}
	})

	t.Run("a processing debit with a manual capture is held when the bank pays", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_processing"))
		res, err := api.Settle(intent["id"].(string), true, "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.succeeded", "payment_intent.amount_capturable_updated"}) || asJSON(res.Object)["amount_capturable"] != float64(12345) {
			t.Fatalf("events %v %v", kinds(res.Events), res.Object)
		}
	})

	t.Run("a failed debit reports the bank's failure code and needs a new payment method", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_processing"))

		res, err := api.Settle(intent["id"].(string), false, "account_closed")
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.failed", "payment_intent.payment_failed"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		if c := asJSON(res.Events[0].Object); c["status"] != "failed" || c["failure_code"] != "account_closed" || c["failure_message"] != "The customer's bank account has been closed." {
			t.Fatalf("charge.failed %v", c)
		}
		pi := asJSON(res.Events[1].Object)
		if pi["status"] != "requires_payment_method" || pi["payment_method"] != nil || at(pi, "last_payment_error", "code") != "account_closed" {
			t.Fatalf("payment_intent.payment_failed %v", pi)
		}
		if _, err := api.Settle(intent["id"].(string), true, ""); err == nil || !strings.Contains(err.Error(), "not processing") {
			t.Fatalf("settling twice: %v", err)
		}
	})

	t.Run("an expired hold releases the charge and cancels the intent automatically", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))

		res, err := api.ExpireHold(intent["id"].(string))
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(kinds(res.Events), []string{"charge.expired", "payment_intent.canceled"}) {
			t.Fatalf("events %v", kinds(res.Events))
		}
		if c := asJSON(res.Events[0].Object); c["captured"] != false || c["refunded"] != true || c["amount_refunded"] != float64(12345) {
			t.Fatalf("charge.expired %v", c)
		}
		pi := asJSON(res.Events[1].Object)
		if pi["status"] != "canceled" || pi["cancellation_reason"] != "automatic" || pi["canceled_at"] == nil || pi["amount_capturable"] != float64(0) {
			t.Fatalf("payment_intent.canceled %v", pi)
		}
		code, out := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		if code != 400 || at(out, "error", "code") != "payment_intent_unexpected_state" {
			t.Fatalf("capture after expiry: %d %v", code, out)
		}
		if _, err := api.ExpireHold(intent["id"].(string)); err == nil {
			t.Fatal("expired twice")
		}
	})

	t.Run("refunds and disputes survive a restart", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", automatic("ctoken_ok"))
		id := intent["id"].(string)
		_, _ = api.Refund(id, 1000, "")
		_, _ = api.Dispute(id, "")
		raw, _ := json.Marshal(api.Snapshot())

		restored := New()
		if err := restored.Restore(raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := restored.DisputeOf(id); !ok {
			t.Fatal("the dispute was lost")
		}
		if _, err := restored.CloseDispute(id, "lost"); err != nil {
			t.Fatal(err)
		}
		if again, _ := json.Marshal(restored.Snapshot()); !strings.Contains(string(again), `"object":"refund"`) {
			t.Fatalf("the refund was lost: %s", again)
		}
	})
}
