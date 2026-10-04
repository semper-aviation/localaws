package outbox_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/push"
	"github.com/semper-aviation/localaws/internal/slack"
	"github.com/semper-aviation/localaws/internal/twilio"
)

// These cover the fakes that capture into the outbox.

func serve(h http.Handler, method, path, contentType, body string) (*httptest.ResponseRecorder, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestSlack(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := slack.New(store, []slack.Channel{{ID: "C0OPS0000A", Name: "ops"}})
	form := url.Values{"channel": {"ops"}, "text": {"Trip booked"}, "blocks": {`[{"type":"section","text":{"type":"mrkdwn","text":"*N123AB*"}}]`}}

	_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/x-www-form-urlencoded", form.Encode())
	if out["ok"] != true || out["channel"] != "C0OPS0000A" {
		t.Fatalf("%v", out)
	}
	item, _ := store.Find(outbox.Slack, "latest")
	var payload map[string]any
	_ = json.Unmarshal(item.Payload, &payload)
	if item.To[0] != "#ops" || item.Subject != "Trip booked" || payload["blocks"].([]any)[0].(map[string]any)["type"] != "section" {
		t.Fatalf("captured %+v %v", item, payload)
	}

	// A channel nobody configured is accepted and then listed.
	serve(api, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"#finance","text":"x"}`)
	_, list := serve(api, "POST", "/_slack/api/conversations.list", "", "")
	names := []string{}
	for _, c := range list["channels"].([]any) {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "finance,ops" {
		t.Fatalf("channels %v", names)
	}
}

func TestTwilio(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := &twilio.API{Outbox: store}
	form := url.Values{"To": {"+15005550006"}, "From": {"MG0000000000000000000000000000000"}, "ContentSid": {"HX1"}, "ContentVariables": {`{"1":"Ada"}`}}

	rec, out := serve(api, "POST", "/_twilio/api/2010-04-01/Accounts/AC1/Messages.json", "application/x-www-form-urlencoded", form.Encode())
	if rec.Code != 201 || !strings.HasPrefix(out["sid"].(string), "SM") || out["status"] != "queued" || out["messaging_service_sid"] != "MG0000000000000000000000000000000" {
		t.Fatalf("%d %v", rec.Code, out)
	}
	item, ok := store.Find(outbox.SMS, out["sid"].(string))
	if !ok || item.Subject != "template HX1" {
		t.Fatalf("%+v", item)
	}

	cases := []struct {
		number, country, e164 string
		valid                 bool
	}{
		{"5555550100", "US", "+15555550100", true},
		{"(555) 555-0100", "US", "+15555550100", true},
		{"15555550100", "US", "+15555550100", true},
		{"555-0100", "US", "+5550100", false},
		{"+447700900123", "", "+447700900123", true},
	}
	for _, c := range cases {
		_, got := serve(api, "GET", "/_twilio/lookups/v2/PhoneNumbers/"+url.PathEscape(c.number)+"?CountryCode="+c.country, "", "")
		if got["valid"] != c.valid || (c.valid && got["phone_number"] != c.e164) {
			t.Errorf("lookup %q: %v", c.number, got)
		}
	}
}

func TestPush(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	_, out := serve(&push.API{Outbox: store}, "POST", "/_push/send-multicast", "application/json",
		`{"tokens":["device-1","invalid-2"],"notification":{"title":"Empty leg","body":"KTEB → KPBI"}}`)
	responses := out["responses"].([]any)
	failed := responses[1].(map[string]any)
	if out["successCount"] != float64(1) || failed["success"] != false || failed["error"].(map[string]any)["code"] != "messaging/registration-token-not-registered" {
		t.Fatalf("%v", out)
	}
	if item, _ := store.Find(outbox.Push, "latest"); item.Subject != "Empty leg — KTEB → KPBI" {
		t.Fatalf("%+v", item)
	}
}

func TestHooks(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := hooks.New(store, nil)

	rec, _ := serve(api, "POST", "/_hooks/zapier/hooks/catch/1/abc/", "application/json", `{"event":"x"}`)
	if rec.Code != 200 {
		t.Fatalf("default status %d", rec.Code)
	}
	api.SetResponse("zapier", hooks.Response{Status: 503})
	rec, _ = serve(api, "POST", "/_hooks/zapier/hooks/catch/1/abc/", "application/json", `{"event":"y"}`)
	item, _ := store.Find(outbox.Webhook, "latest")
	if rec.Code != 503 || item.Meta["path"] != "/hooks/catch/1/abc/" || item.Meta["status"] != "503" || string(item.Payload) != `{"event":"y"}` {
		t.Fatalf("%d %+v", rec.Code, item)
	}
}

func TestStoreKeepsNewestPerKind(t *testing.T) {
	store := outbox.New(2)
	for i := 0; i < 3; i++ {
		store.Add(outbox.Item{Kind: outbox.SMS, Subject: string(rune('a' + i))})
	}
	store.Add(outbox.Item{Kind: outbox.Mail, Subject: "m"})
	var subjects []string
	for _, it := range store.List(outbox.SMS, 0) {
		subjects = append(subjects, it.Subject)
	}
	if strings.Join(subjects, ",") != "c,b" || store.Counts()[outbox.Mail] != 1 {
		t.Fatalf("%v %v", subjects, store.Counts())
	}

	raw, _ := json.Marshal(store.Snapshot())
	restored := outbox.New(2)
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	if got := restored.Counts(); got[outbox.SMS] != 2 || got[outbox.Mail] != 1 {
		t.Fatalf("restored %v", got)
	}
}
