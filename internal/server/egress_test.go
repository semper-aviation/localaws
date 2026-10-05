package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/logx"
)

func TestFunctionsRunWithTheInterceptPreload(t *testing.T) {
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
		Postgres: config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
		Hooks:    map[string]config.Hook{"zapier": {}},
		Intercept: &config.Intercept{Unknown: intercept.Block, Hosts: map[string]string{
			"api.sendgrid.com": "sendgrid", "hooks.zapier.com": "hook:zapier",
		}},
	}
	manifest := &config.Manifest{SchemaVersion: 1, Environment: "sandbox",
		Functions: []config.Function{{Name: "egress-sandbox", Handler: "intercept_handler.handler", TimeoutSeconds: 20}},
		Queues:    []config.Queue{{Name: "orders"}, {Name: "events-q"}},
		Rules:     []config.Rule{{Name: "things", EventPattern: json.RawMessage(`{"source":["app.test"]}`), Targets: []config.RuleTarget{{Queue: "events-q"}}}},
		Buckets:   []config.Bucket{{Name: "bkt"}},
	}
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
	res, err := s.Lambda.Invoke(context.Background(), "egress-sandbox", []byte(`{}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Preload, Loaded bool
		Mail, Hook, SQS int
		S3              int
		Events          struct{ FailedEntryCount int }
		Unknown         string
	}
	if err := json.Unmarshal(res.Payload, &got); err != nil || res.Failed() {
		t.Fatalf("%v %s %s %v", err, res.Payload, res.ErrorMessage, res.Logs)
	}
	if !got.Preload || !got.Loaded {
		t.Fatalf("the function ran without the preload: %+v", got)
	}
	if got.Mail != 202 || got.Hook != 200 || got.SQS != 200 || got.S3 != 200 || got.Events.FailedEntryCount != 0 {
		t.Errorf("answers %+v", got)
	}
	if got.Unknown != "ECONNREFUSED" {
		t.Errorf("an unknown host under block: %q", got.Unknown)
	}
	if n := len(s.Outbox.List("mail", 0)); n != 1 {
		t.Errorf("%d mails caught", n)
	}
	for _, q := range []string{"orders", "events-q"} {
		if msgs, _ := s.SQS.Peek(q, 10); len(msgs) != 1 {
			t.Errorf("queue %s has %d messages", q, len(msgs))
		}
	}
	if _, f, err := s.S3.Open("bkt", "k.txt"); err != nil {
		t.Errorf("the virtual-host PUT did not reach local S3: %v", err)
	} else {
		f.Close()
	}
	// The preload reports what it blocked a moment later.
	want := map[string]string{
		"local api.sendgrid.com sendgrid":         "egress-sandbox",
		"local hooks.zapier.com hook:zapier":      "egress-sandbox",
		"local sqs.us-east-2.amazonaws.com sqs":   "egress-sandbox",
		"local bkt.s3.us-east-2.amazonaws.com s3": "egress-sandbox",
		"block api.unknown.example unknown":       "egress-sandbox",
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		hosts := map[string]string{}
		for _, h := range s.egress.Hosts() {
			hosts[h.Decision+" "+h.Host+" "+h.Target] = strings.Join(h.Processes, ",")
		}
		missing := ""
		for k, v := range want {
			if hosts[k] != v {
				missing = k
			}
		}
		if missing == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("egress lacks %q: %v", missing, hosts)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestInterceptedRequestsLoseTheHeadersThePreloadAdded(t *testing.T) {
	var mu sync.Mutex
	var upstreamHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamHeaders = r.Header.Clone()
		mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	s := newManifestServer(t, &config.Local{
		AccountID: "000000000000", Region: "us-east-2", Node: "node",
		Postgres:  config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
		Intercept: &config.Intercept{Unknown: intercept.Warn},
		Replay:    map[string]config.ReplayService{"partner": {Upstream: upstream.URL, Mode: "passthrough", Hosts: []string{"api.partner.example"}}},
	}, &config.Manifest{SchemaVersion: 1, Environment: "sandbox"})

	r := httptest.NewRequest(http.MethodGet, "/_replay/partner/v1/things", nil)
	r.Host = "127.0.0.1:4566"
	r.Header.Set(intercept.HeaderOriginalHost, "api.partner.example")
	r.Header.Set(intercept.HeaderTarget, "replay:partner")
	r.Header.Set(intercept.HeaderProcess, "yarn start")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	mu.Lock()
	for _, h := range []string{intercept.HeaderOriginalHost, intercept.HeaderTarget, intercept.HeaderProcess} {
		if upstreamHeaders.Get(h) != "" {
			t.Errorf("the upstream got %s", h)
		}
	}
	mu.Unlock()
	hosts := s.status().Egress
	if len(hosts) != 1 || hosts[0].Host != "api.partner.example" || hosts[0].Decision != EgressLocal || hosts[0].Target != "replay:partner" || hosts[0].Processes[0] != "yarn start" {
		t.Fatalf("egress %+v", hosts)
	}
	// A service reached by its hosts is no env var.
	for _, v := range ServiceEnv(s.Local, s.replayServices, true) {
		if v.Key == "partner" {
			t.Errorf("ServiceEnv sets %s", v.Key)
		}
	}
}

func TestEgressReports(t *testing.T) {
	s := newManifestServer(t, &config.Local{AccountID: "000000000000", Region: "us-east-2", Node: "node",
		Postgres: config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}}}, &config.Manifest{SchemaVersion: 1, Environment: "sandbox"})
	cases := []struct {
		name, body string
		status     int
	}{
		{"a report", `{"process":"api","records":[{"decision":"warn","host":"api.example.com","method":"GET","path":"/v1","count":3},{"decision":"block","target":"unknown","host":"evil.example","method":"POST","path":"/"}]}`, http.StatusNoContent},
		{"a decision the preload never makes", `{"records":[{"decision":"local","host":"x.example"}]}`, http.StatusBadRequest},
		{"a record with no host", `{"records":[{"decision":"allow"}]}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if w := serve(t, s, http.MethodPost, "/_localaws/api/egress", c.body); w.Code != c.status {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.status)
		}
	}
	var out struct {
		Hosts  []EgressHost   `json:"hosts"`
		Recent []EgressRecord `json:"recent"`
	}
	if err := json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/egress", "").Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Hosts) != 2 || len(out.Recent) != 2 {
		t.Fatalf("%+v", out)
	}
	for _, h := range out.Hosts {
		if h.Host == "api.example.com" && (h.Count != 3 || h.Decision != "warn" || h.Processes[0] != "api") {
			t.Errorf("%+v", h)
		}
	}
}

