package intercept

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckPattern(t *testing.T) {
	cases := []struct {
		pattern string
		ok      bool
	}{
		{"api.sendgrid.com", true},
		{"*.twilio.com", true},
		{"bedrock-runtime.*.amazonaws.com", true},
		{"Api.Stripe.com", false},
		{"*.com", false},
		{"localhost", false},
		{"api.*stripe.com", false},
		{"", false},
	}
	for _, c := range cases {
		if err := CheckPattern(c.pattern); (err == nil) != c.ok {
			t.Errorf("CheckPattern(%q) = %v, want ok %v", c.pattern, err, c.ok)
		}
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{"api.stripe.com", "API.Stripe.com.", true},
		{"*.twilio.com", "api.twilio.com", true},
		{"*.twilio.com", "api.dublin.ie1.twilio.com", true},
		{"*.twilio.com", "twilio.com", false},
		{"*.twilio.com", "eviltwilio.com", false},
		{"bedrock-runtime.*.amazonaws.com", "bedrock-runtime.us-east-2.amazonaws.com", true},
		{"bedrock-runtime.*.amazonaws.com", "bedrock-runtime.a.b.amazonaws.com", false},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.host); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.host, got, c.want)
		}
	}
}

func TestParseTarget(t *testing.T) {
	known := Targets{Fakes: testFakes, Hook: func(n string) bool { return n == "zapier" }, Replay: func(n string) bool { return n == "bedrock" }}
	cases := []struct {
		key, target string
		want        Rule
		err         string
	}{
		{"api.sendgrid.com", "sendgrid", Rule{Host: "api.sendgrid.com", Target: "sendgrid", Kind: "local"}, ""},
		{"*.twilio.com", "twilio", Rule{Host: "*.twilio.com", Target: "twilio", Kind: "twilio", Prefix: "/_twilio"}, ""},
		{"hooks.zapier.com", "hook:zapier", Rule{Host: "hooks.zapier.com", Target: "hook:zapier", Kind: "local", Prefix: "/_hooks/zapier"}, ""},
		{"www.googleapis.com/oauth2/", "google-oauth", Rule{Host: "www.googleapis.com", Path: "/oauth2/", Target: "google-oauth", Kind: "local", Prefix: "/_google-oauth"}, ""},
		{"bedrock-runtime.*.amazonaws.com", "replay:bedrock", Rule{Host: "bedrock-runtime.*.amazonaws.com", Target: "replay:bedrock", Kind: "local", Prefix: "/_replay/bedrock"}, ""},
		{"hooks.zapier.com", "hook:make", Rule{}, "names no hook"},
		{"x.example.com", "replay:nope", Rule{}, "names no replay service"},
		{"x.example.com", "mailgun", Rule{}, "is not a target"},
		{"*.com", "allow", Rule{}, "matches too much"},
	}
	for _, c := range cases {
		got, err := ParseTarget(c.key, c.target, known)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("ParseTarget(%q, %q) error = %v, want %q", c.key, c.target, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("ParseTarget(%q, %q) = %+v, %v; want %+v", c.key, c.target, got, err, c.want)
		}
	}
}

func TestCheckRewrite(t *testing.T) {
	cases := []struct {
		r  Rewrite
		ok bool
	}{
		{Rewrite{From: "https://${BUCKET}.s3.us-east-2.amazonaws.com/"}, true},
		{Rewrite{From: "https://s3.us-east-2.amazonaws.com/images/"}, true},
		{Rewrite{From: "https://s3.us-east-2.amazonaws.com/"}, false},
		{Rewrite{From: "https://cdn.example.com/"}, false},
		{Rewrite{From: "https://cdn.example.com/", To: "http://127.0.0.1:4566/cdn/"}, true},
		{Rewrite{From: "cdn.example.com"}, false},
	}
	for _, c := range cases {
		if err := CheckRewrite(c.r); (err == nil) != c.ok {
			t.Errorf("CheckRewrite(%+v) = %v, want ok %v", c.r, err, c.ok)
		}
	}
}

