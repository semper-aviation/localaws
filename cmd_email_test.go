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
