package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// serveListener runs the server's real HTTP stack on a free port.
func serveListener(t *testing.T, s *Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(s)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

func TestTheListenerSpeaksHTTP2WithoutTLS(t *testing.T) {
	s, err := newTestServer(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := serveListener(t, s)
	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(h2c.CloseIdleConnections)

	send := func(client *http.Client, host string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", base+"/_push/v1/projects/localaws/messages:send", strings.NewReader(`{"message":{"token":"device-1"}}`))
		req.Header.Set("Authorization", "Bearer ya29.x")
		if host != "" {
			req.Host = host
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}

	if res := send(&http.Client{Transport: h2c}, ""); res.ProtoMajor != 2 || res.StatusCode != 200 {
		t.Fatalf("h2c: HTTP/%d %d", res.ProtoMajor, res.StatusCode)
	}
	if res := send(http.DefaultClient, ""); res.ProtoMajor != 1 || res.StatusCode != 200 {
		t.Fatalf("HTTP/1.1: HTTP/%d %d", res.ProtoMajor, res.StatusCode)
	}
	// :authority is HTTP/2's Host, and gets the same DNS-rebinding check.
	if res := send(&http.Client{Transport: h2c}, "evil.example"); res.ProtoMajor != 2 || res.StatusCode != http.StatusForbidden {
		t.Fatalf("h2c with a foreign :authority: HTTP/%d %d", res.ProtoMajor, res.StatusCode)
	}
}

// TestFirebaseAdminSendsThroughLocalaws runs the real firebase-admin 12 in a
// function that calls Google's own hosts, as deployed code does: only the
// intercept preload sends it here. Set LOCALAWS_TEST_FIREBASE_ADMIN to a
// node_modules directory holding it (npm install firebase-admin@12.7.0).
func TestFirebaseAdminSendsThroughLocalaws(t *testing.T) {
	modules := os.Getenv("LOCALAWS_TEST_FIREBASE_ADMIN")
	if modules == "" {
		t.Skip("set LOCALAWS_TEST_FIREBASE_ADMIN to a node_modules directory with firebase-admin")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)
	// Google's token endpoint, for the account that isn't localaws's.
	var mu sync.Mutex
	var passedOn []url.Values
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		mu.Lock()
		passedOn = append(passedOn, form)
		mu.Unlock()
		if r.URL.Path != "/o/oauth2/token" {
			http.Error(w, "wrong path "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"ya29.from-google","expires_in":3599,"token_type":"Bearer"}`)
	}))
	t.Cleanup(google.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := filepath.Abs("testdata")
	marker := func(m string) *string { return &m }
	local := &config.Local{
		Port: ln.Addr().(*net.TCPAddr).Port, AccountID: "000000000000", Region: "us-east-2", DataDir: t.TempDir(), Node: node, RepoRoot: root,
		Postgres: config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
		// What a project adds to localaws.json; nothing else reaches the network.
		Intercept: &config.Intercept{Unknown: intercept.Block, Hosts: map[string]string{
			"fcm.googleapis.com": "push", "accounts.google.com": "google-oauth", "oauth2.googleapis.com": "google-oauth",
		}},
		FunctionEnv: map[string]*string{
			"NODE_PATH":              &modules,
			"FIREBASE_PROJECT_ID":    marker("localaws:google-project-id"),
			"FIREBASE_CLIENT_EMAIL":  marker("localaws:google-client-email"),
			"FIREBASE_PRIVATE_KEY":   marker("localaws:google-private-key-escaped"),
			"GOOGLE_SERVICE_ACCOUNT": marker("localaws:google-service-account"),
		},
	}
	manifest := &config.Manifest{SchemaVersion: 1, Environment: "sandbox",
		Functions: []config.Function{{Name: "push-sandbox", Handler: "firebase_admin_handler.handler", TimeoutSeconds: 60}},
	}
	s, err := New(local, manifest, Options{NoPostgres: true})
	if err != nil {
		t.Fatal(err)
	}
	s.googleOAuth.Upstream = google.URL
	// Which Google host each request was for, over which protocol, as the
	// preload marked it before the server takes its headers off.
	var seen []string
	srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := r.Header.Get(intercept.HeaderOriginalHost); host != "" {
			mu.Lock()
			seen = append(seen, fmt.Sprintf("HTTP/%d %s%s", r.ProtoMajor, host, r.URL.Path))
			mu.Unlock()
		}
		s.ServeHTTP(w, r)
	}))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		s.Lambda.Shutdown()
		s.State.Close()
	})
	res, err := s.Lambda.Invoke(context.Background(), "push-sandbox", []byte(`{}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed() {
		t.Fatalf("%s %s %v", res.Payload, res.ErrorMessage, res.Logs)
	}
	raw := res.Payload
	var out struct {
		Multicast struct {
			SuccessCount, FailureCount int
			Responses                  []struct {
				Success   bool
				MessageID string
				Code      string
			}
		}
		Preload        bool
		Single, DryRun string
		Reserved       []struct{ Code string }
		Unregistered   struct{ Code string }
		OtherAccount   string
		KeyFileToken   struct {
			TokenType string
			ExpiresIn int
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if !out.Preload {
		t.Fatal("the function ran without the intercept preload")
	}
	mu.Lock()
	requests := slices.Clone(seen)
	mu.Unlock()
	count := func(want string) int {
		n := 0
		for _, r := range requests {
			if r == want {
				n++
			}
		}
		return n
	}

	t.Run("sendEachForMulticast goes over HTTP/2 and maps FCM's errors to the SDK's codes", func(t *testing.T) {
		m := out.Multicast
		if m.SuccessCount != 1 || m.FailureCount != 4 {
			t.Fatalf("%+v", m)
		}
		if !m.Responses[0].Success || !strings.HasPrefix(m.Responses[0].MessageID, "projects/localaws/messages/") {
			t.Errorf("device-1: %+v", m.Responses[0])
		}
		want := []string{"messaging/registration-token-not-registered", "messaging/invalid-argument", "messaging/mismatched-credential", "messaging/message-rate-exceeded"}
		for i, code := range want {
			if r := m.Responses[i+1]; r.Success || r.Code != code {
				t.Errorf("token %d: %+v, want %s", i+1, r, code)
			}
		}
		// The five, and sendEach's one message, go over HTTP/2.
		if n := count("HTTP/2 fcm.googleapis.com/_push/v1/projects/localaws/messages:send"); n != 6 {
			t.Errorf("%d HTTP/2 sends in %v", n, requests)
		}
	})
	t.Run("the dummy account's token comes from localaws", func(t *testing.T) {
		if out.KeyFileToken.TokenType != "string" || out.KeyFileToken.ExpiresIn != 3599 {
			t.Errorf("token for the key file: %+v", out.KeyFileToken)
		}
		// Both apps' tokens and the key file's; the other account's is
		// passed on from there.
		if n := count("HTTP/1 accounts.google.com/_google-oauth/o/oauth2/token"); n != 3 {
			t.Errorf("%d token requests in %v", n, requests)
		}
		for _, r := range requests {
			if !strings.Contains(r, "/_push/") && !strings.Contains(r, "/_google-oauth/") {
				t.Errorf("a request to neither fake: %s", r)
			}
		}
	})
	t.Run("send, a dry run and failures", func(t *testing.T) {
		if !strings.HasPrefix(out.Single, "projects/localaws/messages/") {
			t.Errorf("send to a topic: %q", out.Single)
		}
		if out.DryRun != "projects/localaws/messages/fake_message_id" {
			t.Errorf("dry run: %q", out.DryRun)
		}
		if len(out.Reserved) != 1 || out.Reserved[0].Code != "messaging/invalid-argument" {
			t.Errorf("reserved data key: %+v", out.Reserved)
		}
		if out.Unregistered.Code != "messaging/registration-token-not-registered" {
			t.Errorf("send to an unregistered token: %+v", out.Unregistered)
		}
	})
	t.Run("another account's assertion is passed on to Google", func(t *testing.T) {
		if !strings.HasPrefix(out.OtherAccount, "projects/real-project/messages/") {
			t.Errorf("send with another account: %q", out.OtherAccount)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(passedOn) != 1 || passedOn[0].Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || assertionIssuer(t, passedOn[0].Get("assertion")) != "real@real-project.iam.gserviceaccount.com" {
			t.Fatalf("passed on %v", passedOn)
		}
	})
	t.Run("each message is caught in the outbox", func(t *testing.T) {
		items := s.Outbox.List(outbox.Push, 0)
		// 5 multicast tokens, the topic send, the unregistered send and the
		// other account's; not the dry run or the refused reserved key.
		if len(items) != 8 {
			t.Fatalf("%d items: %+v", len(items), items)
		}
		byTarget := map[string]outbox.Item{}
		for _, item := range items {
			byTarget[item.To[0]] = item
		}
		if item := byTarget["device-1"]; item.Subject != "Empty leg — KTEB → KPBI" || item.Meta["delivered"] != "1" || item.Meta["project"] != "localaws" {
			t.Errorf("device-1: %+v", item)
		}
		if item := byTarget["invalid-2"]; item.Meta["error"] != "UNREGISTERED" || item.Meta["failed"] != "1" {
			t.Errorf("invalid-2: %+v", item)
		}
		if item := byTarget["/topics/empty-legs"]; item.Subject != "(data message)" {
			t.Errorf("topic: %+v", item)
		}
	})
}

func assertionIssuer(t *testing.T, assertion string) string {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Iss string }
	_ = json.Unmarshal(payload, &claims)
	return claims.Iss
}
