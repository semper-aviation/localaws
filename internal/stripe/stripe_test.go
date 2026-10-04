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

func post(t *testing.T, api *API, path string, form url.Values) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string, _ Intent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := append([]string(nil), r.events...)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d events", n)
	return nil
}

func hold(token string) url.Values {
	return url.Values{
		"amount": {"12345"}, "currency": {"usd"}, "confirm": {"true"}, "capture_method": {"manual"},
		"confirmation_token": {token}, "metadata[proposalId]": {"prop_1"}, "metadata[client]": {"client_1"},
	}
}

func TestPaymentIntents(t *testing.T) {
	logx.SetQuiet(true)

	t.Run("a confirmed manual intent is held for capture", func(t *testing.T) {
		api, events := New(), &recorder{}
		api.OnEvent = events.add
		code, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		if code != 200 || intent["status"] != "requires_capture" || intent["amount_capturable"] != float64(12345) {
			t.Fatalf("%d %v", code, intent)
		}
		if md := intent["metadata"].(map[string]any); md["proposalId"] != "prop_1" || md["client"] != "client_1" {
			t.Fatalf("metadata %v", md)
		}
		if got := events.wait(t, 2); !reflect.DeepEqual(got, []string{"payment_intent.created", "payment_intent.amount_capturable_updated"}) {
			t.Fatalf("events %v", got)
		}

		code, captured := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/capture", url.Values{})
		if code != 200 || captured["status"] != "succeeded" || captured["amount_received"] != float64(12345) {
			t.Fatalf("%d %v", code, captured)
		}
		code, cancel := post(t, api, "/v1/payment_intents/"+intent["id"].(string)+"/cancel", url.Values{})
		if code != 400 || cancel["error"].(map[string]any)["code"] != "payment_intent_unexpected_state" {
			t.Fatalf("cancel after capture: %d %v", code, cancel)
		}
	})

	t.Run("a declined card answers 402 card_error", func(t *testing.T) {
		api := New()
		code, out := post(t, api, "/v1/payment_intents", hold("ctoken_decline"))
		e := out["error"].(map[string]any)
		if code != 402 || e["type"] != "card_error" || e["code"] != "card_declined" || e["payment_intent"].(map[string]any)["status"] != "requires_payment_method" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("3-D Secure needs action", func(t *testing.T) {
		api := New()
		_, out := post(t, api, "/v1/payment_intents", hold("ctoken_3ds"))
		if out["status"] != "requires_action" || out["next_action"] == nil {
			t.Fatalf("%v", out)
		}
	})

	t.Run("an automatic intent succeeds at once", func(t *testing.T) {
		api := New()
		form := hold("ctoken_ok")
		form.Set("capture_method", "automatic")
		_, out := post(t, api, "/v1/payment_intents", form)
		if out["status"] != "succeeded" || out["amount_received"] != float64(12345) {
			t.Fatalf("%v", out)
		}
	})

	t.Run("missing amount is a validation error", func(t *testing.T) {
		code, out := post(t, New(), "/v1/payment_intents", url.Values{"currency": {"usd"}})
		if code != 400 || out["error"].(map[string]any)["code"] != "parameter_missing" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("intents survive a restart", func(t *testing.T) {
		api := New()
		_, intent := post(t, api, "/v1/payment_intents", hold("ctoken_ok"))
		raw, _ := json.Marshal(api.Snapshot())
		restored := New()
		if err := restored.Restore(raw); err != nil {
			t.Fatal(err)
		}
		got, ok := restored.Get(intent["id"].(string))
		if !ok || got["status"] != "requires_capture" {
			t.Fatalf("%v %v", ok, got)
		}
	})
}

func TestParseFormNesting(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("metadata[a]=1&metadata[b][c]=2&payment_method_types[0]=card&payment_method_types[1]=link&expand[]=latest_charge"))
	got, err := parseForm(req)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"metadata":             map[string]any{"a": "1", "b": map[string]any{"c": "2"}},
		"payment_method_types": []any{"card", "link"},
		"expand":               []any{"latest_charge"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}
