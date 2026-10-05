package hooks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

func call(a *API, name string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, httptest.NewRequest("POST", "/_hooks/"+name+"/catch", strings.NewReader(`{}`)))
	return rec
}

func TestConfiguredBodyWithoutStatus(t *testing.T) {
	logx.SetQuiet(true)
	a := New(outbox.New(10), map[string]Response{"mailmodo": {Body: json.RawMessage(`{"queued":true}`)}})
	if rec := call(a, "mailmodo"); rec.Code != 200 || rec.Body.String() != `{"queued":true}` {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestStatusRange(t *testing.T) {
	logx.SetQuiet(true)
	for _, status := range []int{-1, 1, 99, 100, 101, 199, 600, 999, 1000} {
		t.Run(fmt.Sprintf("refuses %d", status), func(t *testing.T) {
			a := New(outbox.New(10), nil)
			if err := a.SetResponse("zapier", Response{Status: status}); err == nil {
				t.Fatal("accepted")
			}
			if rec := call(a, "zapier"); rec.Code != 200 {
				t.Fatalf("the hook answers %d", rec.Code)
			}
		})
	}
	for _, status := range []int{200, 302, 503, 599} {
		t.Run(fmt.Sprintf("accepts %d", status), func(t *testing.T) {
			a := New(outbox.New(10), nil)
			if err := a.SetResponse("zapier", Response{Status: status}); err != nil {
				t.Fatal(err)
			}
			if rec := call(a, "zapier"); rec.Code != status {
				t.Fatalf("the hook answers %d", rec.Code)
			}
		})
	}
}

func TestOverrides(t *testing.T) {
	logx.SetQuiet(true)
	config := map[string]Response{"zapier": {Status: 503}}
	snapshot := func(a *API) string {
		raw, _ := json.Marshal(a.Snapshot())
		return string(raw)
	}

	running := New(outbox.New(10), config)
	if got := snapshot(running); got != "{}" {
		t.Fatalf("configured responses were saved: %s", got)
	}
	_ = running.SetResponse("mailmodo", Response{Status: 500})
	saved := snapshot(running)
	if saved != `{"mailmodo":{"status":500}}` {
		t.Fatalf("saved %s", saved)
	}

	t.Run("a config edit since the override was saved still applies", func(t *testing.T) {
		a := New(outbox.New(10), map[string]Response{"zapier": {Status: 410}})
		if err := a.Restore([]byte(saved)); err != nil {
			t.Fatal(err)
		}
		if a.Response("zapier").Status != 410 || a.Response("mailmodo").Status != 500 {
			t.Fatalf("%v", a.Responses())
		}
	})
	t.Run("an old snapshot holding the configured answer pins nothing", func(t *testing.T) {
		a := New(outbox.New(10), config)
		_ = a.Restore([]byte(`{"zapier":{"status":503}}`))
		if got := snapshot(a); got != "{}" {
			t.Fatalf("saved %s", got)
		}
	})
	t.Run("status 0 goes back to the configured answer", func(t *testing.T) {
		a := New(outbox.New(10), config)
		_ = a.SetResponse("zapier", Response{Status: 200})
		_ = a.SetResponse("zapier", Response{})
		if a.Response("zapier").Status != 503 {
			t.Fatalf("%v", a.Response("zapier"))
		}
	})
	t.Run("reset clears overrides and keeps the configured answers", func(t *testing.T) {
		a := New(outbox.New(10), config)
		_ = a.SetResponse("zapier", Response{Status: 200})
		_ = a.SetResponse("mailmodo", Response{Status: 500})
		a.Reset()
		if a.Response("zapier").Status != 503 || a.Response("mailmodo").Status != http.StatusOK || snapshot(a) != "{}" {
			t.Fatalf("%v", a.Responses())
		}
	})
}

func TestNamesSkipsWebhooksLocalawsSent(t *testing.T) {
	store := outbox.New(10)
	a := New(store, nil)
	store.Add(outbox.Item{Kind: outbox.Webhook, Meta: map[string]string{"hook": "zapier"}})
	// A Nylas notification localaws sent is kept as a webhook too.
	store.Add(outbox.Item{Kind: outbox.Webhook, Meta: map[string]string{"provider": "nylas"}})
	if got := a.Names(); len(got) != 1 || got[0] != "zapier" {
		t.Fatalf("names %q", got)
	}
}
