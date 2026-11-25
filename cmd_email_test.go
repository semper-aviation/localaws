package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// emailServer answers the compose endpoint with answer and keeps the bodies
// it was sent.
func emailServer(t *testing.T, answer string) (*client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return &client{base: srv.URL}, &bodies
}

func TestEmailSend(t *testing.T) {
	dir := t.TempDir()
	body := filepath.Join(dir, "body.html")
	_ = os.WriteFile(body, []byte("<p>2 pax</p>"), 0o600)
	pdf := filepath.Join(dir, "trip.pdf")
	_ = os.WriteFile(pdf, []byte("%PDF"), 0o600)

	t.Run("posts the message with every flag, repeated ones as lists", func(t *testing.T) {
		c, sent := emailServer(t, `{"message":{"id":"msg-1","mailbox":"ops@charter.test","folders":["INBOX"],"thread_id":"thr-1"},
			"delivery":{"event":"message.created","function":"nylas-webhook-callback-sandbox","status":200,"response":"{}","invocation":"inv-1"}}`)
		err := c.email([]string{"send", "--to", "ops@charter.test", "--to=sales@charter.test", "--from", "Jane <jane@flyer.test>", "--subject", "Quote",
			"--body", "@" + body, "--html", "--attach", pdf, "--cc", "sam@flyer.test", "--delay", "1.5", "--read-after", "30", "--truncated"})
		if err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 || !strings.HasPrefix((*sent)[0], "POST /_localaws/api/nylas/messages ") {
			t.Fatalf("sent %v", *sent)
		}
		var got map[string]any
		_ = json.Unmarshal([]byte(strings.SplitN((*sent)[0], " ", 3)[2]), &got)
		want := `{"attachments":[{"content":"JVBERg==","filename":"trip.pdf"}],"body":"<p>2 pax</p>","cc":["sam@flyer.test"],"delaySeconds":1.5,` +
			`"from":"Jane <jane@flyer.test>","html":true,"readAfterSeconds":30,"subject":"Quote","to":["ops@charter.test","sales@charter.test"],"truncated":true}`
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(got)
		if strings.TrimSpace(buf.String()) != want {
			t.Fatalf("posted %s\nwant   %s", buf.String(), want)
		}
	})

	t.Run("files a reply by message id", func(t *testing.T) {
		c, sent := emailServer(t, `{"message":{"id":"msg-2"}}`)
		if err := c.email([]string{"send", "--reply-to", "msg-1", "--folder", "SENT", "--body", "quote attached", "--no-webhook"}); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix((*sent)[0], `{"body":"quote attached","folder":"SENT","inReplyTo":"msg-1","noWebhook":true}`) {
			t.Fatalf("sent %v", *sent)
		}
	})

	t.Run("fails when the webhook could not be sent", func(t *testing.T) {
		c, _ := emailServer(t, `{"message":{"id":"msg-3"},"delivery":{"event":"message.created","error":"localaws.json has no webhooks.nylas.function"}}`)
		err := c.email([]string{"send", "--to", "ops@charter.test", "--from", "a@x.test"})
		if err == nil || !strings.Contains(err.Error(), "no webhooks.nylas.function") {
			t.Fatalf("error %v", err)
		}
	})

	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no inbox", []string{"send", "--from", "a@x.test"}, "--to (the inbox) is required"},
		{"an unknown flag", []string{"send", "--bounce"}, "unknown flag --bounce"},
		{"a flag without its value", []string{"send", "--to"}, "--to needs a value"},
		{"a delay that is not a number", []string{"send", "--to", "a@x.test", "--delay", "soon"}, "--delay takes a number of seconds"},
		{"a missing attachment", []string{"send", "--to", "a@x.test", "--attach", filepath.Join(dir, "nope.pdf")}, "nope.pdf"},
	} {
		t.Run("refuses "+c.name, func(t *testing.T) {
			cl, sent := emailServer(t, `{}`)
			if err := cl.email(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if len(*sent) != 0 {
				t.Fatalf("sent %v", *sent)
			}
		})
	}
}

