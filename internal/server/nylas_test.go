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
	zero := 0.0
	s, err := newTestServer(t, func(l *config.Local) {
		l.ServiceURLEnv = map[string]string{"NYLAS_API_URI": "nylas"}
		l.Nylas = config.Nylas{
			Grants: []config.NylasGrant{{GrantID: "grant-ops", Email: "ops@charter.test", Name: "Ops"}},
			Send:   config.NylasSend{LatencySeconds: &zero, AttachmentLatencySeconds: &zero, CopyDelaySeconds: &zero, CopyUpdated: true},
		}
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

	t.Run("takes the send timing from localaws.json and changes it through the internal API", func(t *testing.T) {
		var sending map[string]any
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/nylas/sending", "").Body.Bytes(), &sending)
		if sending["latencySeconds"] != float64(0) || sending["copyUpdated"] != true || sending["fault"] != "" {
			t.Fatalf("sending %v", sending)
		}
		w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/sending", `{"fault":"429","faultCount":2,"retryAfterSeconds":5,"copyDelaySeconds":0.5}`)
		_ = json.Unmarshal(w.Body.Bytes(), &sending)
		if w.Code != 200 || sending["fault"] != "429" || sending["faultRemaining"] != float64(2) || sending["retryAfterSeconds"] != float64(5) || sending["copyDelaySeconds"] != float64(0.5) {
			t.Fatalf("%d %v", w.Code, sending)
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/sending", `{"fault":"418"}`); w.Code != 400 {
			t.Fatalf("an unknown fault: %d", w.Code)
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/sending", `{"latencySeconds":-1}`); w.Code != 400 {
			t.Fatalf("a negative latency: %d", w.Code)
		}
		serve(t, s, http.MethodPost, "/_localaws/api/nylas/sending", `{"fault":"none","copyDelaySeconds":0}`)
		if f := s.Nylas.Fault(); f.Kind != "" {
			t.Fatalf("fault %+v", f)
		}
	})

	t.Run("announces the Sent copy of a send made through the API, then message.updated when configured", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/_nylas/v3/grants/grant-ops/messages/send?fields=include_basic_headers", strings.NewReader(`{"to":[{"email":"sam@broker.test"}],"subject":"Proposal","body":"<p>hi</p>","metadata":{"outbound_email_id":"ooe1"}}`))
		r.Host = "127.0.0.1:4566"
		r.Header.Set("Authorization", "Bearer nyk_local")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "ooe1")
		s.ServeHTTP(w, r)
		var out struct {
			Data struct {
				ID      string `json:"id"`
				Headers []struct {
					Name string `json:"name"`
				} `json:"headers"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != 200 || out.Data.ID == "" || len(out.Data.Headers) != 1 || out.Data.Headers[0].Name != "Message-ID" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			d := s.Nylas.Deliveries(out.Data.ID)
			if len(d) == 2 {
				// No webhook function here: the attempt and its reason are kept.
				if d[0].Event != "message.created" || d[1].Event != "message.updated" || !strings.Contains(d[0].Error, "no webhooks.nylas.function") {
					t.Fatalf("deliveries %+v", d)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the copy was not announced: %+v", d)
			}
			time.Sleep(20 * time.Millisecond)
		}
		var view nylasMessageView
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/nylas/messages/"+out.Data.ID, "").Body.Bytes(), &view)
		if view.Mailbox != "ops@charter.test" || view.Folders[0] != "SENT" || view.Metadata["outbound_email_id"] != "ooe1" || view.HeaderValue("Message-ID") == "" {
			t.Fatalf("view %+v", view)
		}
	})

	t.Run("expires, restores and deletes a grant through the internal API, announcing each", func(t *testing.T) {
		var res struct {
			Grant struct {
				GrantStatus string `json:"grant_status"`
			} `json:"grant"`
			Delivery *nylasDelivery `json:"delivery"`
		}
		w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/grants/ops@charter.test/update", `{"grantStatus":"invalid"}`)
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if w.Code != 200 || res.Grant.GrantStatus != "invalid" || res.Delivery == nil || res.Delivery.Event != "grant.expired" || !strings.Contains(res.Delivery.Error, "no webhooks.nylas.function") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if r := serveAuthorized(t, s, "/_nylas/v3/grants/grant-ops/messages"); r.Code != 401 {
			t.Fatalf("an invalid grant's mailbox: %d", r.Code)
		}
		w = serve(t, s, http.MethodPost, "/_localaws/api/nylas/grants/grant-ops/update", `{"grantStatus":"valid","noWebhook":true}`)
		res.Delivery = nil
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if w.Code != 200 || res.Grant.GrantStatus != "valid" || res.Delivery != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/grants/nobody/update", `{"grantStatus":"valid"}`); w.Code != 404 {
			t.Fatalf("an unknown grant: %d", w.Code)
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/grants/grant-ops/update", `{"grantStatus":"expired"}`); w.Code != 400 {
			t.Fatalf("an unknown status: %d", w.Code)
		}
		w = serve(t, s, http.MethodDelete, "/_localaws/api/nylas/grants/grant-ops", "")
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if w.Code != 200 || res.Delivery == nil || res.Delivery.Event != "grant.deleted" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if r := serveAuthorized(t, s, "/_nylas/v3/grants/grant-ops"); r.Code != 404 || !strings.Contains(r.Body.String(), "grant.not_found") {
			t.Fatalf("after deleting: %d %s", r.Code, r.Body.String())
		}
		if w := serve(t, s, http.MethodDelete, "/_localaws/api/nylas/grants/grant-ops", ""); w.Code != 404 {
			t.Fatalf("deleting twice: %d", w.Code)
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/grants/grant-ops/update", `{"grantStatus":"valid","noWebhook":true}`); w.Code != 200 || len(s.Nylas.Grants()) != 1 {
			t.Fatalf("restoring: %d %s", w.Code, w.Body.String())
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
	zero := 0.0
	local := &config.Local{
		Port: ln.Addr().(*net.TCPAddr).Port, AccountID: "000000000000", Region: "us-east-2", DataDir: t.TempDir(), Node: node, RepoRoot: root,
		Postgres:      config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
		ServiceURLEnv: map[string]string{"NYLAS_API_URI": "nylas"},
		FunctionEnv:   map[string]*string{"NYLAS_WEBHOOK_SECRET": strp("nylas-secret"), "NYLAS_API_KEY": strp("nyk_local")},
		Webhooks:      map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_WEBHOOK_SECRET"}},
		Nylas: config.Nylas{
			Grants: []config.NylasGrant{{GrantID: "grant-ops", Email: "ops@charter.test"}},
			Send:   config.NylasSend{LatencySeconds: &zero, AttachmentLatencySeconds: &zero, CopyDelaySeconds: &zero},
		},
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

	t.Run("the Sent copy of a send through the API reaches the function, metadata and all", func(t *testing.T) {
		boundary := "goodwin-ooe1"
		body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"message\"\r\nContent-Type: application/json\r\n\r\n" +
			`{"to":[{"email":"jane@flyer.test"}],"subject":"Re: Quote TEB-MIA","body":"<p>Our quote</p>","reply_to_message_id":"` + out.Message.ID + `","metadata":{"outbound_email_id":"ooe1"},"custom_headers":[{"name":"X-Goodwin-Proposal-Id","value":"prm1"}]}` +
			"\r\n--" + boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"Proposal.pdf\"\r\nContent-Type: application/pdf\r\n\r\n%PDF-1.4 quote\r\n--" + boundary + "--\r\n"
		req, _ := http.NewRequest(http.MethodPost, local.BaseURL()+"/_nylas/v3/grants/grant-ops/messages/send?fields=include_basic_headers", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer nyk_local")
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		req.Header.Set("Idempotency-Key", "ooe1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var sent struct {
			Data struct {
				ID       string `json:"id"`
				ThreadID string `json:"thread_id"`
			} `json:"data"`
		}
		_ = json.NewDecoder(res.Body).Decode(&sent)
		if res.StatusCode != 200 || sent.Data.ID == "" || sent.Data.ThreadID != out.Message.ThreadID {
			t.Fatalf("%d %+v", res.StatusCode, sent)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			deliveries := s.Nylas.Deliveries(sent.Data.ID)
			if len(deliveries) == 1 {
				d := deliveries[0]
				var saw struct {
					Type            string            `json:"type"`
					Subject         string            `json:"subject"`
					Unread          bool              `json:"unread"`
					Folders         []string          `json:"folders"`
					Metadata        map[string]string `json:"metadata"`
					PayloadMetadata map[string]string `json:"payloadMetadata"`
					Attachments     []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"attachments"`
				}
				_ = json.Unmarshal([]byte(d.Response), &saw)
				if d.Event != "message.created" || d.Status != 200 || saw.Type != "message.created" || saw.Subject != "Re: Quote TEB-MIA" || saw.Unread ||
					len(saw.Folders) != 1 || saw.Folders[0] != "SENT" || saw.Metadata["outbound_email_id"] != "ooe1" || saw.PayloadMetadata["outbound_email_id"] != "ooe1" ||
					len(saw.Attachments) != 1 || saw.Attachments[0].Text != "%PDF-1.4 quote" {
					t.Fatalf("the function saw %+v (delivery %+v)", saw, d)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the Sent copy was not announced: %+v", deliveries)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	t.Run("a bad signature shows as the function's 401", func(t *testing.T) {
		s.Webhooks.Targets = map[string]config.WebhookTarget{"nylas": {Function: "nylas-webhook-callback", SecretEnv: "NYLAS_API_KEY"}}
		out := compose(`{"from":"jane@flyer.test","to":["ops@charter.test"],"subject":"again"}`)
		if out.Delivery == nil || out.Delivery.Status != 401 {
			t.Fatalf("delivery %+v", out.Delivery)
		}
	})
}

// What happens to a sent message afterwards is reported on its own (a mail
// to an address that cannot receive bounces, a reply in a tracked thread) or
// on request, through the endpoint `localaws email webhook` posts to.
func TestNylasDeliveryEvents(t *testing.T) {
	zero := 0.0
	s, err := newTestServer(t, func(l *config.Local) {
		l.Nylas = config.Nylas{
			Grants:       []config.NylasGrant{{GrantID: "grant-broker", Email: "broker@brokerage.test", ApplicationID: "app-broker"}, {GrantID: "grant-ops", Email: "ops@charter.test"}},
			Applications: map[string]config.NylasApplication{"app-broker": {Tracking: true}},
			Send:         config.NylasSend{LatencySeconds: &zero, AttachmentLatencySeconds: &zero, CopyDelaySeconds: &zero},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.State.Close)
	// sendMail sends through the fake's API, as the code does.
	sendMail := func(grant, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/_nylas/v3/grants/"+grant+"/messages/send", strings.NewReader(body))
		r.Host = "127.0.0.1:4566"
		r.Header.Set("Authorization", "Bearer nyk_local")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Data.ID
	}
	// events waits for n notifications about a message and names them. No
	// function receives them here, so each is kept with the reason.
	events := func(id string, n int) []string {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var names []string
			for _, d := range s.Nylas.Deliveries(id) {
				if !strings.Contains(d.Error, "no webhooks.nylas.function") {
					t.Fatalf("delivery %+v", d)
				}
				names = append(names, d.Event)
			}
			if len(names) >= n {
				return names
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d notifications about %s, want %d: %v", len(names), id, n, names)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	t.Run("a trial application's send with tracking options is refused, a tracking one's goes out", func(t *testing.T) {
		if code, _ := sendMail("grant-ops", `{"to":[{"email":"jane@flyer.test"}],"subject":"x","body":"x","tracking_options":{"opens":true}}`); code != 400 {
			t.Fatalf("the trial application answered %d", code)
		}
		if code, id := sendMail("grant-broker", `{"to":[{"email":"ops@operator.test"}],"subject":"x","body":"x","tracking_options":{"opens":true,"links":false,"thread_replies":true}}`); code != 200 || id == "" {
			t.Fatalf("the tracking application answered %d", code)
		}
	})

	t.Run("mail to an .invalid address bounces after its Sent copy is announced", func(t *testing.T) {
		code, id := sendMail("grant-ops", `{"to":[{"email":"nobody@gone.invalid"}],"subject":"Quote","body":"x"}`)
		if code != 200 {
			t.Fatalf("send answered %d", code)
		}
		if got := events(id, 2); strings.Join(got, " ") != "message.created message.bounce_detected" {
			t.Fatalf("notifications %v", got)
		}
		_, delivered := sendMail("grant-ops", `{"to":[{"email":"jane@flyer.test"}],"subject":"Quote","body":"x"}`)
		time.Sleep(100 * time.Millisecond)
		if got := events(delivered, 1); len(got) != 1 {
			t.Fatalf("mail that arrives is not reported as bounced: %v", got)
		}
	})

	t.Run("a reply in a tracked thread is reported as thread.replied", func(t *testing.T) {
		_, id := sendMail("grant-broker", `{"to":[{"email":"ops@operator.test"}],"subject":"QR-1234","body":"x","tracking_options":{"opens":true,"links":false,"thread_replies":true}}`)
		events(id, 1)
		w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/messages", `{"inReplyTo":"`+id+`","body":"We can do Friday","noWebhook":true}`)
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if got := events(id, 2); got[1] != "thread.replied" {
			t.Fatalf("notifications %v", got)
		}
	})

	t.Run("the webhook endpoint reports what it is asked to, with the event's fields", func(t *testing.T) {
		_, id := sendMail("grant-broker", `{"to":[{"email":"ops@operator.test"}],"subject":"QR-1234","body":"x"}`)
		events(id, 1)
		for _, event := range []string{"message.opened", "message.bounce_detected", "message.send_failed", "message.deleted", "thread.replied"} {
			w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/messages/"+id+"/webhook", `{"event":"`+event+`","fields":{"reason":"Mailbox full"}}`)
			var out composeResult
			_ = json.Unmarshal(w.Body.Bytes(), &out)
			if w.Code != 200 || out.Delivery == nil || out.Delivery.Event != event || !strings.Contains(out.Delivery.Error, "no webhooks.nylas.function") {
				t.Fatalf("%s: %d %s", event, w.Code, w.Body.String())
			}
		}
		if w := serve(t, s, http.MethodPost, "/_localaws/api/nylas/messages/"+id+"/webhook", `{"event":"grant.expired"}`); w.Code != 400 {
			t.Fatalf("a grant event about a message: %d", w.Code)
		}
	})
}
