package outbox_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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
	item, _ := store.Find(outbox.Slack, "latest", "")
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
			{"a section with neither text nor fields", `[{"type":"section"}]`, "missing required field: text [json-pointer:/blocks/0]"},
			{"a section with more than 10 fields", `[{"type":"section","fields":[` + strings.TrimSuffix(strings.Repeat(`{"type":"mrkdwn","text":"f"},`, 11), ",") + `]}]`, "no more than 10 items allowed [json-pointer:/blocks/0/fields]"},
			{"a section field over 2000 characters", `[{"type":"section","fields":[{"type":"mrkdwn","text":"` + strings.Repeat("f", 2001) + `"}]}]`, "must be less than 2001 characters [json-pointer:/blocks/0/fields/0/text]"},
			{"a header with mrkdwn text", `[{"type":"header","text":{"type":"mrkdwn","text":"*Trip*"}}]`, "must be a valid enum value [json-pointer:/blocks/0/text/type]"},
			{"a header with empty text", `[{"type":"header","text":{"type":"plain_text","text":""}}]`, "must be more than 0 characters [json-pointer:/blocks/0/text/text]"},
			{"a context block with no elements", `[{"type":"context","elements":[]}]`, "missing required field: elements [json-pointer:/blocks/0]"},
			{"a context block with more than 10 elements", `[{"type":"context","elements":[` + strings.TrimSuffix(strings.Repeat(`{"type":"mrkdwn","text":"c"},`, 11), ",") + `]}]`, "no more than 10 items allowed [json-pointer:/blocks/0/elements]"},
			{"a context element over 3000 characters", `[{"type":"context","elements":[{"type":"plain_text","text":"` + strings.Repeat("c", 3001) + `"}]}]`, "must be less than 3001 characters [json-pointer:/blocks/0/elements/0/text]"},
			{"a block_id over 255 characters", `[{"type":"divider","block_id":"` + strings.Repeat("b", 256) + `"}]`, "must be less than 256 characters [json-pointer:/blocks/0/block_id]"},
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

	t.Run("accepts a section whose fields stand in for its text", func(t *testing.T) {
		blocks := `[{"type":"section","fields":[{"type":"mrkdwn","text":"*Tail*"},{"type":"plain_text","text":"N123AB"}]}]`
		_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/x-www-form-urlencoded", url.Values{"channel": {"ops"}, "blocks": {blocks}}.Encode())
		if out["ok"] != true {
			t.Fatalf("%v", out)
		}
	})

	t.Run("refuses messages Slack would refuse", func(t *testing.T) {
		cases := []struct {
			name, body, want string
		}{
			{"no text or blocks", `{"channel":"ops"}`, "no_text"},
			{"blocks that are not an array", `{"channel":"ops","blocks":{"type":"divider"}}`, "invalid_blocks_format"},
			{"more than 100 attachments", `{"channel":"ops","attachments":[` + strings.TrimSuffix(strings.Repeat(`{"text":"a"},`, 101), ",") + `]}`, "too_many_attachments"},
		}
		for _, c := range cases {
			before := len(store.List(outbox.Slack, 0))
			_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/json", c.body)
			if out["ok"] != false || out["error"] != c.want {
				t.Errorf("%s: %v", c.name, out)
			}
			if len(store.List(outbox.Slack, 0)) != before {
				t.Errorf("%s: captured a refused message", c.name)
			}
		}
	})

	t.Run("truncates text over 40000 characters instead of refusing it", func(t *testing.T) {
		_, out := serve(api, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"ops","text":"`+strings.Repeat("é", 40001)+`"}`)
		message, _ := out["message"].(map[string]any)
		text, _ := message["text"].(string)
		if out["ok"] != true || len([]rune(text)) != 40000 {
			t.Fatalf("ok %v, %d characters", out["ok"], len([]rune(text)))
		}
	})

	t.Run("in strict mode answers channel_not_found, not_in_channel and is_archived", func(t *testing.T) {
		strict := slack.New(outbox.New(10), []slack.Channel{{Name: "ops"}, {Name: "finance", NotMember: true}, {Name: "old-ops", Archived: true}}, true)
		for channel, want := range map[string]any{"ops": true, "#nowhere": "channel_not_found", "finance": "not_in_channel", "old-ops": "is_archived"} {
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

	t.Run("pages conversations.list", func(t *testing.T) {
		paged := slack.New(outbox.New(10), []slack.Channel{{Name: "alpha"}, {Name: "bravo", Archived: true}, {Name: "charlie"}}, false)
		list := func(form url.Values) map[string]any {
			_, out := serve(paged, "POST", "/_slack/api/conversations.list", "application/x-www-form-urlencoded", form.Encode())
			return out
		}
		names := func(out map[string]any) string {
			var got []string
			for _, c := range out["channels"].([]any) {
				got = append(got, c.(map[string]any)["name"].(string))
			}
			return strings.Join(got, ",")
		}

		first := list(url.Values{"limit": {"2"}})
		cursor := first["response_metadata"].(map[string]any)["next_cursor"].(string)
		if names(first) != "alpha,bravo" || cursor == "" {
			t.Fatalf("first page %v", first)
		}
		second := list(url.Values{"limit": {"2"}, "cursor": {cursor}})
		if names(second) != "charlie" || second["response_metadata"].(map[string]any)["next_cursor"] != "" {
			t.Fatalf("second page %v", second)
		}
		// exclude_archived filters the page after it is taken.
		if got := names(list(url.Values{"limit": {"2"}, "exclude_archived": {"true"}})); got != "alpha" {
			t.Fatalf("excluding archived: %s", got)
		}
		for _, c := range []struct{ name, form, want string }{
			{"a cursor it did not hand out", "cursor=bm90LWEtY3Vyc29y", "invalid_cursor"},
			{"a limit that is not a number", "limit=lots", "invalid_limit"},
		} {
			_, out := serve(paged, "POST", "/_slack/api/conversations.list", "application/x-www-form-urlencoded", c.form)
			if out["error"] != c.want {
				t.Errorf("%s: %v", c.name, out)
			}
		}
	})

	t.Run("a restart keeps configured channels' flags and does not teach strict mode", func(t *testing.T) {
		earlier := outbox.New(10)
		before := slack.New(earlier, nil, false)
		for _, channel := range []string{"old-ops", "finance", "random"} {
			serve(before, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"`+channel+`","text":"x"}`)
		}
		configured := []slack.Channel{{Name: "old-ops", Archived: true}, {ID: "C0FIN0000A", Name: "finance", NotMember: true}}
		for _, strict := range []bool{false, true} {
			after := slack.New(earlier, configured, strict)
			want := map[string]any{"old-ops": "is_archived", "finance": "not_in_channel", "random": true}
			if strict {
				want["random"] = "channel_not_found"
			}
			for channel, w := range want {
				_, out := serve(after, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"`+channel+`","text":"x"}`)
				got := out["ok"]
				if got != true {
					got = out["error"]
				}
				if got != w {
					t.Errorf("strict %v, %s: %v", strict, channel, out)
				}
			}
			_, list := serve(after, "POST", "/_slack/api/conversations.list", "", "")
			finance := 0
			for _, c := range list["channels"].([]any) {
				if c.(map[string]any)["name"] == "finance" {
					finance++
				}
			}
			if finance != 1 {
				t.Errorf("strict %v: finance listed %d times", strict, finance)
			}
		}
	})

	t.Run("answers invalid_cursor to a cursor past the end instead of panicking", func(t *testing.T) {
		cursor := base64.StdEncoding.EncodeToString([]byte("offset:9223372036854775807"))
		_, out := serve(api, "POST", "/_slack/api/conversations.list", "application/x-www-form-urlencoded", url.Values{"cursor": {cursor}, "limit": {"2"}}.Encode())
		if out["error"] != "invalid_cursor" {
			t.Fatalf("%v", out)
		}
	})

	t.Run("cuts a long summary between characters", func(t *testing.T) {
		serve(api, "POST", "/_slack/api/chat.postMessage", "application/json", `{"channel":"ops","text":"`+strings.Repeat("é", 200)+`"}`)
		item, _ := store.Find(outbox.Slack, "latest", "")
		if !utf8.ValidString(item.Subject) || item.Subject != strings.Repeat("é", 140)+"…" {
			t.Fatalf("subject %q", item.Subject)
		}
	})

	t.Run("refuses a file named twice in one share, and keeps answering afterwards", func(t *testing.T) {
		_, step1 := serve(api, "POST", "/_slack/api/files.getUploadURLExternal", "application/x-www-form-urlencoded", url.Values{"filename": {"a.txt"}, "length": {"1"}}.Encode())
		fileID := step1["file_id"].(string)
		serve(api, "POST", strings.TrimPrefix(step1["upload_url"].(string), "http://example.com"), "application/octet-stream", "a")
		files := `[{"id":"` + fileID + `"},{"id":"` + fileID + `"}]`
		_, twice := serve(api, "POST", "/_slack/api/files.completeUploadExternal", "application/x-www-form-urlencoded", url.Values{"files": {files}, "channel_id": {"C0OPS0000A"}}.Encode())
		if twice["error"] != "invalid_arguments" {
			t.Fatalf("%v", twice)
		}
		done := make(chan map[string]any)
		go func() {
			_, once := serve(api, "POST", "/_slack/api/files.completeUploadExternal", "application/x-www-form-urlencoded", url.Values{"files": {`[{"id":"` + fileID + `"}]`}, "channel_id": {"C0OPS0000A"}}.Encode())
			done <- once
		}()
		select {
		case once := <-done:
			if once["ok"] != true {
				t.Fatalf("%v", once)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Slack stopped answering")
		}
	})

	t.Run("requires a length to hand out an upload URL", func(t *testing.T) {
		_, out := serve(api, "POST", "/_slack/api/files.getUploadURLExternal", "application/x-www-form-urlencoded", url.Values{"filename": {"dlq.json"}}.Encode())
		if out["ok"] != false || out["error"] != "invalid_arguments" {
			t.Fatalf("%v", out)
		}
	})

	t.Run("keeps an upload whose share was refused", func(t *testing.T) {
		strict := slack.New(outbox.New(10), []slack.Channel{{ID: "C0OPS0000A", Name: "ops"}, {ID: "C0FIN0000A", Name: "finance", NotMember: true}}, true)
		_, step1 := serve(strict, "POST", "/_slack/api/files.getUploadURLExternal", "application/x-www-form-urlencoded", url.Values{"filename": {"a.txt"}, "length": {"1"}}.Encode())
		fileID := step1["file_id"].(string)
		serve(strict, "POST", strings.TrimPrefix(step1["upload_url"].(string), "http://example.com"), "application/octet-stream", "a")
		files := `[{"id":"` + fileID + `"}]`

		_, refused := serve(strict, "POST", "/_slack/api/files.completeUploadExternal", "application/x-www-form-urlencoded", url.Values{"files": {files}, "channel_id": {"C0FIN0000A"}}.Encode())
		_, shared := serve(strict, "POST", "/_slack/api/files.completeUploadExternal", "application/x-www-form-urlencoded", url.Values{"files": {files}, "channel_id": {"C0OPS0000A"}}.Encode())
		if refused["error"] != "not_in_channel" || shared["ok"] != true {
			t.Fatalf("refused %v, then %v", refused, shared)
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
		item, _ := store.Find(outbox.Slack, "latest", "")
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
		item, ok := store.Find(outbox.SMS, out["sid"].(string), "sid")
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

	t.Run("a Messaging Service send from one of its numbers starts queued", func(t *testing.T) {
		_, out := send(url.Values{"To": {"+15005550006"}, "MessagingServiceSid": {"MG0000000000000000000000000000000"}, "From": {"+15005550007"}, "Body": {"hi"}})
		if out["status"] != "queued" || out["from"] != "+15005550007" || out["messaging_service_sid"] != "MG0000000000000000000000000000000" {
			t.Fatalf("%v", out)
		}
	})

	t.Run("finds a message by its own SID under its own account only", func(t *testing.T) {
		_, sent := send(url.Values{"To": {"+15005550006"}, "From": {"+15005550001"}, "Body": {"hi"}})
		sid := sent["sid"].(string)
		if rec, out := serve(api, "GET", "/_twilio/api/2010-04-01/Accounts/AC1/Messages/"+sid+".json", "", ""); rec.Code != 200 || out["sid"] != sid {
			t.Fatalf("own SID: %d %v", rec.Code, out)
		}
		for _, path := range []string{"/Accounts/AC1/Messages/AC1.json", "/Accounts/AC2/Messages/" + sid + ".json", "/Accounts/AC1/Messages/latest.json"} {
			if rec, out := serve(api, "GET", "/_twilio/api/2010-04-01"+path, "", ""); rec.Code != 404 || out["code"] != float64(20404) {
				t.Errorf("%s: %d %v", path, rec.Code, out)
			}
		}
	})

	t.Run("sends to an E.164 number in a country Lookup has no plan for", func(t *testing.T) {
		rec, out := send(url.Values{"To": {"+8613812345678"}, "From": {"+15005550001"}, "Body": {"hi"}})
		if rec.Code != 201 || out["to"] != "+8613812345678" {
			t.Fatalf("%d %v", rec.Code, out)
		}
	})

	t.Run("reports queued, sent and delivered for a Messaging Service send, sent and delivered otherwise", func(t *testing.T) {
		service := strings.Join(twilio.DeliveryCallbacks(outbox.Item{Meta: map[string]string{"status": "accepted"}}), ",")
		number := strings.Join(twilio.DeliveryCallbacks(outbox.Item{Meta: map[string]string{"status": "queued"}}), ",")
		if service != "queued,sent,delivered" || number != "sent,delivered" {
			t.Fatalf("Messaging Service %s, number %s", service, number)
		}
	})

	rejections := []struct {
		name string
		form url.Values
		code float64
	}{
		{"no To", url.Values{"From": {"+15005550006"}, "Body": {"hi"}}, 21604},
		{"no From or MessagingServiceSid", url.Values{"To": {"+15005550006"}, "Body": {"hi"}}, 21603},
		{"no Body, MediaUrl or ContentSid", url.Values{"To": {"+15005550006"}, "From": {"+15005550006"}}, 21602},
		{"a To Twilio cannot route", url.Values{"To": {"555-0100"}, "From": {"+15005550006"}, "Body": {"hi"}}, 21211},
		{"a Body over 1600 characters", url.Values{"To": {"+15005550006"}, "From": {"+15005550006"}, "Body": {strings.Repeat("b", 1601)}}, 21617},
		{"ContentVariables that are not JSON", url.Values{"To": {"+15005550006"}, "From": {"MG0000000000000000000000000000000"}, "ContentSid": {"HX1"}, "ContentVariables": {"{1:Ada}"}}, 21656},
		// Twilio's magic test numbers.
		{"the invalid test number", url.Values{"To": {"+15005550001"}, "From": {"+15005550006"}, "Body": {"hi"}}, 21211},
		{"the unroutable test number", url.Values{"To": {"+15005550002"}, "From": {"+15005550006"}, "Body": {"hi"}}, 21612},
		{"the test number without international permission", url.Values{"To": {"+15005550003"}, "From": {"+15005550006"}, "Body": {"hi"}}, 21408},
		{"the unsubscribed test number", url.Values{"To": {"+15005550004"}, "From": {"MG0000000000000000000000000000000"}, "ContentSid": {"HX1"}}, 21610},
		{"the test number that cannot receive SMS", url.Values{"To": {"+15005550009"}, "From": {"+15005550006"}, "Body": {"hi"}}, 21614},
	}
	for _, c := range rejections {
		t.Run("rejects "+c.name, func(t *testing.T) {
			before := len(store.List(outbox.SMS, 0))
			rec, out := send(c.form)
			if rec.Code != 400 || out["code"] != c.code || out["status"] != float64(400) || out["more_info"] != fmt.Sprintf("https://www.twilio.com/docs/errors/%d", int(c.code)) {
				t.Fatalf("%d %v", rec.Code, out)
			}
			if len(store.List(outbox.SMS, 0)) != before {
				t.Fatal("captured a rejected message")
			}
		})
	}

	cases := []struct {
		number, country, e164, national, problem string
	}{
		{"5555550100", "US", "+15555550100", "(555) 555-0100", ""},
		{"(555) 555-0100", "US", "+15555550100", "(555) 555-0100", ""},
		{"15555550100", "US", "+15555550100", "(555) 555-0100", ""},
		{"5555550100", "CA", "+15555550100", "(555) 555-0100", ""},
		{"+447700900123", "", "+447700900123", "07700 900123", ""},
		// National numbers read with CountryCode's trunk prefix and format.
		{"07400123456", "GB", "+447400123456", "07400 123456", ""},
		{"447700900123", "GB", "+447700900123", "07700 900123", ""},
		{"0851234567", "IE", "+353851234567", "085 123 4567", ""},
		{"0612345678", "FR", "+33612345678", "06 12 34 56 78", ""},
		{"015123456789", "DE", "+4915123456789", "01512 3456789", ""},
		{"612345678", "ES", "+34612345678", "612 34 56 78", ""},
		{"3123456789", "IT", "+393123456789", "312 345 6789", ""},
		{"0612345678", "NL", "+31612345678", "06 12345678", ""},
		{"0781234567", "CH", "+41781234567", "078 123 45 67", ""},
		{"0412345678", "AU", "+61412345678", "0412 345 678", ""},
		{"0211234567", "NZ", "+64211234567", "021 123 4567", ""},
		{"5512345678", "MX", "+525512345678", "55 1234 5678", ""},
		{"11912345678", "BR", "+5511912345678", "(11) 91234-5678", ""},
		{"09012345678", "JP", "+819012345678", "090-1234-5678", ""},
		{"9876543210", "IN", "+919876543210", "098765 43210", ""},
		{"0821234567", "ZA", "+27821234567", "082 123 4567", ""},
		{"0501234567", "AE", "+971501234567", "050 123 4567", ""},
		{"7875550123", "PR", "+17875550123", "(787) 555-0123", ""},
		{"555-0100", "US", "", "", "TOO_SHORT"},
		{"+1 555 0100", "US", "", "", "TOO_SHORT"},
		{"1555555010099", "US", "", "", "TOO_LONG"},
		{"(155) 555-0100", "US", "", "", "INVALID_BUT_POSSIBLE"},
		{"(555) 155-0100", "US", "", "", "INVALID_BUT_POSSIBLE"},
		{"555-CALL-NOW", "US", "", "", "NOT_A_NUMBER"},
		{"100000", "FR", "", "", "TOO_SHORT"},
		{"07700", "GB", "", "", "TOO_SHORT"},
		{"0700900123456", "GB", "", "", "TOO_LONG"},
		{"13812345678", "CN", "", "", "INVALID_COUNTRY_CODE"},
		{"+8613812345678", "", "", "", "INVALID_COUNTRY_CODE"},
	}
	for _, c := range cases {
		_, got := serve(api, "GET", "/_twilio/lookups/v2/PhoneNumbers/"+url.PathEscape(c.number)+"?CountryCode="+c.country, "", "")
		if _, ok := got["sms_pumping_risk"]; !ok {
			t.Errorf("lookup %q: a field is missing: %v", c.number, got)
		}
		if c.problem == "" {
			if got["valid"] != true || got["phone_number"] != c.e164 || got["national_format"] != c.national || got["validation_errors"] != nil {
				t.Errorf("lookup %q: %v", c.number, got)
			}
			continue
		}
		errs, _ := got["validation_errors"].([]any)
		if got["valid"] != false || len(errs) != 1 || errs[0] != c.problem || got["phone_number"] != c.number {
			t.Errorf("lookup %q: %v, want %s", c.number, got, c.problem)
		}
		if got["country_code"] != nil || got["calling_country_code"] != nil || got["national_format"] != nil {
			t.Errorf("lookup %q: an invalid number has a country or national format: %v", c.number, got)
		}
	}

	countries := []struct {
		number, country string
		code, calling   any
	}{
		{"5555550100", "US", "US", "1"},
		{"5555550100", "CA", "CA", "1"},
		{"+15555550100", "GB", "US", "1"},
		{"+447700900123", "GB", "GB", "44"},
		{"+447700900123", "", "GB", "44"},
		{"+447700900123", "US", "GB", "44"},
		{"07400123456", "GB", "GB", "44"},
		{"+14165550123", "US", "CA", "1"},
		{"+17875550123", "", "PR", "1"},
		{"5555550100", "PR", "PR", "1"},
	}
	for _, c := range countries {
		_, got := serve(api, "GET", "/_twilio/lookups/v2/PhoneNumbers/"+url.PathEscape(c.number)+"?CountryCode="+c.country, "", "")
		if got["country_code"] != c.code || got["calling_country_code"] != c.calling {
			t.Errorf("lookup %q in %s: country %v, calling code %v", c.number, c.country, got["country_code"], got["calling_country_code"])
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
		item, _ := store.Find(outbox.Mail, "latest", "")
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

	// A send that passes every check, varied one field at a time below.
	const from, to, plain = `"from":{"email":"support@example.test"}`, `"personalizations":[{"to":[{"email":"a@example.test"}]}]`, `"content":[{"type":"text/plain","value":"x"}]`
	mail := func(fields ...string) string { return "{" + strings.Join(fields, ",") + "}" }
	tooLate := fmt.Sprint(time.Now().Add(73 * time.Hour).Unix())
	thousandAndOne := make([]string, 1001)
	for i := range thousandAndOne {
		thousandAndOne[i] = fmt.Sprintf(`{"email":"r%d@example.test"}`, i)
	}

	refusals := []struct {
		name, body, field string
	}{
		{"no subject and no template", mail(from, to, plain), "subject"},
		{"more than 1000 recipients", mail(from, `"personalizations":[{"to":[`+strings.Join(thousandAndOne, ",")+`]}]`, `"subject":"s"`, plain), "personalizations"},
		{"an empty content value", mail(from, to, `"subject":"s"`, `"content":[{"type":"text/html","value":""}]`), "content.0.value"},
		{"text/html before text/plain", mail(from, to, `"subject":"s"`, `"content":[{"type":"text/html","value":"<p>x</p>"},{"type":"text/plain","value":"x"}]`), "content.1.type"},
		{"more than 10 categories", mail(from, to, `"subject":"s"`, plain, `"categories":["1","2","3","4","5","6","7","8","9","10","11"]`), "categories"},
		{"a category over 255 characters", mail(from, to, `"subject":"s"`, plain, `"categories":["`+strings.Repeat("c", 256)+`"]`), "categories"},
		{"a category given twice", mail(from, to, `"subject":"s"`, plain, `"categories":["quotes","quotes"]`), "categories"},
		{"a non-ASCII category", mail(from, to, `"subject":"s"`, plain, `"categories":["café"]`), "categories"},
		{"empty custom_args", mail(from, to, `"subject":"s"`, plain, `"custom_args":{}`), "custom_args"},
		{"empty personalization custom_args", mail(from, `"personalizations":[{"to":[{"email":"a@example.test"}],"custom_args":{}}]`, `"subject":"s"`, plain), "personalizations.0.custom_args"},
		{"a send_at more than 72 hours ahead", mail(from, to, `"subject":"s"`, plain, `"send_at":`+tooLate), "send_at"},
		{"a personalization send_at more than 72 hours ahead", mail(from, `"personalizations":[{"to":[{"email":"a@example.test"}],"send_at":`+tooLate+`}]`, `"subject":"s"`, plain), "personalizations.0.send_at"},
		{"both reply_to and reply_to_list", mail(from, to, `"subject":"s"`, plain, `"reply_to":{"email":"r@example.test"}`, `"reply_to_list":[{"email":"q@example.test"}]`), "reply_to_list"},
		{"an attachment that is not base64", mail(from, to, `"subject":"s"`, plain, `"attachments":[{"content":"not base64!","filename":"a.pdf"}]`), "attachments.0.content"},
		{"an attachment with no filename", mail(from, to, `"subject":"s"`, plain, `"attachments":[{"content":"JVBERi0="}]`), "attachments.0.filename"},
		{"an attachment disposition other than inline or attachment", mail(from, to, `"subject":"s"`, plain, `"attachments":[{"content":"JVBERi0=","filename":"a.pdf","disposition":"download"}]`), "attachments.0.disposition"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			before := len(store.List(outbox.Mail, 0))
			rec, out := serve(api, "POST", "/v3/mail/send", "application/json", c.body)
			errs, _ := out["errors"].([]any)
			if rec.Code != 400 || len(errs) != 1 || errs[0].(map[string]any)["field"] != c.field {
				t.Fatalf("%d %v", rec.Code, out)
			}
			if len(store.List(outbox.Mail, 0)) != before {
				t.Fatal("caught a refused send")
			}
		})
	}

	accepted := []struct {
		name, body string
	}{
		{"no message subject when every personalization has one", mail(from, `"personalizations":[{"to":[{"email":"a@example.test"}],"subject":"one"},{"to":[{"email":"b@example.test"}],"subject":"two"}]`, plain)},
		{"text/plain, then text/html, then another type", mail(from, to, `"subject":"s"`, `"content":[{"type":"text/plain","value":"x"},{"type":"text/html","value":"<p>x</p>"},{"type":"text/calendar","value":"BEGIN:VCALENDAR"}]`)},
		{"a base64 attachment shown inline", mail(from, to, `"subject":"s"`, plain, `"attachments":[{"content":"JVBERi0=","filename":"a.pdf","disposition":"inline","content_id":"logo"}]`)},
		{"a send_at within 72 hours", mail(from, to, `"subject":"s"`, plain, `"send_at":`+fmt.Sprint(time.Now().Add(71*time.Hour).Unix()))},
	}
	for _, c := range accepted {
		t.Run("accepts "+c.name, func(t *testing.T) {
			if rec, _ := serve(api, "POST", "/v3/mail/send", "application/json", c.body); rec.Code != 202 {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}

	t.Run("answers 413 for a send over 30MB", func(t *testing.T) {
		rec, _ := serve(api, "POST", "/v3/mail/send", "application/json", strings.Repeat(" ", 30*1024*1024+1))
		if rec.Code != 413 {
			t.Fatalf("%d", rec.Code)
		}
	})

	verdicts := map[string]string{
		"ops@example.com":         "Valid",
		"invalid.person@acme.com": "Invalid",
		"someone@acme.invalid":    "Invalid",
		"someone@localhost":       "Invalid",
		"no-at-sign":              "Invalid",
		"risky.person@acme.com":   "Risky",
	}
	for email, want := range verdicts {
		_, out := serve(api, "POST", "/v3/validations/email", "application/json", `{"email":"`+email+`"}`)
		if got := out["result"].(map[string]any)["verdict"]; got != want {
			t.Errorf("%s: verdict %v, want %s", email, got, want)
		}
	}

	t.Run("answers email validation with the documented result fields", func(t *testing.T) {
		validate := func(body string) (map[string]any, map[string]any) {
			var out struct {
				Result map[string]any `json:"result"`
			}
			rec, _ := serve(api, "POST", "/v3/validations/email", "application/json", body)
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			checks, _ := out.Result["checks"].(map[string]any)
			domain, _ := checks["domain"].(map[string]any)
			return out.Result, domain
		}
		result, domain := validate(`{"email":"Pilot@Acme.com","source":"signup"}`)
		if result["local"] != "Pilot" || result["host"] != "Acme.com" || result["source"] != "signup" || domain["has_valid_address_syntax"] != true || domain["has_mx_or_a_record"] != true {
			t.Fatalf("%v", result)
		}
		result, domain = validate(`{"email":"no-at-sign"}`)
		if _, ok := result["source"]; ok || domain["has_valid_address_syntax"] != false {
			t.Fatalf("%v", result)
		}
	})
}

func TestPush(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(10)
	api := &push.API{Outbox: store}
	_, out := serve(api, "POST", "/_push/send-multicast", "application/json",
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
	if item, _ := store.Find(outbox.Push, "latest", ""); item.Subject != "Empty leg — KTEB → KPBI" {
		t.Fatalf("%+v", item)
	}

	tokens := make([]string, 501)
	for i := range tokens {
		tokens[i] = fmt.Sprintf(`"device-%d"`, i)
	}
	refusals := []struct {
		name, body, want string
	}{
		{"no tokens", `{"tokens":[],"notification":{"title":"t"}}`, "messaging/invalid-argument"},
		{"more than 500 tokens", `{"tokens":[` + strings.Join(tokens, ",") + `],"notification":{"title":"t"}}`, "messaging/invalid-argument"},
		{"a data value that is not a string", `{"tokens":["device-1"],"data":{"quoteId":42}}`, "messaging/invalid-payload"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			before := len(store.List(outbox.Push, 0))
			rec, out := serve(api, "POST", "/_push/send-multicast", "application/json", c.body)
			if message, _ := out["error"].(string); rec.Code != 400 || !strings.HasPrefix(message, c.want+":") {
				t.Fatalf("%d %v", rec.Code, out)
			}
			if len(store.List(outbox.Push, 0)) != before {
				t.Fatal("captured a refused send")
			}
		})
	}

	t.Run("fails every token when a data key is reserved", func(t *testing.T) {
		_, out := serve(api, "POST", "/_push/send-multicast", "application/json", `{"tokens":["device-1","device-2"],"data":{"google.c.a.e":"1"}}`)
		responses := out["responses"].([]any)
		if out["successCount"] != float64(0) || out["failureCount"] != float64(2) {
			t.Fatalf("%v", out)
		}
		for i, r := range responses {
			if r.(map[string]any)["error"].(map[string]any)["code"] != "messaging/invalid-argument" {
				t.Errorf("token %d: %v", i, r)
			}
		}
	})
}

// TestPushFCMv1 covers FCM's HTTP v1 send, which firebase-admin uses.
func TestPushFCMv1(t *testing.T) {
	logx.SetQuiet(true)
	store := outbox.New(50)
	api := &push.API{Outbox: store}
	const path = "/_push/v1/projects/goodwin-sandbox/messages:send"
	send := func(body string) (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer ya29.localaws-x")
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}
	// fcmCode is the errorCode of the FcmError detail, as the SDK reads it.
	fcmCode := func(out map[string]any) string {
		e, _ := out["error"].(map[string]any)
		details, _ := e["details"].([]any)
		for _, d := range details {
			if d := d.(map[string]any); d["@type"] == "type.googleapis.com/google.firebase.fcm.v1.FcmError" {
				return d["errorCode"].(string)
			}
		}
		return ""
	}

	t.Run("sends to a token and catches it", func(t *testing.T) {
		rec, out := send(`{"message":{"token":"device-1","notification":{"title":"Empty leg","body":"KTEB → KPBI"},"data":{"quoteId":"q-1"},"android":{"priority":"high"},"apns":{"payload":{"aps":{"sound":"default"}}},"fcm_options":{"analytics_label":"legs"}}}`)
		name, _ := out["name"].(string)
		if rec.Code != 200 || !strings.HasPrefix(name, "projects/goodwin-sandbox/messages/") {
			t.Fatalf("%d %v", rec.Code, out)
		}
		item, _ := store.Find(outbox.Push, "latest", "")
		if item.To[0] != "device-1" || item.Subject != "Empty leg — KTEB → KPBI" || item.Meta["messageId"] != name || item.Meta["delivered"] != "1" || item.Meta["project"] != "goodwin-sandbox" {
			t.Fatalf("%+v", item)
		}
	})
	t.Run("sends to a topic", func(t *testing.T) {
		if rec, out := send(`{"message":{"topic":"empty-legs","data":{"leg":"KTEB-KPBI"}}}`); rec.Code != 200 {
			t.Fatalf("%d %v", rec.Code, out)
		}
		if item, _ := store.Find(outbox.Push, "latest", ""); item.To[0] != "/topics/empty-legs" || item.Subject != "(data message)" {
			t.Fatalf("%+v", item)
		}
	})

	t.Run("answers a token's failure as FCM v1 does, and catches the attempt", func(t *testing.T) {
		cases := []struct {
			token, status, errorCode string
			code                     int
		}{
			{"invalid-1", "NOT_FOUND", "UNREGISTERED", 404},
			{"invalid-argument-2", "INVALID_ARGUMENT", "INVALID_ARGUMENT", 400},
			{"mismatched-3", "PERMISSION_DENIED", "SENDER_ID_MISMATCH", 403},
			{"internal-error-4", "INTERNAL", "INTERNAL", 500},
			{"unavailable-5", "UNAVAILABLE", "UNAVAILABLE", 503},
			{"quota-exceeded-6", "RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", 429},
		}
		for _, c := range cases {
			t.Run(c.token, func(t *testing.T) {
				rec, out := send(`{"message":{"token":"` + c.token + `"}}`)
				e, _ := out["error"].(map[string]any)
				if rec.Code != c.code || e["code"] != float64(c.code) || e["status"] != c.status || fcmCode(out) != c.errorCode {
					t.Fatalf("%d %v", rec.Code, out)
				}
				item, _ := store.Find(outbox.Push, "latest", "")
				if item.To[0] != c.token || item.Meta["error"] != c.errorCode || item.Meta["failed"] != "1" {
					t.Fatalf("%+v", item)
				}
			})
		}
	})

	t.Run("refuses what FCM refuses, catching nothing", func(t *testing.T) {
		cases := []struct {
			name, body, message, errorCode string
		}{
			{"no message target", `{"message":{"notification":{"title":"t"}}}`, "Recipient of the message is not set.", "INVALID_ARGUMENT"},
			{"two targets", `{"message":{"token":"device-1","topic":"legs"}}`, "Invalid JSON payload received. Oneof field 'target' is already set. Cannot set 'topic'", ""},
			{"an unknown request field", `{"message":{"token":"device-1"},"dry_run":true}`, `Invalid JSON payload received. Unknown name "dry_run": Cannot find field.`, ""},
			{"an unknown message field", `{"message":{"token":"device-1","priority":"high"}}`, `Invalid JSON payload received. Unknown name "priority" at 'message': Cannot find field.`, ""},
			{"an unknown notification field", `{"message":{"token":"device-1","notification":{"title":"t","sound":"default"}}}`, `Invalid JSON payload received. Unknown name "sound" at 'message.notification': Cannot find field.`, ""},
			{"a data value that is not a string", `{"message":{"token":"device-1","data":{"leg":"KTEB","quoteId":42}}}`, "Invalid value at 'message.data[1].value' (TYPE_STRING), 42", ""},
			{"a reserved data key", `{"message":{"token":"device-1","data":{"google.c.a.e":"1"}}}`, "Request contains an invalid argument.", "INVALID_ARGUMENT"},
			{"a body that is not JSON", `message=hi`, "Invalid JSON payload received. Expected an object.", ""},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				before := len(store.List(outbox.Push, 0))
				rec, out := send(c.body)
				e, _ := out["error"].(map[string]any)
				if rec.Code != 400 || e["status"] != "INVALID_ARGUMENT" || e["message"] != c.message || fcmCode(out) != c.errorCode {
					t.Fatalf("%d %v", rec.Code, out)
				}
				if len(store.List(outbox.Push, 0)) != before {
					t.Fatal("captured a refused send")
				}
			})
		}
	})

	t.Run("a dry run is checked but not caught", func(t *testing.T) {
		before := len(store.List(outbox.Push, 0))
		if _, out := send(`{"message":{"token":"device-1"},"validate_only":true}`); out["name"] != "projects/goodwin-sandbox/messages/fake_message_id" {
			t.Fatalf("%v", out)
		}
		if rec, out := send(`{"message":{"token":"invalid-1"},"validate_only":true}`); rec.Code != 404 || fcmCode(out) != "UNREGISTERED" {
			t.Fatalf("%d %v", rec.Code, out)
		}
		if len(store.List(outbox.Push, 0)) != before {
			t.Fatal("caught a dry run")
		}
	})

	t.Run("wants an OAuth access token", func(t *testing.T) {
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"message":{"token":"device-1"}}`))
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		var out map[string]map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != 401 || out["error"]["status"] != "UNAUTHENTICATED" {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})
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
	item, _ := store.Find(outbox.Webhook, "latest", "")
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