func TestBaseS3Bucket(t *testing.T) {
	cases := []struct {
		host, base, bucket string
		ok                 bool
	}{
		{"goodwin-nylas-sandbox.localaws:4566", "http://localaws:4566", "goodwin-nylas-sandbox", true},
		{"my.bucket.localhost:4566", "http://localhost:4566", "my.bucket", true},
		{"Bkt.LocalAWS.:4566", "http://localaws:4566", "bkt", true},
		{"bkt.localaws", "http://localaws", "bkt", true},
		{"bkt.localaws:80", "http://localaws", "bkt", true},
		{"localaws:4566", "http://localaws:4566", "", false},
		{"app.localhost:3000", "http://localhost:4566", "", false},
		{"bkt.localaws:4566", "http://127.0.0.1:4566", "", false},
		{"bkt.other:4566", "http://localaws:4566", "", false},
		{"b.localaws:4566", "http://localaws:4566", "", false},
		{"-bkt.localaws:4566", "http://localaws:4566", "", false},
	}
	for _, c := range cases {
		bucket, ok := BaseS3Bucket(c.host, c.base)
		if bucket != c.bucket || ok != c.ok {
			t.Errorf("BaseS3Bucket(%q, %q) = %q, %v; want %q, %v", c.host, c.base, bucket, ok, c.bucket, c.ok)
		}
	}
}

func TestABucketOnTheBaseHostGoesToS3(t *testing.T) {
	s := newStandIn(t)
	base := strings.Replace(s.url, "127.0.0.1", "localhost", 1)
	port := strings.TrimPrefix(base, "http://localhost")
	want := map[string]seen{
		"fetch":   {Method: "GET", Path: "/my.bucket/a/b.png", OriginalHost: "my.bucket.localhost", Target: "s3"},
		"request": {Method: "PUT", Path: "/bkt/k?x-id=PutObject", OriginalHost: "bkt.localhost", Target: "s3"},
		"plain":   {Method: "GET", Path: "/bkt/k"},
	}
	for _, route := range []bool{true, false} {
		cfg := testConfig(base, Block)
		cfg.Route = route
		out, _ := runNode(t, cfg, "bases3.js")
		var got struct {
			Seen      map[string]seen
			OtherPort string
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		for name, w := range want {
			g := got.Seen[name]
			if g.Method != w.Method || g.Path != w.Path || g.OriginalHost != w.OriginalHost || g.Target != w.Target {
				t.Errorf("route %v, %s: localaws saw %s %s from %q (%s), want %s %s from %q (%s)", route, name, g.Method, g.Path, g.OriginalHost, g.Target, w.Method, w.Path, w.OriginalHost, w.Target)
			}
			if g.Host != "localhost"+port {
				t.Errorf("route %v, %s: Host %q", route, name, g.Host)
			}
		}
		// Another port on a .localhost name is another app, not a bucket.
		if got.OtherPort == "" {
			t.Errorf("route %v: a request to another port reached localaws", route)
		}
	}
}

func TestNodeOptions(t *testing.T) {
	cases := []struct{ existing, path, want string }{
		{"", "/d/runtime/intercept.cjs", "--require /d/runtime/intercept.cjs"},
		{"--enable-source-maps", "/d/intercept.cjs", "--enable-source-maps --require /d/intercept.cjs"},
		{"--require /d/intercept.cjs", "/d/intercept.cjs", "--require /d/intercept.cjs"},
		{"", "/My Projects/x/intercept.cjs", `--require "/My Projects/x/intercept.cjs"`},
	}
	for _, c := range cases {
		if got := NodeOptions(c.existing, c.path); got != c.want {
			t.Errorf("NodeOptions(%q, %q) = %q, want %q", c.existing, c.path, got, c.want)
		}
	}
}

func TestEncodeOrdersRulesAsThePreloadTriesThem(t *testing.T) {
	cfg := Config{Rules: []Rule{{Host: "*.googleapis.com"}, {Host: "www.googleapis.com"}, {Host: "www.googleapis.com", Path: "/oauth2/"}, {Host: "*.a.googleapis.com"}}}
	var got Config
	if err := json.Unmarshal([]byte(cfg.Encode()), &got); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range got.Rules {
		order = append(order, r.Host+r.Path)
	}
	want := "www.googleapis.com/oauth2/ www.googleapis.com *.a.googleapis.com *.googleapis.com"
	if strings.Join(order, " ") != want {
		t.Fatalf("order %v, want %s", order, want)
	}
}

// seen is a request the stand-in localaws received.
type seen struct {
	Method       string `json:"method"`
	Path         string `json:"path"`
	Host         string `json:"host"`
	Proto        string `json:"proto"`
	OriginalHost string `json:"originalHost"`
	Target       string `json:"target"`
	Process      string `json:"process"`
	Body         string `json:"body"`
	ResponseURL  string `json:"responseUrl"`
}

type report struct {
	Process string `json:"process"`
	Records []struct {
		Decision string `json:"decision"`
		Target   string `json:"target"`
		Host     string `json:"host"`
		Method   string `json:"method"`
		Path     string `json:"path"`
		Count    int    `json:"count"`
	} `json:"records"`
}

// standIn is a localaws stand-in: it echoes what it received, over HTTP/1.1
// and h2c, and keeps the preload's egress reports.
type standIn struct {
	url     string
	mu      sync.Mutex
	reports []report
}

func newStandIn(t *testing.T) *standIn {
	t.Helper()
	s := &standIn{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/_localaws/api/egress" {
			var rep report
			if err := json.Unmarshal(body, &rep); err != nil {
				t.Errorf("egress report: %v", err)
			}
			s.mu.Lock()
			s.reports = append(s.reports, rep)
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(seen{
			Method: r.Method, Path: r.URL.RequestURI(), Host: r.Host, Proto: r.Proto,
			OriginalHost: r.Header.Get(HeaderOriginalHost), Target: r.Header.Get(HeaderTarget), Process: r.Header.Get(HeaderProcess),
			Body: string(body),
		})
	})}
	srv.Protocols = new(http.Protocols)
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	s.url = "http://" + ln.Addr().String()
	return s
}

