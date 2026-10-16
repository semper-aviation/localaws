package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/server"
)

func TestMain(m *testing.M) {
	logx.SetQuiet(true)
	os.Exit(m.Run())
}

// fakeServer answers canned JSON by "METHOD /path" and records requests.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	routes   map[string]string
	requests []string
	calls    []fakeCall
}

// fakeCall is one request in full.
type fakeCall struct{ route, query, body string }

func newFakeServer(t *testing.T, routes map[string]string) *fakeServer {
	f := &fakeServer{routes: routes}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.calls = append(f.calls, fakeCall{r.Method + " " + r.URL.Path, r.URL.RawQuery, string(raw)})
		body, ok := f.routes[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = `{"error":"not found"}`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) count(route string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if r == route {
			n++
		}
	}
	return n
}

// stoppedURL is a base URL nothing listens on.
func stoppedURL(t *testing.T) string {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

func TestGlobalArgs(t *testing.T) {
	cases := []struct {
		name, config string
		args, rest   []string
	}{
		{"none", "", []string{"serve", "--schedules"}, []string{"serve", "--schedules"}},
		{"--config path", "/x/localaws.json", []string{"--config", "/x/localaws.json", "serve"}, []string{"serve"}},
		{"--config=path", "/x/localaws.json", []string{"--config=/x/localaws.json", "serve"}, []string{"serve"}},
		{"--config=path after the command", "/x/localaws.json", []string{"invoke", "fn", "--config=/x/localaws.json", "{}"}, []string{"invoke", "fn", "{}"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, rest, err := globalArgs(c.args)
			if err != nil || path != c.config || !slices.Equal(rest, c.rest) {
				t.Fatalf("globalArgs(%q) = %q, %q, %v", c.args, path, rest, err)
			}
		})
	}
	for _, args := range [][]string{{"serve", "--config"}, {"--config=", "serve"}} {
		if _, _, err := globalArgs(args); err == nil {
			t.Errorf("globalArgs(%q) accepted a --config without a path", args)
		}
	}
}

func TestHooksRespondTakesOnlyAnHTTPStatus(t *testing.T) {
	f := newFakeServer(t, map[string]string{"POST /_localaws/api/hooks/respond": `{}`})
	c := &client{base: f.URL}
	for _, status := range []string{"99", "150", "600", "1000", "abc"} {
		if err := c.hooks([]string{"respond", "zapier", status}); err == nil {
			t.Errorf("status %s was accepted", status)
		}
	}
	if n := f.count("POST /_localaws/api/hooks/respond"); n != 0 {
		t.Fatalf("%d requests sent for invalid statuses", n)
	}
	if err := c.hooks([]string{"respond", "zapier", "503"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("POST /_localaws/api/hooks/respond"); n != 1 {
		t.Fatalf("%d requests for 503, want 1", n)
	}
	// 0 puts the configured answer back.
	if err := c.hooks([]string{"respond", "zapier", "0"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("POST /_localaws/api/hooks/respond"); n != 2 {
		t.Fatalf("%d requests after 0, want 2", n)
	}
}

func TestCommandsRefuseToChangeAnotherCheckoutsServer(t *testing.T) {
	routes := map[string]string{
		"GET /_localaws/api/status":  `{"baseUrl": "http://127.0.0.1:4566", "dataDir": "/other/checkout/.data"}`,
		"POST /_localaws/api/reset":  `{"components": []}`,
		"GET /_localaws/api/outbox":  `[]`,
		"POST /_localaws/api/invoke": `{}`,
	}

	t.Run("a change is refused", func(t *testing.T) {
		f := newFakeServer(t, routes)
		c := &client{base: f.URL, dataDir: "/this/checkout/.data"}
		err := c.reset(&config.Local{DataDir: "/this/checkout/.data"}, []string{"sqs"})
		if err == nil || !strings.Contains(err.Error(), "belongs to another checkout") || !strings.Contains(err.Error(), "/other/checkout/.data") {
			t.Fatalf("err = %v", err)
		}
		if n := f.count("POST /_localaws/api/reset"); n != 0 {
			t.Fatal("the reset reached the other checkout's server")
		}
	})

	t.Run("a read goes ahead with a warning", func(t *testing.T) {
		f := newFakeServer(t, routes)
		var stderr bytes.Buffer
		c := &client{base: f.URL, dataDir: "/this/checkout/.data", stderr: &stderr}
		if err := c.outbox(nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stderr.String(), "belongs to another checkout") {
			t.Fatalf("no warning: %q", stderr.String())
		}
	})

	t.Run("this checkout's server is changed", func(t *testing.T) {
		f := newFakeServer(t, routes)
		c := &client{base: f.URL, dataDir: "/other/checkout/.data"}
		if err := c.reset(&config.Local{DataDir: "/other/checkout/.data"}, []string{"sqs"}); err != nil {
			t.Fatal(err)
		}
		if n := f.count("POST /_localaws/api/reset"); n != 1 {
			t.Fatalf("%d resets sent, want 1", n)
		}
	})
}

func TestRunCommand(t *testing.T) {
	dataDir := t.TempDir()
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{".env.local": "ORDERS_QUEUE_URL=https://sqs.us-east-2.amazonaws.com/123456789012/orders\nSTRIPE_API_KEY=\n"})
	local := &config.Local{
		Port: 4566, AccountID: "000000000000", DataDir: dataDir, RepoRoot: repo, EnvFiles: []string{".env.local"}, AppEnvFile: ".env.local",
		AWSCredentials: "dummy",
		QueueURLEnv:    map[string]string{"ORDERS_QUEUE_URL": "orders"},
		EnvDefaults:    map[string]string{"STRIPE_API_KEY": "sk_test_localaws"},
		Intercept:      &config.Intercept{Unknown: "block", Hosts: map[string]string{"api.stripe.com": "stripe"}},
	}
	ours := map[string]string{"GET /_localaws/api/status": `{"dataDir": ` + strconvQuote(dataDir) + `}`}

	t.Run("refuses when localaws is not running", func(t *testing.T) {
		err := runCommand(local, &client{base: stoppedURL(t), dataDir: dataDir}, []string{"true"})
		if err == nil || !strings.Contains(err.Error(), "localaws is not running") || !strings.Contains(err.Error(), "localaws serve") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("refuses another checkout's server", func(t *testing.T) {
		f := newFakeServer(t, map[string]string{"GET /_localaws/api/status": `{"dataDir": "/other/checkout/.data"}`})
		err := runCommand(local, &client{base: f.URL, dataDir: dataDir}, []string{"true"})
		if err == nil || !strings.Contains(err.Error(), "belongs to another checkout") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("exits with the command's status", func(t *testing.T) {
		f := newFakeServer(t, ours)
		err := runCommand(local, &client{base: f.URL, dataDir: dataDir}, []string{"--", "sh", "-c", "exit 3"})
		var code exitCode
		if !errors.As(err, &code) || code != 3 {
			t.Fatalf("err = %v, want exit status 3", err)
		}
	})
	t.Run("gives the command localaws's variables and the preload", func(t *testing.T) {
		f := newFakeServer(t, ours)
		out := filepath.Join(t.TempDir(), "env")
		t.Setenv("NODE_OPTIONS", "--enable-source-maps")
		t.Setenv("AWS_PROFILE", "prod")
		script := `printf '%s\n' "$NODE_OPTIONS" "$ORDERS_QUEUE_URL" "$STRIPE_API_KEY" "$AWS_ACCESS_KEY_ID" "${AWS_PROFILE-unset}" "$LOCALAWS_INTERCEPT" > ` + out
		if err := runCommand(local, &client{base: f.URL, dataDir: dataDir}, []string{"sh", "-c", script}); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(out)
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		preload := filepath.Join(dataDir, "runtime", "intercept.cjs")
		want := []string{"--enable-source-maps --require " + preload, "http://127.0.0.1:4566/000000000000/orders", "sk_test_localaws", "localaws", "unset"}
		if len(lines) != 6 || !reflect.DeepEqual(lines[:5], want) {
			t.Fatalf("env %q, want %q", lines, want)
		}
		var cfg struct {
			Unknown string             `json:"unknown"`
			Process string             `json:"process"`
			Env     map[string]*string `json:"env"`
		}
		if err := json.Unmarshal([]byte(lines[5]), &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Unknown != "block" || !strings.HasPrefix(cfg.Process, "sh -c") || cfg.Env["ORDERS_QUEUE_URL"] == nil || *cfg.Env["ORDERS_QUEUE_URL"] != want[1] {
			t.Fatalf("intercept settings %+v", cfg)
		}
		if p, ok := cfg.Env["AWS_PROFILE"]; !ok || p != nil {
			t.Fatal("AWS_PROFILE is not unset after dotenv")
		}
		if _, err := os.Stat(preload); err != nil {
			t.Fatal(err)
		}
	})
}

func strconvQuote(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func TestRerunAndScheduleRunFailWhenTheFunctionFails(t *testing.T) {
	const id = "5f1c2a9e-0000-4000-8000-000000000001"
	for _, c := range []struct {
		status string
		fails  bool
	}{{"ok", false}, {"error", true}} {
		f := newFakeServer(t, map[string]string{
			"POST /_localaws/api/invocations/" + id + "/replay": `{"requestId": "` + id + `", "failed": ` + map[bool]string{true: "true", false: "false"}[c.fails] + `}`,
			"POST /_localaws/api/schedules/run":                 `{"requestIds": ["` + id + `"]}`,
			"GET /_localaws/api/invocations/" + id:              `{"id": "` + id + `", "function": "fn-sandbox", "status": "` + c.status + `", "request": "{}"}`,
		})
		cl := &client{base: f.URL}
		if err := cl.rerun([]string{id}); (err != nil) != c.fails {
			t.Errorf("rerun of a %s invocation: err = %v", c.status, err)
		}
		if err := cl.schedule([]string{"run", "fn"}); (err != nil) != c.fails {
			t.Errorf("schedule run of a %s invocation: err = %v", c.status, err)
		}
	}
}

// files lists every file under dir, relative to it.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func writeFiles(t *testing.T, dir string, contents map[string]string) {
	t.Helper()
	for name, body := range contents {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResetWhileStopped(t *testing.T) {
	saved := map[string]string{
		"state/sqs.json":                `{}`,
		"state/outbox.json":             `{}`,
		"state/replay.json":             `{}`,
		"state/replay-upstreams.json":   `{"FLIGHTAWARE_API_URL": "https://aeroapi.flightaware.com/aeroapi/"}`,
		"replay/FLIGHTAWARE_API_URL/1":  `recorded`,
		"s3/emails/a.txt.__obj__":       `x`,
		"webhooks/sendgrid-ecdsa.pem":   `key`,
		"runtime/bootstrap.cjs":         `code`,
		"state/invocations.json":        `{}`,
		"state/hubspot.json.unreadable": `{`,
	}
	cases := []struct {
		component string
		left      []string
	}{
		{"all", []string{"runtime/bootstrap.cjs", "state/replay-upstreams.json", "webhooks/sendgrid-ecdsa.pem"}},
		{"replay", []string{"runtime/bootstrap.cjs", "s3/emails/a.txt.__obj__", "state/hubspot.json.unreadable", "state/invocations.json", "state/outbox.json", "state/replay-upstreams.json", "state/sqs.json", "webhooks/sendgrid-ecdsa.pem"}},
		{"s3", []string{"replay/FLIGHTAWARE_API_URL/1", "runtime/bootstrap.cjs", "state/hubspot.json.unreadable", "state/invocations.json", "state/outbox.json", "state/replay-upstreams.json", "state/replay.json", "state/sqs.json", "webhooks/sendgrid-ecdsa.pem"}},
		{"sqs", []string{"replay/FLIGHTAWARE_API_URL/1", "runtime/bootstrap.cjs", "s3/emails/a.txt.__obj__", "state/hubspot.json.unreadable", "state/invocations.json", "state/outbox.json", "state/replay-upstreams.json", "state/replay.json", "webhooks/sendgrid-ecdsa.pem"}},
	}
	for _, c := range cases {
		t.Run(c.component, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, saved)
			cl := &client{base: stoppedURL(t), dataDir: dir}
			if err := cl.reset(&config.Local{DataDir: dir}, []string{c.component}); err != nil {
				t.Fatal(err)
			}
			if got := files(t, dir); !slices.Equal(got, c.left) {
				t.Fatalf("left %v\nwant %v", got, c.left)
			}
		})
	}

	t.Run("an unknown component is refused and nothing is removed", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, saved)
		before := files(t, dir)
		cl := &client{base: stoppedURL(t), dataDir: dir}
		if err := cl.reset(&config.Local{DataDir: dir}, []string{"outbx"}); err == nil {
			t.Fatal("reset outbx succeeded")
		}
		if got := files(t, dir); !slices.Equal(got, before) {
			t.Fatalf("files changed: %v", got)
		}
	})
}

func TestStoppedServerIsReportedAsNotRunning(t *testing.T) {
	err := (&client{base: stoppedURL(t)}).get("/_localaws/api/status", nil)
	if !errors.Is(err, errNotRunning) {
		t.Fatalf("err = %v", err)
	}
}

func TestPostgresBridgeIsOnUnlessDisabled(t *testing.T) {
	for _, c := range []struct {
		name, postgres string
		want           bool
	}{
		{"not mentioned", ``, true},
		{"enabled true", `, "postgres": {"enabled": true}`, true},
		{"enabled false", `, "postgres": {"enabled": false}`, false},
		{"other keys only", `, "postgres": {"immediate": true}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{
				"localaws.json": `{"manifest": "manifest.json"` + c.postgres + `}`,
				"manifest.json": `{"schemaVersion": 1, "environment": "sandbox"}`,
			})
			local, _, err := config.Load(filepath.Join(dir, "localaws.json"))
			if err != nil {
				t.Fatal(err)
			}
			if got := local.Postgres.Enabled != nil && *local.Postgres.Enabled; got != c.want {
				t.Fatalf("enabled = %v, want %v", got, c.want)
			}
		})
	}
}

// doctorProject writes a project with a localaws.json and returns its config.
func doctorProject(t *testing.T, localJSON string, files map[string]string) (*config.Local, *config.Manifest) {
	t.Helper()
	dir := t.TempDir()
	all := map[string]string{
		"localaws.json": localJSON,
		"manifest.json": `{"schemaVersion": 1, "environment": "sandbox", "functions": [
			{"name": "fn-sandbox", "handler": "dist/fn.handler"}]}`,
		"dist/fn.js": `exports.handler = async () => ({})`,
	}
	for k, v := range files {
		all[k] = v
	}
	writeFiles(t, dir, all)
	local, manifest, err := config.Load(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	return local, manifest
}

func runDoctorText(t *testing.T, local *config.Local, manifest *config.Manifest, base string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runDoctor(&out, local, manifest, &client{base: base, dataDir: local.DataDir}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestDoctor(t *testing.T) {
	const base = `"manifest": "manifest.json", "repoRoot": ".", "dataDir": ".data", "port": 4671`

	t.Run("a configured database is checked while the server is stopped", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "postgres": {"url": "postgres://u:p@127.0.0.1:1/db"}}`, nil)
		out := runDoctorText(t, local, manifest, stoppedURL(t))
		if strings.Contains(out, "no database configured") || !strings.Contains(out, "cannot connect to") {
			t.Fatalf("doctor output:\n%s", out)
		}
	})

	t.Run("the hosts the code reached or was refused are reported", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "envFiles": [".env"], "appEnvFile": ".env", "intercept": {"unknown": "warn", "hosts": {"api.stripe.com": "stripe"}}}`, map[string]string{
			".env": "ORDERS_QUEUE_URL=https://sqs.us-east-2.amazonaws.com/123456789012/orders\n",
		})
		f := newFakeServer(t, map[string]string{"GET /_localaws/api/status": `{"baseUrl": "http://127.0.0.1:4671", "dataDir": ` + strconvQuote(local.DataDir) + `, "egress": [
			{"host": "api.stripe.com", "decision": "local", "target": "stripe", "count": 4, "processes": ["yarn start"]},
			{"host": "api.segment.io", "decision": "warn", "target": "unknown", "count": 2, "processes": ["yarn start"]},
			{"host": "evil.example", "decision": "block", "target": "block", "count": 1, "processes": ["etl-sandbox"]}]}`})
		out := runDoctorText(t, local, manifest, f.URL)
		for _, want := range []string{
			"1 host rule(s) route requests to localaws; AWS hosts go to localaws; other hosts: warn",
			"reached the real network, not mapped in intercept.hosts: api.segment.io (2×, yarn start)",
			"blocked (the code got a connection error): evil.example (1×, etl-sandbox)",
			"start the app with `localaws run -- <command>`",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output lacks %q:\n%s", want, out)
			}
		}
		// Routed by host, a real queue URL is fine.
		if strings.Contains(out, "real SQS queue URL") || strings.Contains(out, "does not point at localaws") {
			t.Errorf("doctor still asks for env-file changes:\n%s", out)
		}
	})

	t.Run("a handler without an export does not crash it", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`}`, map[string]string{
			"manifest.json": `{"schemaVersion": 1, "environment": "sandbox", "functions": [{"name": "fn-sandbox", "handler": "index"}]}`,
		})
		out := runDoctorText(t, local, manifest, stoppedURL(t))
		if !strings.Contains(out, `handlers must be <file>.<export>, as Lambda's are: fn-sandbox ("index")`) {
			t.Fatalf("doctor output:\n%s", out)
		}
	})

	t.Run("the data directory is left as it is", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "envFiles": [".env"], "replay": {"PARTNER_URL": {}}}`, map[string]string{
			".env":                              "PARTNER_URL=https://partner.example.test/api\n",
			".data/state/replay-upstreams.json": `{}`,
			".data/state/sqs.json":              `not json`,
			".data/s3/emails/Upper.__obj__":     `x`,
		})
		before := files(t, local.DataDir)
		runDoctorText(t, local, manifest, stoppedURL(t))
		if after := files(t, local.DataDir); !slices.Equal(after, before) {
			t.Fatalf("doctor changed the data directory:\nbefore %v\nafter  %v", before, after)
		}
		if raw, _ := os.ReadFile(filepath.Join(local.DataDir, "state", "replay-upstreams.json")); string(raw) != `{}` {
			t.Fatalf("replay-upstreams.json rewritten: %s", raw)
		}
	})

	t.Run("the app's env file must itself point at localaws", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "envFiles": ["app/.env", "lambda/.env"], "appEnvFile": "app/.env"}`, map[string]string{
			"app/.env": "APP=1\n",
			"lambda/.env": "AWS_ENDPOINT_URL_SQS=http://127.0.0.1:4671\nAWS_ENDPOINT_URL_S3=http://127.0.0.1:4671\n" +
				"AWS_ENDPOINT_URL_LAMBDA=http://127.0.0.1:4671\nAWS_ENDPOINT_URL_KMS=http://127.0.0.1:4671\n",
		})
		out := runDoctorText(t, local, manifest, stoppedURL(t))
		if !strings.Contains(out, "app/.env (the app's env file) does not point at localaws for 4 variable(s)") ||
			!strings.Contains(out, "lambda/.env has some of them, but the app does not read it") {
			t.Fatalf("doctor output:\n%s", out)
		}
	})

	t.Run("a replay variable whose upstream was forgotten", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "envFiles": [".env"], "replay": {"PARTNER_URL": {}}}`, map[string]string{
			".env": "PARTNER_URL=http://127.0.0.1:4671/_replay/PARTNER_URL\n",
		})
		out := runDoctorText(t, local, manifest, stoppedURL(t))
		if !strings.Contains(out, "PARTNER_URL point(s) at localaws's /_replay/, but localaws no longer knows the real URL") {
			t.Fatalf("doctor output:\n%s", out)
		}
	})

	t.Run("a queue only queueUrlEnv names", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`, "queueUrlEnv": {"X_QUEUE_URL": "misspelt-queue"}}`, nil)
		out := runDoctorText(t, local, manifest, stoppedURL(t))
		if !strings.Contains(out, "localaws creates them, but no function consumes what is sent there: X_QUEUE_URL → misspelt-queue") {
			t.Fatalf("doctor output:\n%s", out)
		}
	})

	t.Run("another checkout's server on the port", func(t *testing.T) {
		local, manifest := doctorProject(t, `{`+base+`}`, nil)
		f := newFakeServer(t, map[string]string{
			"GET /_localaws/api/status": `{"baseUrl": "http://127.0.0.1:4671", "dataDir": "/other/checkout/.data", "postgres": "x"}`,
		})
		out := runDoctorText(t, local, manifest, f.URL)
		if !strings.Contains(out, "belongs to another checkout (its state is in /other/checkout/.data") {
			t.Fatalf("doctor output:\n%s", out)
		}
	})
}

func TestManifestFromSynth(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"localaws.json": `{"repoRoot": ".", "dataDir": ".data", "port": 4672, "doctor": {"manifestSources": ["infra"]},
			"manifest": {"synth": {"command": "cp fixture/app.template.json {out}/", "handlerEnv": "H"}}}`,
		"infra/app.ts": "new App()",
		"fixture/app.template.json": `{"Resources": {"F": {"Type": "AWS::Lambda::Function",
			"Properties": {"FunctionName": "fn-sandbox", "Environment": {"Variables": {"H": "dist/fn.handler"}}}}}}`,
		"dist/fn.js": `exports.handler = async () => ({})`,
	})
	local, err := config.LoadLocal(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	doctorSays := func() string {
		manifest, err := config.LoadManifest(local)
		if errors.Is(err, config.ErrManifestNotBuilt) {
			manifest = &config.Manifest{SchemaVersion: config.ManifestSchemaVersion}
		} else if err != nil {
			t.Fatal(err)
		}
		return runDoctorText(t, local, manifest, stoppedURL(t))
	}

	if out := doctorSays(); !strings.Contains(out, "the manifest has not been built from the CDK synth yet") {
		t.Fatalf("doctor before a build:\n%s", out)
	}
	if err := manifestCommand(local, nil); err != nil {
		t.Fatal(err)
	}
	if out := doctorSays(); !strings.Contains(out, "manifest built from the CDK synth") || !strings.Contains(out, "all 1 handlers are built") {
		t.Fatalf("doctor after a build:\n%s", out)
	}
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "infra", "app.ts"), later, later)
	if out := doctorSays(); !strings.Contains(out, "the infrastructure code changed since the manifest was built") {
		t.Fatalf("doctor after editing the stacks:\n%s", out)
	}

	// serve rebuilds a stale manifest; when that fails it serves the last
	// one rather than nothing, and with none it cannot start.
	local.Manifest.Synth.Command = "echo 'synth broke' >&2; exit 1"
	if err := refreshManifest(local); err != nil {
		t.Fatalf("a failed rebuild with a manifest to fall back on: %v", err)
	}
	if _, err := config.LoadManifest(local); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(local.Manifest.Path)
	if err := refreshManifest(local); err == nil || !strings.Contains(err.Error(), "synth broke") {
		t.Fatalf("a failed first build: %v", err)
	}
}

// A manifest built from the synth runs its functions as a file's do: with
// the intercept preload, so they reach the fakes by their real hosts.
func TestASynthManifestsFunctionsGetTheInterceptPreload(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"localaws.json": fmt.Sprintf(`{"repoRoot": ".", "dataDir": ".data", "port": %d,
			"manifest": {"synth": {"command": "cp fixture/app.template.json {out}/", "handlerEnv": "H"}},
			"intercept": {"unknown": "block", "hosts": {"api.sendgrid.com": "sendgrid"}}}`, ln.Addr().(*net.TCPAddr).Port),
		"fixture/app.template.json": `{"Resources": {"F": {"Type": "AWS::Lambda::Function",
			"Properties": {"FunctionName": "mailer-sandbox", "Timeout": 20, "Environment": {"Variables": {"H": "dist/mailer.handler"}}}}}}`,
		"dist/mailer.js": `exports.handler = async () => {
			const loaded = Boolean(globalThis[Symbol.for('localaws.intercept.loaded')])
			const res = await fetch('https://api.sendgrid.com/v3/mail/send', { method: 'POST',
				headers: { authorization: 'Bearer SG.x', 'content-type': 'application/json' },
				body: JSON.stringify({ personalizations: [{ to: [{ email: 'a@example.test' }] }], from: { email: 'b@example.test' }, subject: 's', content: [{ type: 'text/plain', value: 'v' }] }) })
			return { loaded, status: res.status }
		}`,
	})
	local, err := config.LoadLocal(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	// As serve starts: build the manifest, then load it.
	if err := refreshManifest(local); err != nil {
		t.Fatal(err)
	}
	manifest, err := config.LoadManifest(local)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(local, manifest, server.Options{NoPostgres: true})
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
	res, err := s.Lambda.Invoke(context.Background(), "mailer-sandbox", []byte(`{}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Loaded bool
		Status int
	}
	if err := json.Unmarshal(res.Payload, &got); err != nil || res.Failed() {
		t.Fatalf("%v %s %s %v", err, res.Payload, res.ErrorMessage, res.Logs)
	}
	if !got.Loaded || got.Status != 202 {
		t.Fatalf("the synth manifest's function: %+v, want the preload loaded and the mail accepted", got)
	}
	if n := len(s.Outbox.List("mail", 0)); n != 1 {
		t.Fatalf("%d mails caught", n)
	}
}