func TestInterceptEnvOnlyWithAnInterceptSection(t *testing.T) {
	for _, on := range []bool{false, true} {
		local := &config.Local{AccountID: "000000000000", Region: "us-east-2", Node: "node", DataDir: t.TempDir(),
			Postgres:       config.Postgres{AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}},
			QueueURLEnv:    map[string]string{"ORDERS_QUEUE_URL": "orders"},
			AWSCredentials: "dummy"}
		if on {
			local.Intercept = &config.Intercept{Unknown: intercept.Warn, Hosts: map[string]string{"api.stripe.com": "stripe"}}
		}
		s := newManifestServer(t, local, &config.Manifest{SchemaVersion: 1, Environment: "sandbox"})
		env := map[string]string{}
		for _, kv := range s.functionEnv("fn", nil) {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		raw, set := env[intercept.EnvVar]
		_, statErr := os.Stat(filepath.Join(local.DataDir, "runtime", intercept.FileName))
		if set != on || (statErr == nil) != on {
			t.Fatalf("intercept %v: env set %v, preload written %v", on, set, statErr == nil)
		}
		if !on {
			continue
		}
		var cfg intercept.Config
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Unknown != "warn" || !cfg.AWS || len(cfg.Rules) != 1 || cfg.Rules[0].Host != "api.stripe.com" {
			t.Errorf("config %+v", cfg)
		}
		// What dotenv must not undo: the local queue URL, dummy keys, no profile.
		if q := cfg.Env["ORDERS_QUEUE_URL"]; q == nil || *q != local.QueueURL("orders") {
			t.Errorf("env ORDERS_QUEUE_URL = %v", q)
		}
		if k := cfg.Env["AWS_ACCESS_KEY_ID"]; k == nil || *k != "localaws" {
			t.Errorf("env AWS_ACCESS_KEY_ID = %v", k)
		}
		if p, listed := cfg.Env["AWS_PROFILE"]; !listed || p != nil {
			t.Errorf("AWS_PROFILE should be unset after dotenv: %v %v", listed, p)
		}
	}
}

// config.ServiceFakes is the one list of fakes: each must be a target
// intercept.hosts can name, and be served under its mount.
func TestEveryServiceFakeIsInterceptableAndServed(t *testing.T) {
	s, err := newTestServer(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, fake := range config.ServiceFakes {
		rule, err := intercept.ParseTarget("api.example.com", name, intercept.Targets{Fakes: config.FakeMounts()})
		if err != nil || rule.Prefix != fake.Mount {
			t.Errorf("intercept target %s: %+v, %v; want prefix %q", name, rule, err, fake.Mount)
		}
		if fake.Mount == "" {
			// Served by its API's own paths (/v3, /v1) or, for S3, by default.
			continue
		}
		if route, _ := s.route(httptest.NewRequest("POST", fake.Mount+"/probe", nil)); route != name {
			t.Errorf("%s is mounted at %s, which the server routes to %s", name, fake.Mount, route)
		}
	}
}