func TestEmailGrantAndFail(t *testing.T) {
	f := newFakeServer(t, map[string]string{
		"POST /_localaws/api/nylas/grants/grant-1/update": `{"grant":{"id":"grant-1","email":"ops@charter.test","grant_status":"invalid"},"delivery":{"event":"grant.expired","function":"nylas-webhook-callback-sandbox","status":200}}`,
		"DELETE /_localaws/api/nylas/grants/grant-1":      `{"grant":{"id":"grant-1","email":"ops@charter.test","grant_status":"valid"},"delivery":{"event":"grant.deleted","error":"localaws.json has no webhooks.nylas.function"}}`,
		"POST /_localaws/api/nylas/sending":               `{"latencySeconds":1.5,"attachmentLatencySeconds":6,"copyDelaySeconds":2,"fault":"429","faultRemaining":2,"retryAfterSeconds":5}`,
		"GET /_localaws/api/nylas/sending":                `{"latencySeconds":1.5,"attachmentLatencySeconds":6,"copyDelaySeconds":2}`,
	})
	c := &client{base: f.URL}

	if err := c.email([]string{"grant", "grant-1", "invalid"}); err != nil {
		t.Fatal(err)
	}
	if err := c.email([]string{"grant", "grant-1", "delete", "--no-webhook"}); err == nil || !strings.Contains(err.Error(), "no webhooks.nylas.function") {
		t.Fatalf("delete: %v", err)
	}
	if err := c.email([]string{"fail", "429", "2", "--retry-after", "5"}); err != nil {
		t.Fatal(err)
	}
	if err := c.email([]string{"fail"}); err != nil {
		t.Fatal(err)
	}
	var routes []string
	for _, call := range f.calls {
		routes = append(routes, call.route+"?"+call.query+" "+call.body)
	}
	want := []string{
		`POST /_localaws/api/nylas/grants/grant-1/update? {"grantStatus":"invalid"}`,
		`DELETE /_localaws/api/nylas/grants/grant-1?noWebhook=true `,
		`POST /_localaws/api/nylas/sending? {"fault":"429","faultCount":2,"retryAfterSeconds":5}`,
		`GET /_localaws/api/nylas/sending? `,
	}
	if strings.Join(routes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("called\n%s\nwant\n%s", strings.Join(routes, "\n"), strings.Join(want, "\n"))
	}
	for _, args := range [][]string{{"grant", "grant-1"}, {"grant", "grant-1", "expire"}, {"fail", "418"}, {"fail", "429", "two"}, {"fail", "hang", "--hang", "soon"}} {
		if err := c.email(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if len(f.calls) != 4 {
		t.Fatalf("a refused command reached the server: %d calls", len(f.calls))
	}
}

func TestEmailWebhook(t *testing.T) {
	answer := `{"message":{"id":"msg-1"},"delivery":{"event":"message.bounce_detected","function":"nylas-app-webhook-callback-sandbox","status":200}}`
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"its notification again", []string{"webhook", "msg-1"}, `{"event":"message.created"}`},
		{"another event", []string{"webhook", "msg-1", "message.opened"}, `{"event":"message.opened"}`},
		{"what happened to it, with the event's fields", []string{"webhook", "msg-1", "message.bounce_detected", "reason=Mailbox full", "code=552"},
			`{"event":"message.bounce_detected","fields":{"code":"552","reason":"Mailbox full"}}`},
	} {
		t.Run("sends "+c.name, func(t *testing.T) {
			cl, sent := emailServer(t, answer)
			if err := cl.email(c.args); err != nil {
				t.Fatal(err)
			}
			if len(*sent) != 1 || (*sent)[0] != "POST /_localaws/api/nylas/messages/msg-1/webhook "+c.want {
				t.Fatalf("sent %v", *sent)
			}
		})
	}
	t.Run("refuses a field without a value", func(t *testing.T) {
		cl, sent := emailServer(t, answer)
		if err := cl.email([]string{"webhook", "msg-1", "message.opened", "ip"}); err == nil || !strings.Contains(err.Error(), `"ip" is not field=value`) || len(*sent) != 0 {
			t.Fatalf("error %v, sent %v", err, *sent)
		}
	})
}