func TestHubSpotEditCommands(t *testing.T) {
	const deal = `{"id": "123", "type": "deals", "properties": {"dealname": "B"}}`
	links := `[{"type": "companies", "id": "2", "exists": true, "types": [{"typeId": 341, "default": true}, {"typeId": 5, "label": "Primary"}]}]`
	routes := map[string]string{
		"GET /_localaws/api/hubspot/objects":                        `[]`,
		"POST /_localaws/api/hubspot/objects":                       deal,
		"PATCH /_localaws/api/hubspot/objects/deals/123":            deal,
		"DELETE /_localaws/api/hubspot/objects/deals/123":           deal,
		"POST /_localaws/api/hubspot/associations":                  links,
		"POST /_localaws/api/hubspot/associations/remove":           `[]`,
		"GET /_localaws/api/hubspot/objects/deals/123/associations": links,
	}
	cases := []struct {
		name               string
		args               []string
		route, query, body string
	}{
		{"new with an id", []string{"new", "deals", "123", "dealname=A", "dealstage=quoted"},
			"POST /_localaws/api/hubspot/objects", "", `{"type": "deals", "id": "123", "properties": {"dealname": "A", "dealstage": "quoted"}}`},
		{"new without an id", []string{"new", "contacts", "email=a=b@example.test"},
			"POST /_localaws/api/hubspot/objects", "", `{"type": "contacts", "id": "", "properties": {"email": "a=b@example.test"}}`},
		{"set clears key=", []string{"set", "deals", "123", "dealname=B", "amount="},
			"PATCH /_localaws/api/hubspot/objects/deals/123", "", `{"properties": {"dealname": "B", "amount": ""}}`},
		{"archive", []string{"archive", "deals", "123"}, "DELETE /_localaws/api/hubspot/objects/deals/123", "", ""},
		{"associate with types", []string{"associate", "deals", "123", "companies", "2", "Primary", "289"},
			"POST /_localaws/api/hubspot/associations", "", `{"fromType": "deals", "fromId": "123", "toType": "companies", "toId": "2", "types": ["Primary", "289"]}`},
		{"unassociate the whole association", []string{"unassociate", "deals", "123", "companies", "2"},
			"POST /_localaws/api/hubspot/associations/remove", "", `{"fromType": "deals", "fromId": "123", "toType": "companies", "toId": "2", "types": []}`},
		{"ls searches", []string{"ls", "contacts", "jane"}, "GET /_localaws/api/hubspot/objects", "q=jane&type=contacts", ""},
		{"links", []string{"links", "deals", "123"}, "GET /_localaws/api/hubspot/objects/deals/123/associations", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeServer(t, routes)
			cl := &client{base: f.URL}
			if err := cl.hubspot(c.args); err != nil {
				t.Fatal(err)
			}
			if len(f.calls) != 1 || f.calls[0].route != c.route || f.calls[0].query != c.query {
				t.Fatalf("calls = %+v, want one %s?%s", f.calls, c.route, c.query)
			}
			if c.body != "" {
				var got, want any
				_ = json.Unmarshal([]byte(f.calls[0].body), &got)
				_ = json.Unmarshal([]byte(c.body), &want)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("body = %s, want %s", f.calls[0].body, c.body)
				}
			}
		})
	}

	t.Run("arguments that are not key=value send nothing", func(t *testing.T) {
		f := newFakeServer(t, routes)
		cl := &client{base: f.URL}
		for _, args := range [][]string{{"set", "deals", "123", "dealname"}, {"new", "deals", "123", "=x"}, {"associate", "deals", "123", "companies"}, {"archive", "deals"}} {
			if err := cl.hubspot(args); err == nil {
				t.Errorf("%q was accepted", args)
			}
		}
		if len(f.calls) != 0 {
			t.Fatalf("sent %+v", f.calls)
		}
	})

	t.Run("the server's refusal is the error", func(t *testing.T) {
		f := newFakeServer(t, map[string]string{})
		cl := &client{base: f.URL}
		if err := cl.hubspot([]string{"archive", "deals", "9"}); err == nil || err.Error() != "not found" {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestWebhookRunFillsTheFormsDefaults(t *testing.T) {
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /_localaws/api/events":
			_, _ = io.WriteString(w, `[{"provider":"stripe","target":"stripe-hook","actions":[{"name":"refund","fields":[
				{"name":"intent","value":"pi_1"},{"name":"amount"},{"name":"reason","value":"duplicate"}]}]}]`)
		case "POST /_localaws/api/events/send":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sent = append(sent, body)
			_, _ = io.WriteString(w, `{"summary":"stripe charge.refunded → 200","results":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := &client{base: srv.URL}

	if err := c.webhook([]string{"run", "stripe", "refund", "amount=500"}); err != nil {
		t.Fatal(err)
	}
	if err := c.webhook([]string{"run", "stripe", "refund", "amount"}); err == nil || !strings.Contains(err.Error(), "not field=value") {
		t.Fatalf("error %v", err)
	}

	if len(sent) != 1 {
		t.Fatalf("%d requests", len(sent))
	}
	want := map[string]any{"provider": "stripe", "action": "refund", "fields": map[string]any{"intent": "pi_1", "amount": "500", "reason": "duplicate"}}
	if !reflect.DeepEqual(sent[0], want) {
		t.Fatalf("sent %v", sent[0])
	}
}

func TestFragmentPayRefusesBadInputBeforeSending(t *testing.T) {
	f := newFakeServer(t, map[string]string{"POST /_localaws/api/fragment/payins": `{"external_id": "sandbox_inbound_wire_transfer_1", "unallocated_amount": "250000"}`})
	c := &client{base: f.URL}
	for _, args := range [][]string{
		{"pay", "flyer_sweep_usr1"},
		{"pay", "flyer_sweep_usr1", "-5"},
		{"pay", "flyer_sweep_usr1", "ten"},
		{"pay", "flyer_sweep_usr1", "10", "--colour", "red"},
		{"pay", "flyer_sweep_usr1", "10", "--tag", "brokerage_id"},
	} {
		if err := c.fragment(args); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if n := f.count("POST /_localaws/api/fragment/payins"); n != 0 {
		t.Fatalf("%d payments sent for invalid input", n)
	}
	if err := c.fragment([]string{"pay", "shared_flyer_sweep_9", "2500", "--tag", "brokerage_id=cmp1"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("POST /_localaws/api/fragment/payins"); n != 1 {
		t.Fatalf("%d payments sent, want 1", n)
	}
}

// Under Docker Compose the env files are masked and the variables arrive in
// the command's environment; envDefaults must not replace them.
func TestRunEnvKeepsWhatTheEnvironmentSets(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "app.env"), []byte("SLACK_API_KEY=\n"), 0o644)
	local := &config.Local{
		Port: 4566, AccountID: "000000000000", Region: "us-east-2", RepoRoot: dir, DataDir: t.TempDir(),
		AppEnvFile:  "app.env",
		EnvDefaults: map[string]string{"STRIPE_API_KEY": "sk_test_localaws", "SLACK_API_KEY": "xoxb-localaws"},
	}
	env, err := runEnv(local, []string{"STRIPE_API_KEY=sk_test_from_compose"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "STRIPE_API_KEY=sk_test_from_compose") || !slices.Contains(env, "SLACK_API_KEY=xoxb-localaws") {
		t.Fatalf("env %v", env)
	}
}
