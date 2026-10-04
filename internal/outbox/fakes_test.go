package outbox_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/push"
	"github.com/semper-aviation/localaws/internal/sendgrid"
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
	api := slack.New(store, []slack.Channel{{ID: "C0OPS0000A", Name: "ops"}}, false)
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

	t.Run("rejects blocks Slack would reject", func(t *testing.T) {
		cases := []struct {
			name, blocks, want string
		}{
			{"a header over 150 characters", `[{"type":"header","text":{"type":"plain_text","text":"` + strings.Repeat("h", 151) + `"}}]`, "must be less than 151 characters [json-pointer:/blocks/0/text/text]"},
			{"a section over 3000 characters", `[{"type":"divider"},{"type":"section","text":{"type":"mrkdwn","text":"` + strings.Repeat("s", 3001) + `"}}]`, "must be less than 3001 characters [json-pointer:/blocks/1/text/text]"},
			{"an empty section", `[{"type":"section","text":{"type":"mrkdwn","text":""}}]`, "must be more than 0 characters [json-pointer:/blocks/0/text/text]"},
			{"more than 50 blocks", "[" + strings.TrimSuffix(strings.Repeat(`{"type":"divider"},`, 51), ",") + "]", "no more than 50 items allowed [json-pointer:/blocks]"},
		}
		for _, c := range cases {
			before := len(store.List(outbox.Slack, 0))
			_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/x-www-form-urlencoded", url.Values{"channel": {"ops"}, "blocks": {c.blocks}}.Encode())
			errs, _ := out["errors"].([]any)
			if out["ok"] != false || out["error"] != "invalid_blocks" || len(errs) != 1 || errs[0] != c.want {
				t.Errorf("%s: %v", c.name, out)
			}
			if len(store.List(outbox.Slack, 0)) != before {
				t.Errorf("%s: captured a rejected message", c.name)
			}
		}
	})

	t.Run("rejects a message with no text or blocks", func(t *testing.T) {
		_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"ops"}`)
		if out["error"] != "no_text" {
			t.Fatalf("%v", out)
		}
	})

	t.Run("in strict mode answers channel_not_found and not_in_channel", func(t *testing.T) {
		strict := slack.New(outbox.New(10), []slack.Channel{{Name: "ops"}, {Name: "finance", NotMember: true}}, true)
		for channel, want := range map[string]any{"ops": true, "#nowhere": "channel_not_found", "finance": "not_in_channel"} {
			_, out := serve(strict, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"`+channel+`","text":"x"}`)
			got := out["ok"]
			if got != true {
				got = out["error"]
			}
			if got != want {
				t.Errorf("%s: %v", channel, out)
			}
		}
	})

	t.Run("captures a file shared with files.uploadV2's three calls", func(t *testing.T) {
		_, step1 := serve(api, "POST", "/_slack/api/files.getUploadURLExternal", "application/x-www-form-urlencoded", url.Values{"filename": {"dlq.json"}, "length": {"15"}}.Encode())
		uploadURL, _ := step1["upload_url"].(string)
		fileID, _ := step1["file_id"].(string)
		if step1["ok"] != true || !strings.HasPrefix(uploadURL, "http://example.com/_slack/upload/") || fileID == "" {
			t.Fatalf("step 1: %v", step1)
		}

		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, _ := form.CreateFormFile("body", "dlq.json")
		_, _ = part.Write([]byte(`{"jobId":"j-42"}`))
		_ = form.Close()
		rec, _ := serve(api, "POST", strings.TrimPrefix(uploadURL, "http://example.com"), form.FormDataContentType(), body.String())
		if rec.Code != 200 {
			t.Fatalf("step 2: %d %s", rec.Code, rec.Body)
		}

		files := `[{"id":"` + fileID + `","title":"Failed job"}]`
		_, step3 := serve(api, "POST", "/_slack/api/files.completeUploadExternal", "application/x-www-form-urlencoded", url.Values{"files": {files}, "channel_id": {"C0OPS0000A"}}.Encode())
		shared, _ := step3["files"].([]any)
		if step3["ok"] != true || len(shared) != 1 || shared[0].(map[string]any)["id"] != fileID {
			t.Fatalf("step 3: %v", step3)
		}
		item, _ := store.Find(outbox.Slack, "latest")
		var payload struct {
			Files []struct{ Filename, Content string }
		}
		_ = json.Unmarshal(item.Payload, &payload)
		if item.To[0] != "#ops" || item.Subject != "file: Failed job" || len(payload.Files) != 1 || payload.Files[0].Content != `{"jobId":"j-42"}` {
			t.Fatalf("captured %+v %s", item, item.Payload)
		}
	})
}