func (s *standIn) records() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for _, rep := range s.reports {
		for _, r := range rep.Records {
			out[r.Host+" "+r.Method] = r.Decision + " " + r.Path + " by " + rep.Process
		}
	}
	return out
}

// runNode runs a testdata script with the preload and cfg; it returns
// stdout and stderr.
func runNode(t *testing.T, cfg Config, script string, args ...string) (string, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	preload, err := Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs(filepath.Join("testdata", script))
	cmd := exec.Command(node, append(append([]string{"--require", preload}, args...), abs)...)
	cmd.Env = append(os.Environ(), EnvVar+"="+cfg.Encode())
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, stderr.String())
	}
	return stdout.String(), stderr.String()
}

// testFakes stands in for config.FakeMounts, which this package can't
// import; config's tests check that every fake there parses here.
var testFakes = map[string]string{
	"sendgrid": "", "slack": "/_slack", "twilio": "/_twilio", "hubspot": "/_hubspot",
	"push": "/_push", "google-oauth": "/_google-oauth", "s3": "",
}

func testConfig(base, unknown string) Config {
	known := Targets{Fakes: testFakes}
	rule := func(key, target string) Rule {
		r, err := ParseTarget(key, target, known)
		if err != nil {
			panic(err)
		}
		return r
	}
	return Config{
		Base: base, Route: true, Unknown: unknown, AWS: true, Process: "test-app",
		Rules: []Rule{
			rule("api.sendgrid.com", "sendgrid"),
			rule("slack.com", "slack"),
			rule("*.twilio.com", "twilio"),
			rule("hooks.zapier.com", "hook:zapier"),
			rule("api.hubapi.com", "hubspot"),
			rule("fcm.googleapis.com", "push"),
			rule("www.googleapis.com/oauth2/", "google-oauth"),
			rule("blocked.example.com", "block"),
			ReplayRule("bedrock-runtime.*.amazonaws.com", "bedrock"),
		},
	}
}

