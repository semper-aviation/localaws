package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
)

// newTestServer is a Server over an empty manifest and a fresh data
// directory; configure adjusts localaws.json first.
func newTestServer(t *testing.T, configure func(*config.Local)) (*Server, error) {
	t.Helper()
	logx.SetQuiet(true)
	local := &config.Local{
		Port: 4566, AccountID: "000000000000", Region: "us-east-2", DataDir: t.TempDir(), Node: "node",
		Postgres: config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
	}
	if configure != nil {
		configure(local)
	}
	s, err := New(local, &config.Manifest{SchemaVersion: 1, Environment: "sandbox"}, Options{NoPostgres: true})
	if s != nil {
		t.Cleanup(s.Lambda.Shutdown)
	}
	return s, err
}

func TestCheckAccess(t *testing.T) {
	s := &Server{Local: &config.Local{Port: 4566}}
	cases := []struct {
		name    string
		method  string
		path    string
		host    string
		headers map[string]string
		status  int
	}{
		{"the CLI and SDKs", "GET", "/_localaws/api/status", "127.0.0.1:4566", nil, 0},
		{"localhost", "GET", "/bkt/k", "localhost:4566", nil, 0},
		{"a .localhost name", "GET", "/bkt/k", "app.localhost:4566", nil, 0},
		{"IPv6 loopback", "GET", "/bkt/k", "[::1]:4566", nil, 0},
		{"a container", "GET", "/bkt/k", "host.docker.internal:4566", nil, 0},
		{"a DNS name rebound to 127.0.0.1", "GET", "/_localaws/api/outbox", "attacker.example:4566", nil, 403},
		{"0.0.0.0 is not a loopback name", "GET", "/_localaws/api/status", "0.0.0.0:4566", nil, 403},
		{"the dashboard (same origin)", "POST", "/_localaws/api/invoke", "127.0.0.1:4566",
			map[string]string{"Origin": "http://127.0.0.1:4566", "Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"}, 0},
		{"a local page's <img> of an S3 object", "GET", "/bkt/logo.png", "127.0.0.1:4566",
			map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Dest": "image", "Sec-Fetch-Mode": "no-cors", "Referer": "http://localhost:3000/"}, 0},
		{"a local page's fetch of an S3 object", "GET", "/bkt/logo.png", "127.0.0.1:4566",
			map[string]string{"Origin": "http://localhost:3000", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"}, 0},
		{"a request the intercept preload routed here", "POST", "/v3/mail/send", "127.0.0.1:4566",
			map[string]string{"X-Localaws-Original-Host": "api.sendgrid.com", "Content-Type": "application/json"}, 0},
		{"a local web app's presigned upload", "PUT", "/bkt/k", "127.0.0.1:4566",
			map[string]string{"Origin": "http://localhost:3000", "Sec-Fetch-Site": "cross-site"}, 0},
		{"another site's page", "POST", "/2015-03-31/functions/f/invocations", "127.0.0.1:4566",
			map[string]string{"Origin": "https://attacker.example"}, 403},
		{"a sandboxed frame (Origin null)", "POST", "/_localaws/api/reset", "127.0.0.1:4566",
			map[string]string{"Origin": "null", "Content-Type": "application/json"}, 403},
		{"a cross-site GET with no Origin", "GET", "/lambda-url/f/", "127.0.0.1:4566",
			map[string]string{"Sec-Fetch-Site": "cross-site", "Referer": "https://attacker.example/"}, 403},
		{"a local page's <img> (no Origin, local Referer)", "GET", "/bkt/photo.jpg", "127.0.0.1:4566",
			map[string]string{"Sec-Fetch-Site": "cross-site", "Referer": "http://localhost:3000/trips"}, 0},
		{"a simple form POST (text/plain)", "POST", "/_localaws/api/reset", "127.0.0.1:4566",
			map[string]string{"Content-Type": "text/plain"}, 415},
		{"a form encoding", "POST", "/_localaws/api/invoke", "127.0.0.1:4566",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415},
		{"no Content-Type", "POST", "/_localaws/api/invocations/abc/replay", "127.0.0.1:4566", nil, 415},
		{"JSON with a charset", "POST", "/_localaws/api/reset", "127.0.0.1:4566",
			map[string]string{"Content-Type": "application/json; charset=utf-8"}, 0},
		{"the SQS API keeps its own content type", "POST", "/", "127.0.0.1:4566",
			map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AmazonSQS.SendMessage"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, nil)
			req.Host = c.host
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			if status, reason := s.checkAccess(req); status != c.status {
				t.Fatalf("status %d (%s), want %d", status, reason, c.status)
			}
		})
	}
}

func TestABucketOnTheBaseHostIsServedPathStyle(t *testing.T) {
	s, err := newTestServer(t, func(l *config.Local) { l.URL = "http://localaws:4566" })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.S3.CreateBucket("my.bucket"); err != nil {
		t.Fatal(err)
	}
	send := func(method, host, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		s.ServeHTTP(w, r)
		return w
	}
	// What the AWS SDK sends given AWS_ENDPOINT_URL_S3=http://localaws:4566.
	if w := send(http.MethodPut, "my.bucket.localaws:4566", "/a/b%20c.txt?x-id=PutObject", "hello"); w.Code != http.StatusOK {
		t.Fatalf("virtual-hosted PUT: %d %s", w.Code, w.Body)
	}
	if w := send(http.MethodGet, "my.bucket.localaws:4566", "/a/b%20c.txt", ""); w.Code != http.StatusOK || w.Body.String() != "hello" {
		t.Errorf("virtual-hosted GET: %d %q", w.Code, w.Body)
	}
	if w := send(http.MethodGet, "localaws:4566", "/my.bucket/a/b%20c.txt", ""); w.Code != http.StatusOK || w.Body.String() != "hello" {
		t.Errorf("path-style GET: %d %q", w.Code, w.Body)
	}
	// Another port is not localaws.
	if w := send(http.MethodGet, "my.bucket.localaws:3000", "/a/b%20c.txt", ""); w.Code != http.StatusForbidden {
		t.Errorf("another port: %d %q", w.Code, w.Body)
	}
}

func TestResetAndReplayClearNeedAnExplicitTarget(t *testing.T) {
	s, err := newTestServer(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	recording := filepath.Join(s.Local.DataDir, "replay", "FLIGHTAWARE_API_URL", "GET_x.json")
	_ = os.MkdirAll(filepath.Dir(recording), 0o755)
	_ = os.WriteFile(recording, []byte("{}"), 0o644)

	post := func(path, contentType, body string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Host = "127.0.0.1:4566"
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	cases := []struct {
		name, path, contentType, body string
		status                        int
	}{
		{"clear with no var", "/_localaws/api/replay/clear", "application/json", `{}`, 400},
		{"clear with an empty body", "/_localaws/api/replay/clear", "application/json", ``, 400},
		{"clear with a malformed body", "/_localaws/api/replay/clear", "application/json", `{"var":`, 400},
		{"clear from a form", "/_localaws/api/replay/clear", "text/plain", `{"var":"all"}`, 415},
		{"reset with no component", "/_localaws/api/reset", "application/json", `{}`, 400},
		{"reset with a malformed body", "/_localaws/api/reset", "application/json", `{"component"`, 400},
		{"reset from a form", "/_localaws/api/reset", "text/plain", `{"component":"all"}`, 415},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := post(c.path, c.contentType, c.body); got != c.status {
				t.Fatalf("status %d, want %d", got, c.status)
			}
			if _, err := os.Stat(recording); err != nil {
				t.Fatalf("the recording is gone: %v", err)
			}
		})
	}

	// What the CLI, TUI and dashboard send still works.
	if got := post("/_localaws/api/reset", "application/json", `{"component":"all"}`); got != 200 {
		t.Fatalf("reset all: %d", got)
	}
	if got := post("/_localaws/api/replay/clear", "application/json", `{"var":"all"}`); got != 200 {
		t.Fatalf("clear all: %d", got)
	}
	if _, err := os.Stat(recording); !os.IsNotExist(err) {
		t.Fatalf("clear all left the recording: %v", err)
	}
}