func TestTwilio(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := &twilio.API{Outbox: store}
	send := func(form url.Values) (*httptest.ResponseRecorder, map[string]any) {
		return serve(api, "POST", "/_twilio/api/2010-04-01/Accounts/AC1/Messages.json", "application/x-www-form-urlencoded", form.Encode())
	}

	t.Run("a Messaging Service send starts accepted, with no sender yet", func(t *testing.T) {
		rec, out := send(url.Values{"To": {"(500) 555-0006"}, "From": {"MG0000000000000000000000000000000"}, "ContentSid": {"HX1"}, "ContentVariables": {`{"1":"Ada"}`}})
		if rec.Code != 201 || !strings.HasPrefix(out["sid"].(string), "SM") || out["status"] != "accepted" || out["from"] != nil || out["to"] != "+15005550006" || out["messaging_service_sid"] != "MG0000000000000000000000000000000" {
			t.Fatalf("%d %v", rec.Code, out)
		}
		item, ok := store.Find(outbox.SMS, out["sid"].(string))
		if !ok || item.Subject != "template HX1" || item.To[0] != "+15005550006" {
			t.Fatalf("%+v", item)
		}
	})

	t.Run("a send from a number starts queued", func(t *testing.T) {
		_, out := send(url.Values{"To": {"+15005550006"}, "From": {"+15005550001"}, "Body": {"hi"}})
		if out["status"] != "queued" || out["from"] != "+15005550001" {
			t.Fatalf("%v", out)
		}
	})

	t.Run("rejects a To number Twilio cannot route", func(t *testing.T) {
		rec, out := send(url.Values{"To": {"555-0100"}, "From": {"+15005550001"}, "Body": {"hi"}})
		if rec.Code != 400 || out["code"] != float64(21211) {
			t.Fatalf("%d %v", rec.Code, out)
		}
	})

	cases := []struct {
		number, country, e164, national, problem string
	}{
		{"5555550100", "US", "+15555550100", "(555) 555-0100", ""},
		{"(555) 555-0100", "US", "+15555550100", "(555) 555-0100", ""},
		{"15555550100", "US", "+15555550100", "(555) 555-0100", ""},
		{"+447700900123", "", "+447700900123", "+447700900123", ""},
		{"555-0100", "US", "", "", "TOO_SHORT"},
		{"+1 555 0100", "US", "", "", "TOO_SHORT"},
		{"1555555010099", "US", "", "", "TOO_LONG"},
		{"(155) 555-0100", "US", "", "", "INVALID_BUT_POSSIBLE"},
		{"(555) 155-0100", "US", "", "", "INVALID_BUT_POSSIBLE"},
		{"555-CALL-NOW", "US", "", "", "NOT_A_NUMBER"},
	}
	for _, c := range cases {
		_, got := serve(api, "GET", "/_twilio/lookups/v2/PhoneNumbers/"+url.PathEscape(c.number)+"?CountryCode="+c.country, "", "")
		if c.problem == "" {
			if got["valid"] != true || got["phone_number"] != c.e164 || got["national_format"] != c.national {
				t.Errorf("lookup %q: %v", c.number, got)
			}
			continue
		}
		errs, _ := got["validation_errors"].([]any)
		if got["valid"] != false || len(errs) != 1 || errs[0] != c.problem {
			t.Errorf("lookup %q: %v, want %s", c.number, got, c.problem)
		}
	}
}