func TestThePreloadRoutesEachClientToItsFake(t *testing.T) {
	s := newStandIn(t)
	out, _ := runNode(t, testConfig(s.url, Block), "routing.js")
	var got map[string]seen
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	local := strings.TrimPrefix(s.url, "http://")
	cases := []struct {
		name, method, path, host, target string
	}{
		{"sendgrid", "POST", "/v3/mail/send", "api.sendgrid.com", "sendgrid"},
		{"slackGet", "GET", "/_slack/api/conversations.list?limit=2", "slack.com", "slack"},
		{"twilioEdge", "POST", "/_twilio/api/2010-04-01/Accounts/AC1/Messages.json", "api.dublin.ie1.twilio.com", "twilio"},
		{"twilioLookups", "GET", "/_twilio/lookups/v2/PhoneNumbers/+15005550006", "lookups.twilio.com", "twilio"},
		{"zapier", "POST", "/_hooks/zapier/hooks/catch/1/abc/", "hooks.zapier.com", "hook:zapier"},
		{"s3Virtual", "GET", "/my.bucket/a/b.png", "my.bucket.s3.us-east-2.amazonaws.com", "s3"},
		{"s3Path", "GET", "/bkt/k?x-id=GetObject", "s3.us-east-2.amazonaws.com", "s3"},
		{"sqs", "POST", "/", "sqs.us-east-2.amazonaws.com", "sqs"},
		{"sqsLegacy", "GET", "/123456789012/orders", "us-east-2.queue.amazonaws.com", "sqs"},
		{"bedrock", "POST", "/_replay/bedrock/model/m/converse", "bedrock-runtime.us-east-2.amazonaws.com", "replay:bedrock"},
		{"oauthPath", "POST", "/_google-oauth/oauth2/v4/token", "www.googleapis.com", "google-oauth"},
		{"plainHTTP", "GET", "/_hooks/zapier/hooks/catch/2/", "hooks.zapier.com", "hook:zapier"},
		{"fcm", "POST", "/_push/v1/projects/p/messages:send", "fcm.googleapis.com", "push"},
	}
	for _, c := range cases {
		g, ok := got[c.name]
		if !ok {
			t.Errorf("%s: no answer", c.name)
			continue
		}
		if g.Method != c.method || g.Path != c.path || g.OriginalHost != c.host || g.Target != c.target {
			t.Errorf("%s: localaws saw %s %s from %s (%s), want %s %s from %s (%s)", c.name, g.Method, g.Path, g.OriginalHost, g.Target, c.method, c.path, c.host, c.target)
		}
		// The server refuses a Host that is not its own (DNS rebinding).
		if g.Host != local {
			t.Errorf("%s: Host/:authority %q, want localaws's %q", c.name, g.Host, local)
		}
		if g.Process != "test-app" {
			t.Errorf("%s: process %q", c.name, g.Process)
		}
	}
	if got["fcm"].Proto != "HTTP/2.0" {
		t.Errorf("http2 arrived as %s", got["fcm"].Proto)
	}
	if got["sendgrid"].Body != `{"a":1}` || got["bedrock"].Body != `{"messages":[]}` {
		t.Errorf("bodies: %q, %q", got["sendgrid"].Body, got["bedrock"].Body)
	}
	if got["zapier"].ResponseURL != "https://hooks.zapier.com./hooks/catch/1/abc/" {
		t.Errorf("fetch's response.url = %q, want the URL the code asked for", got["zapier"].ResponseURL)
	}
}

func TestThePreloadReachesESModules(t *testing.T) {
	s := newStandIn(t)
	out, _ := runNode(t, testConfig(s.url, Block), "esm.mjs")
	var got seen
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Path != "/_hubspot/crm/v3/objects/deals" || got.OriginalHost != "api.hubapi.com" {
		t.Fatalf("saw %+v", got)
	}
}