func TestStoreMeta(t *testing.T) {
	t.Run("updates never race readers encoding what they were handed", func(t *testing.T) {
		store := outbox.New(10)
		item := store.Add(outbox.Item{Kind: outbox.SMS, Meta: map[string]string{"sid": "SM1", "status": "queued"}})
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for _, read := range []func() any{
			func() any { return store.Snapshot() },
			func() any { return store.List(outbox.SMS, 0) },
			func() any { got, _ := store.Find(outbox.SMS, "SM1", "sid"); return got },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_, _ = json.Marshal(read())
					}
				}
			}()
		}
		for i := 0; i < 2000; i++ {
			store.Update(item.ID, map[string]string{"status": fmt.Sprint(i), fmt.Sprint("k", i%7): "v"})
		}
		close(stop)
		wg.Wait()
		if got, _ := store.Get(item.ID); got.Meta["status"] != "1999" || got.Meta["sid"] != "SM1" {
			t.Fatalf("meta %v", got.Meta)
		}
	})

	t.Run("an update leaves an item handed out earlier as it was", func(t *testing.T) {
		store := outbox.New(10)
		item := store.Add(outbox.Item{Kind: outbox.SMS, Meta: map[string]string{"status": "queued"}})
		before, _ := store.Get(item.ID)
		store.Update(item.ID, map[string]string{"status": "sent"})
		if before.Meta["status"] != "queued" {
			t.Fatalf("an earlier copy changed: %v", before.Meta)
		}
	})

	t.Run("keeps its own copy of the metadata it was given", func(t *testing.T) {
		store := outbox.New(10)
		meta := map[string]string{"status": "queued"}
		item := store.Add(outbox.Item{Kind: outbox.SMS, Meta: meta})
		meta["status"] = "changed by the caller"
		if got, _ := store.Get(item.ID); got.Meta["status"] != "queued" {
			t.Fatalf("meta %v", got.Meta)
		}
	})

	t.Run("finds by the named field only", func(t *testing.T) {
		store := outbox.New(10)
		store.Add(outbox.Item{Kind: outbox.SMS, Meta: map[string]string{"sid": "SM1", "accountSid": "AC1"}})
		if _, ok := store.Find(outbox.SMS, "AC1", "sid"); ok {
			t.Fatal("an account SID found a message")
		}
		if _, ok := store.Find(outbox.SMS, "SM1", "sid"); !ok {
			t.Fatal("the message's own SID did not find it")
		}
	})
}