func TestSendGrid(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := &sendgrid.Catcher{Outbox: store}

	t.Run("accepts custom args of any JSON type and a per-personalization from", func(t *testing.T) {
		mail := `{"from":{"email":"support@example.test"},"template_id":"d-1",
			"custom_args":{"trackable":true,"emailCc":["ops@example.test"]},
			"personalizations":[{"to":[{"email":"pilot@example.test"}],"from":{"email":"broker@example.test"},
				"custom_args":{"referenceKeyId":"qro-1","additionalInfo":{"originalDestinationEmail":"pilot@example.test"}}}]}`
		rec, _ := serve(api, "POST", "/v3/mail/send", "application/json", mail)
		if rec.Code != 202 || rec.Header().Get("X-Message-Id") == "" {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		item, _ := store.Find(outbox.Mail, "latest")
		if item.From != "broker@example.test" || item.Subject != "template d-1" || item.To[0] != "pilot@example.test" {
			t.Fatalf("%+v", item)
		}
	})

	rejections := []struct {
		name, personalizations, field string
	}{
		{"an address in both to and cc", `[{"to":[{"email":"a@example.test"}],"cc":[{"email":"A@Example.test"}]}]`, "personalizations.0.cc"},
		{"an address in both to and bcc", `[{"to":[{"email":"a@example.test"}]},{"to":[{"email":"b@example.test"}],"bcc":[{"email":"b@example.test"}]}]`, "personalizations.1.bcc"},
		{"a personalization with no to", `[{"cc":[{"email":"a@example.test"}]}]`, "personalizations.0.to"},
	}
	for _, c := range rejections {
		t.Run("rejects "+c.name, func(t *testing.T) {
			rec, out := serve(api, "POST", "/v3/mail/send", "application/json",
				`{"from":{"email":"support@example.test"},"content":[{"type":"text/plain","value":"x"}],"personalizations":`+c.personalizations+`}`)
			errs, _ := out["errors"].([]any)
			if rec.Code != 400 || len(errs) != 1 || errs[0].(map[string]any)["field"] != c.field {
				t.Fatalf("%d %v", rec.Code, out)
			}
		})
	}

	verdicts := map[string]string{
		"ops@example.com":         "Valid",
		"invalid.person@acme.com": "Invalid",
		"someone@acme.invalid":    "Invalid",
		"someone@localhost":       "Invalid",
		"no-at-sign":              "Invalid",
	}
	for email, want := range verdicts {
		_, out := serve(api, "POST", "/v3/validations/email", "application/json", `{"email":"`+email+`"}`)
		if got := out["result"].(map[string]any)["verdict"]; got != want {
			t.Errorf("%s: verdict %v, want %s", email, got, want)
		}
	}
}

func TestPush(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	_, out := serve(&push.API{Outbox: store}, "POST", "/_push/send-multicast", "application/json",
		`{"tokens":["device-1","invalid-2","invalid-argument-3","mismatched-4","internal-error-5"],"notification":{"title":"Empty leg","body":"KTEB → KPBI"}}`)
	responses := out["responses"].([]any)
	if out["successCount"] != float64(1) || out["failureCount"] != float64(4) || responses[0].(map[string]any)["success"] != true {
		t.Fatalf("%v", out)
	}
	wantCodes := []string{"", "messaging/registration-token-not-registered", "messaging/invalid-argument", "messaging/mismatched-credential", "messaging/internal-error"}
	for i, want := range wantCodes[1:] {
		failed := responses[i+1].(map[string]any)
		if failed["success"] != false || failed["error"].(map[string]any)["code"] != want {
			t.Errorf("token %d: %v, want %s", i+1, failed, want)
		}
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