func TestBlockedHostsFailAndAreReported(t *testing.T) {
	s := newStandIn(t)
	out, _ := runNode(t, testConfig(s.url, Block), "block.js")
	var got map[string]struct {
		OK        bool   `json:"ok"`
		Message   string `json:"message"`
		Code      string `json:"code"`
		Cause     string `json:"cause"`
		CauseCode string `json:"causeCode"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	cases := []struct{ name, want string }{
		{"get", `unknown.example is not in localaws.json intercept.hosts, and intercept.unknown is "block"`},
		{"rule", `intercept.hosts maps blocked.example.com to "block"`},
		{"tlsToFake", "api.sendgrid.com goes to localaws's sendgrid, but this client opened TLS itself"},
		{"http2", "grpc.unknown.example"},
	}
	for _, c := range cases {
		g := got[c.name]
		if g.OK || !strings.Contains(g.Message, c.want) || g.Code != "ECONNREFUSED" {
			t.Errorf("%s: %+v, want ECONNREFUSED naming %q", c.name, g, c.want)
		}
	}
	if f := got["fetch"]; f.Message != "fetch failed" || !strings.Contains(f.Cause, "unknown.example") || f.CauseCode != "ECONNREFUSED" {
		t.Errorf("fetch: %+v, want fetch failed caused by the block", f)
	}
	if strings.Contains(got["get"].Message, "token=abc") {
		t.Errorf("the error carries the query string: %s", got["get"].Message)
	}
	if a := got["aws"]; a.OK || !strings.Contains(a.Cause, "an AWS service localaws does not emulate") {
		t.Errorf("an AWS service localaws lacks: %+v", a)
	}
	records := s.records()
	for host, want := range map[string]string{
		"unknown.example GET":          "block /secret by test-app",
		"unknown.example POST":         "block /fetched by test-app",
		"blocked.example.com GET":      "block / by test-app",
		"api.sendgrid.com CONNECT":     "block / by test-app",
		"grpc.unknown.example CONNECT": "block / by test-app",
	} {
		if records[host] != want {
			t.Errorf("reported %s as %q, want %q", host, records[host], want)
		}
	}
}

func TestWarnLetsUnknownHostsOutAndSaysSoOnce(t *testing.T) {
	s := newStandIn(t)
	out, stderr := runNode(t, testConfig(s.url, Warn), "warn.js")
	if strings.Contains(out, "ECONNREFUSED") {
		t.Fatalf("warn blocked the request: %s", out)
	}
	if n := strings.Count(stderr, "localaws: GET https://unknown.invalid"); n != 1 {
		t.Errorf("warned %d times:\n%s", n, stderr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for s.records()["unknown.invalid GET"] == "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := s.records()["unknown.invalid GET"]; got != "warn /one by test-app" {
		t.Errorf("reported %q", got)
	}
}

func TestWithoutAnInterceptSectionNothingIsRouted(t *testing.T) {
	s := newStandIn(t)
	cfg := testConfig(s.url, Block)
	cfg.Route = false
	out, stderr := runNode(t, cfg, "warn.js")
	if strings.Contains(out, "ECONNREFUSED") || strings.Contains(stderr, "localaws") {
		t.Fatalf("the preload acted on a request: %s %s", out, stderr)
	}
	if got := s.records(); len(got) != 0 {
		t.Fatalf("reported %v", got)
	}
}

// fakeDotenv writes a package laid out as dotenv 16 is: lib/main.js with
// config, configDotenv, populate and parse; config.js requiring ./lib/main.
func fakeDotenv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pkg := filepath.Join(dir, "node_modules", "dotenv")
	files := map[string]string{
		"package.json": `{"name":"dotenv","version":"16.4.5","main":"lib/main.js"}`,
		"lib/main.js": `const fs = require('fs')
function parse(src) { const out = {}; for (const line of String(src).split('\n')) { const m = /^([\w.-]+)=(.*)$/.exec(line); if (m) out[m[1]] = m[2] } return out }
function populate(target, parsed, options = {}) { for (const k of Object.keys(parsed)) if (options.override || !(k in target)) target[k] = parsed[k] }
function configDotenv(options = {}) { const parsed = parse(fs.readFileSync(require('path').resolve(process.cwd(), '.env'), 'utf8')); DotenvModule.populate(process.env, parsed, options); return { parsed } }
function config(options) { return DotenvModule.configDotenv(options) }
const DotenvModule = { configDotenv, config, parse, populate }
module.exports = DotenvModule`,
		"config.js": `(function () { require('./lib/main').config({ override: true }) })()`,
		".env":      "",
	}
	for name, content := range files {
		path := filepath.Join(pkg, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := "QUEUE_URL=https://sqs.us-east-2.amazonaws.com/123456789012/real\nAWS_PROFILE=prod\nOTHER=kept\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLocalawsVariablesOutliveDotenvOverride(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := fakeDotenv(t)
	// In dir, so require('dotenv') finds the package there.
	script, err := os.ReadFile("testdata/dotenv.js")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.js"), script, 0o644); err != nil {
		t.Fatal(err)
	}
	local := "http://127.0.0.1:4566/000000000000/orders"
	cfg := Config{Base: "http://127.0.0.1:4566", Unknown: Allow, Env: map[string]*string{"QUEUE_URL": &local, "AWS_PROFILE": nil}}
	preload, err := Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dotenvConfig := filepath.Join(dir, "node_modules", "dotenv", "config.js")
	for _, order := range [][]string{
		{"--require", preload},
		// dotenv/config before the preload, and after it.
		{"--require", dotenvConfig, "--require", preload},
		{"--require", preload, "--require", dotenvConfig},
	} {
		cmd := exec.Command(node, append(order, "app.js")...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), EnvVar+"="+cfg.Encode(), "QUEUE_URL="+local)
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v", order, err)
		}
		var got struct {
			Queue   string  `json:"queue"`
			Profile *string `json:"profile"`
			Other   string  `json:"other"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		if got.Queue != local || got.Profile != nil || got.Other != "kept" {
			t.Errorf("with %v: %+v; want the local queue, no AWS_PROFILE and the file's OTHER", order[1:], got)
		}
	}
}

