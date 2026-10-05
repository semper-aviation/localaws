package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

func strp(s string) *string { return &s }

// composeResult is what POST /_localaws/api/nylas/messages answers.
type composeResult struct {
	Message struct {
		ID         string   `json:"id"`
		GrantID    string   `json:"grant_id"`
		ThreadID   string   `json:"thread_id"`
		Mailbox    string   `json:"mailbox"`
		Folders    []string `json:"folders"`
		Unread     bool     `json:"unread"`
		Deliveries []struct {
			Event  string `json:"event"`
			Status int    `json:"status"`
			Error  string `json:"error"`
		} `json:"deliveries"`
	} `json:"message"`
	Delivery *nylasDelivery `json:"delivery"`
	Error    string         `json:"error"`
}

func TestNylasInternalAPI(t *testing.T) {
	s, err := newTestServer(t, func(l *config.Local) {
		l.ServiceURLEnv = map[string]string{"NYLAS_API_URI": "nylas"}
		l.Nylas = config.Nylas{Grants: []config.NylasGrant{{GrantID: "grant-ops", Email: "ops@charter.test", Name: "Ops"}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.State.Close)
	post := func(path, body string) (int, composeResult) {
		w := serve(t, s, http.MethodPost, path, body)
		var out composeResult
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}

	t.Run("points serviceUrlEnv nylas at the fake", func(t *testing.T) {
		for _, v := range ServiceEnv(s.Local, nil, true) {
			if v.Key == "NYLAS_API_URI" {
				if v.Value != "http://127.0.0.1:4566/_nylas" {
					t.Fatalf("NYLAS_API_URI = %s", v.Value)
				}
				return
			}
		}
		t.Fatal("no NYLAS_API_URI")
	})

	var first composeResult
	t.Run("stores a composed message and says why no webhook went out", func(t *testing.T) {
		var code int
		code, first = post("/_localaws/api/nylas/messages", `{"from":"jane@flyer.test","to":["ops@charter.test"],"subject":"Quote","body":"hi",
			"attachments":[{"filename":"a.txt","content":"aGVsbG8="}]}`)
		if code != 200 || first.Message.GrantID != "grant-ops" || first.Message.Mailbox != "ops@charter.test" || first.Delivery == nil ||
			!strings.Contains(first.Delivery.Error, "no webhooks.nylas.function") {
			t.Fatalf("%d %+v", code, first)
		}
		if d := first.Message.Deliveries; len(d) != 1 || d[0].Error == "" {
			t.Fatalf("deliveries %+v", d)
		}
		// The code reads it back through the fake's API.
		r := serveAuthorized(t, s, "/_nylas/v3/grants/grant-ops/messages/"+first.Message.ID)
		if r.Code != 200 || !strings.Contains(r.Body.String(), `"subject":"Quote"`) {
			t.Fatalf("%d %s", r.Code, r.Body.String())
		}
	})

	t.Run("files a reply in the thread and an outbound copy in SENT", func(t *testing.T) {
		_, reply := post("/_localaws/api/nylas/messages", `{"inReplyTo":"`+first.Message.ID+`","body":"more","noWebhook":true}`)
		_, sent := post("/_localaws/api/nylas/messages", `{"inReplyTo":"`+first.Message.ID+`","folder":"SENT","body":"quote attached","noWebhook":true}`)
		if reply.Message.ThreadID != first.Message.ThreadID || sent.Message.ThreadID != first.Message.ThreadID || sent.Message.Folders[0] != "SENT" || sent.Message.Unread || reply.Delivery != nil {
			t.Fatalf("reply %+v sent %+v", reply, sent)
		}
	})

	t.Run("refuses a message it cannot file", func(t *testing.T) {
		code, out := post("/_localaws/api/nylas/messages", `{"to":["ops@charter.test"]}`)
		if code != 400 || !strings.Contains(out.Error, "from is required") {
			t.Fatalf("%d %+v", code, out)
		}
	})

	t.Run("lists mailboxes and their mail, without bodies", func(t *testing.T) {
		var grants []struct {
			ID       string `json:"id"`
			Messages int    `json:"messages"`
			Unread   int    `json:"unread"`
		}
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/nylas/grants", "").Body.Bytes(), &grants)
		if len(grants) != 1 || grants[0].ID != "grant-ops" || grants[0].Messages != 3 || grants[0].Unread != 2 {
			t.Fatalf("grants %+v", grants)
		}
		var list []map[string]any
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/nylas/messages?grant=ops@charter.test&limit=2", "").Body.Bytes(), &list)
		if len(list) != 2 || list[0]["body"] != "" || list[0]["snippet"] != "quote attached" {
			t.Fatalf("list %v", list)
		}
		if w := serve(t, s, http.MethodGet, "/_localaws/api/nylas/messages?grant=nobody", ""); w.Code != 404 {
			t.Fatalf("unknown grant: %d", w.Code)
		}
	})

	t.Run("updates a message", func(t *testing.T) {
		w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/messages/"+first.Message.ID+"/update", `{"unread":false,"noWebhook":true}`)
		var out composeResult
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != 200 || out.Message.Unread {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/messages/nope/update", `{"unread":false}`); w.Code != 404 {
			t.Fatalf("missing message: %d", w.Code)
		}
	})

	t.Run("is a component reset empties", func(t *testing.T) {
		if w := serve(t, s, http.MethodPost, "/_localaws/api/reset", `{"component":"nylas"}`); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if len(s.Nylas.Messages("")) != 0 || len(s.Nylas.Grants()) != 1 {
			t.Fatal("reset left mail behind")
		}
	})
}

func serveAuthorized(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = "127.0.0.1:4566"
	r.Header.Set("Authorization", "Bearer nyk_local")
	s.ServeHTTP(w, r)
	return w
}

// TestNylasInboundEmail runs a webhook function (testdata/nylas_callback.js)
// that verifies the signature and reads the message back through the fake,
// as a real Nylas webhook pipeline does.
func TestNylasInboundEmail(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.Abs("testdata")
	local := &config.Local{
		Port: ln.Addr().(*net.TCPAddr).Port, AccountID: "000000000000", Region: "us-east-2", DataDir: t.TempDir(), Node: node, RepoRoot: root,
		Postgres:      config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
		ServiceURLEnv: map[string]string{"NYLAS_API_URI": "nylas"},
		FunctionEnv:   map[string]*string{"NYLAS_WEBHOOK_SECRET": strp("nylas-secret"), "NYLAS_API_KEY": strp("nyk_local")},
		Webhooks:      map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_WEBHOOK_SECRET"}},
		Nylas:         config.Nylas{Grants: []config.NylasGrant{{GrantID: "grant-ops", Email: "ops@charter.test"}}},
	}
	manifest := &config.Manifest{SchemaVersion: 1, Environment: "sandbox", Functions: []config.Function{
		{Name: "nylas-webhook-callback-sandbox", Handler: "nylas_callback.handler", TimeoutSeconds: 20, FunctionURL: true},
	}}
	s, err := New(local, manifest, Options{NoPostgres: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		s.Lambda.Shutdown()
		s.State.Close()
	})
	compose := func(body string) composeResult {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, local.BaseURL()+"/_localaws/api/nylas/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out composeResult
		_ = json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != 200 {
			t.Fatalf("%d %+v", res.StatusCode, out)
		}
		return out
	}

	out := compose(`{"from":"Jane <jane@flyer.test>","to":["ops@charter.test"],"subject":"Quote TEB-MIA","body":"2 pax",
		"attachments":[{"filename":"trip.txt","contentType":"text/plain","content":"VEVCLU1JQQ=="}],"readAfterSeconds":0.2}`)

	d := out.Delivery
	if d == nil || d.Status != 200 || d.Event != "message.created" || d.Function != "nylas-webhook-callback-sandbox" {
		t.Fatalf("delivery %+v", d)
	}
	var answer struct {
		Type        string `json:"type"`
		SentFolder  string `json:"sentFolder"`
		Subject     string `json:"subject"`
		Unread      bool   `json:"unread"`
		Attachments []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal([]byte(d.Response), &answer); err != nil {
		t.Fatalf("%v: %s", err, d.Response)
	}
	if answer.Type != "message.created" || answer.SentFolder != "SENT" || answer.Subject != "Quote TEB-MIA" || !answer.Unread ||
		len(answer.Attachments) != 1 || answer.Attachments[0].Text != "TEB-MIA" || answer.Attachments[0].Type != "text/plain" {
		t.Fatalf("the function saw %+v", answer)
	}
	if _, ok := s.Lambda.History.Get(d.Invocation); !ok {
		t.Fatalf("invocation %q is not in the history", d.Invocation)
	}
	if item, ok := s.Outbox.Find(outbox.Webhook, "latest", ""); !ok || item.Meta["messageId"] != out.Message.ID || item.Meta["invocation"] != d.Invocation {
		t.Fatalf("outbox %+v", item)
	}

	// Read later: the message changes and message.updated follows.
	deadline := time.Now().Add(20 * time.Second)
	for {
		deliveries := s.Nylas.Deliveries(out.Message.ID)
		if len(deliveries) == 2 {
			m, _ := s.Nylas.Message(out.Message.ID)
			if deliveries[1].Event != "message.updated" || deliveries[1].Status != 200 || !strings.Contains(deliveries[1].Response, `"unread":false`) || m.Unread {
				t.Fatalf("after reading: %+v", deliveries[1])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no message.updated: %+v", deliveries)
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Run("a bad signature shows as the function's 401", func(t *testing.T) {
		s.Webhooks.Targets = map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_API_KEY"}}
		out := compose(`{"from":"jane@flyer.test","to":["ops@charter.test"],"subject":"again"}`)
		if out.Delivery == nil || out.Delivery.Status != 401 {
			t.Fatalf("delivery %+v", out.Delivery)
		}
	})
}
