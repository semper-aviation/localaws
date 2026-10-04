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
	events []event
}

func (r *recorder) add(kind string, object map[string]any) {
	raw, _ := json.Marshal(object)
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event{kind, decoded})
}

// wait returns the first n events once they have arrived.
func (r *recorder) wait(t *testing.T, n int) []event {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := append([]event(nil), r.events...)
		r.mu.Unlock()
		if len(got) >= n {
			return got[:n]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d events", n)
	return nil
}

func kinds(events []event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.kind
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
		if captured.kind != "charge.captured" || captured.object["id"] != intent["latest_charge"] || at(captured.object, "metadata", "proposalId") != "prop_1" {
			t.Fatalf("%s %v", captured.kind, captured.object)
		}
	})
}

func TestValidation(t *testing.T) {
	logx.SetQuiet(true)

	refused := []struct {
		name    string
		confirm bool // sent to /confirm on an unconfirmed intent rather than to create
		edit    func(url.Values)
		code    string
		param   any
	}{
		{"an empty confirmation_token", false, func(f url.Values) { f.Set("confirmation_token", "") }, "parameter_invalid_empty", "confirmation_token"},
		{"an empty statement_descriptor_suffix", false, func(f url.Values) { f.Set("statement_descriptor_suffix", "") }, "parameter_invalid_empty", "statement_descriptor_suffix"},
		{"an empty currency", false, func(f url.Values) { f.Set("currency", "") }, "parameter_invalid_empty", "currency"},
		{"a missing amount", false, func(f url.Values) { f.Del("amount") }, "parameter_missing", "amount"},
		{"a return_url with no scheme", false, func(f url.Values) { f.Set("return_url", "undefined/proposal/p1/checkout") }, "url_invalid", "return_url"},
		{"a return_url that is not http", false, func(f url.Values) { f.Set("return_url", "ftp://example.test/checkout") }, "url_invalid", "return_url"},
		{"confirming with nothing to pay with", false, func(f url.Values) { f.Del("confirmation_token") }, "payment_intent_unexpected_state", nil},
		{"an empty payment_method on confirm", true, func(f url.Values) { f.Set("payment_method", "") }, "parameter_invalid_empty", "payment_method"},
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
		if got[0].object["status"] != "requires_payment_method" {
			t.Fatalf("payment_intent.created shows status %v, not the status at creation", got[0].object["status"])
		}
		charge := got[1].object
		want := map[string]any{
			"id": intent["latest_charge"], "object": "charge", "amount": float64(12345), "amount_captured": float64(0),
			"amount_refunded": float64(0), "captured": false, "currency": "usd", "status": "succeeded", "paid": true,
			"livemode": false, "payment_intent": intent["id"], "payment_method": intent["payment_method"],
			"failure_code": nil, "failure_message": nil,
		}
		for k, v := range want {
			if charge[k] != v {
				t.Fatalf("charge %s = %v, want %v (%v)", k, charge[k], v, charge)
			}
		}
		if at(charge, "metadata", "proposalId") != "prop_1" || at(charge, "outcome", "type") != "authorized" || at(charge, "outcome", "network_status") != "approved_by_network" {
			t.Fatalf("charge %v", charge)
		}
		if got[2].object["status"] != "requires_capture" {
			t.Fatalf("amount_capturable_updated %v", got[2].object)
		}

		post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		got = events.wait(t, 5)[3:]
		if !reflect.DeepEqual(kinds(got), []string{"charge.captured", "payment_intent.succeeded"}) {
			t.Fatalf("events %v", kinds(got))
		}
		if c := got[0].object; c["id"] != intent["latest_charge"] || c["captured"] != true || c["amount_captured"] != float64(12345) {
			t.Fatalf("charge.captured %v", c)
		}
		if got[1].object["status"] != "succeeded" || got[1].object["amount_received"] != float64(12345) {
			t.Fatalf("payment_intent.succeeded %v", got[1].object)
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
		if c := got[1].object; c["captured"] != true || c["amount_captured"] != float64(12345) {
			t.Fatalf("charge %v", c)
		}
		if got[2].object["status"] != "succeeded" {
			t.Fatalf("payment_intent.succeeded %v", got[2].object)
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
		charge := got[1].object
		if charge["status"] != "failed" || charge["paid"] != false || charge["captured"] != false ||
			charge["failure_code"] != "card_declined" || charge["failure_message"] != "Your card has insufficient funds." {
			t.Fatalf("charge %v", charge)
		}
		wantOutcome := map[string]any{"type": "issuer_declined", "network_status": "declined_by_network", "reason": "insufficient_funds", "risk_level": "normal", "seller_message": "The bank returned the decline code `insufficient_funds`."}
		if !reflect.DeepEqual(charge["outcome"], wantOutcome) {
			t.Fatalf("outcome %v", charge["outcome"])
		}
		if got[2].object["status"] != "requires_payment_method" || at(got[2].object, "last_payment_error", "decline_code") != "insufficient_funds" {
			t.Fatalf("payment_intent.payment_failed %v", got[2].object)
		}
	})

	t.Run("a generic decline's charge says the bank gave no details", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		post(t, api, "/v1/payment_intents", hold("ctoken_decline"))

		charge := events.wait(t, 2)[1].object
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
		if !reflect.DeepEqual(kinds(got), []string{"payment_intent.created", "payment_intent.canceled"}) || got[1].object["status"] != "canceled" {
			t.Fatalf("events %v %v", kinds(got), got[1].object)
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
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("metadata[a]=1&metadata[b][c]=2&payment_method_types[0]=card&payment_method_types[1]=link&expand[]=latest_charge"))
	values, err := readForm(req)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"metadata":             map[string]any{"a": "1", "b": map[string]any{"c": "2"}},
		"payment_method_types": []any{"card", "link"},
		"expand":               []any{"latest_charge"},
	}
	if got := nest(values); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}