func TestServedResponsesHaveImageURLsRewritten(t *testing.T) {
	cfg := Config{Base: "http://127.0.0.1:4566", Unknown: Allow, Rewrite: []Rewrite{
		{From: "https://${LOCALAWS_TEST_BUCKET}.s3.us-east-2.amazonaws.com/"},
		{From: "https://${LOCALAWS_TEST_UNSET}.s3.us-east-2.amazonaws.com/"},
	}}
	t.Setenv("LOCALAWS_TEST_BUCKET", "img-bucket")
	out, _ := runNode(t, cfg, "rewrite.js")
	var got map[string]struct {
		Body   string `json:"body"`
		Length string `json:"length"`
		Bytes  int    `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	cases := []struct{ path, body string }{
		{"/json", `{"logo":"http://127.0.0.1:4566/img-bucket/logos/a.png","other":"https://example.com/x"}`},
		{"/streamed", `<img src="http://127.0.0.1:4566/img-bucket/p.png">`},
		// Compressed and binary bodies are left alone, as is a rule whose
		// variable is unset.
		{"/gzip", `{"logo":"https://img-bucket.s3.us-east-2.amazonaws.com/z.png"}`},
		{"/png", "https://img-bucket.s3.us-east-2.amazonaws.com/"},
		{"/unset", "https://.s3.us-east-2.amazonaws.com/x"},
	}
	for _, c := range cases {
		g := got[c.path]
		if g.Body != c.body {
			t.Errorf("%s: body %q, want %q", c.path, g.Body, c.body)
		}
		if g.Length != "" && g.Length != itoa(g.Bytes) {
			t.Errorf("%s: Content-Length %s for %d bytes", c.path, g.Length, g.Bytes)
		}
	}
	if got["/json"].Length == "" {
		t.Error("/json lost its Content-Length")
	}
}

func itoa(n int) string { raw, _ := json.Marshal(n); return string(raw) }

func TestWriteReplacesTheFileAtomically(t *testing.T) {
	dir := t.TempDir()
	path, err := Write(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(dir); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != string(preload) {
		t.Fatal("Write left a stale preload")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("Write left %d files", len(entries))
	}
}
