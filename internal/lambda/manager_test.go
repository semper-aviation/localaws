package lambda

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// These tests run real Node processes against testdata/handlers.js.
func newTestManager(t *testing.T, specs ...Spec) *Manager {
	t.Helper()
	return newTestManagerWith(t, nil, specs...)
}

func newTestManagerWith(t *testing.T, configure func(*Options), specs ...Spec) *Manager {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)
	root, _ := filepath.Abs("testdata")
	opts := Options{
		Node:             node,
		DataDir:          t.TempDir(),
		Region:           "us-east-2",
		Account:          "000000000000",
		Environment:      "sandbox",
		AsyncRetryDelays: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
	}
	if configure != nil {
		configure(&opts)
	}
	m, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	markers := t.TempDir()
	for _, spec := range specs {
		spec.TaskRoot = root
		if spec.Timeout == 0 {
			spec.Timeout = 10 * time.Second
		}
		spec.Env = append(spec.Env, "PATH="+os.Getenv("PATH"), "HOME="+os.Getenv("HOME"), "AWS_REGION=us-east-2", "MARKER_DIR="+markers)
		m.Register(spec)
	}
	t.Cleanup(m.Shutdown)
	return m
}

func invoke(t *testing.T, m *Manager, name, payload string) *Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := m.Invoke(ctx, name, []byte(payload), "test")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestManager(t *testing.T) {
	t.Run("returns the handler's result and reuses the warm environment", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "echo-sandbox", Handler: "handlers.echo"})
		first := invoke(t, m, "echo-sandbox", `{"n":1}`)
		second := invoke(t, m, "echo", `{"n":2}`) // environment suffix is optional

		var out struct {
			Event           map[string]int `json:"event"`
			RequestID       string         `json:"requestId"`
			FunctionName    string         `json:"functionName"`
			HasTimeLeft     bool           `json:"hasTimeLeft"`
			WarmInvocations int            `json:"warmInvocations"`
			Region          string         `json:"region"`
		}
		if err := json.Unmarshal(second.Payload, &out); err != nil {
			t.Fatalf("%v: %s", err, second.Payload)
		}
		if first.Failed() || second.Failed() {
			t.Fatalf("unexpected failure: %s / %s", first.Payload, second.Payload)
		}
		if out.Event["n"] != 2 || out.FunctionName != "echo-sandbox" || !out.HasTimeLeft || out.Region != "us-east-2" {
			t.Fatalf("unexpected payload %s", second.Payload)
		}
		if out.RequestID != second.RequestID {
			t.Fatalf("context.awsRequestId %q != request id %q", out.RequestID, second.RequestID)
		}
		if out.WarmInvocations != 2 {
			t.Fatalf("second invocation ran in a new environment (count %d)", out.WarmInvocations)
		}
		if strings.Join(second.Logs, "\n") != `echo {"n":2}` {
			t.Fatalf("logs %q", second.Logs)
		}
	})

	t.Run("freezes an idle environment, so work left running waits for the next event", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "worker", Handler: "handlers.leaveWorkRunning"})
		marker := filepath.Join(markerDir(t, m, "worker"), "frozen")
		if res := invoke(t, m, "worker", `{"key":"frozen","schedule":true}`); string(res.Payload) != "false" {
			t.Fatalf("first event: %s", res.Payload)
		}
		time.Sleep(600 * time.Millisecond)
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("the left-running write happened while the environment was idle")
		}
		if res := invoke(t, m, "worker", `{"key":"frozen"}`); string(res.Payload) != "true" {
			t.Fatalf("the write did not run once the next event thawed the environment: %s", res.Payload)
		}
	})

	t.Run("with NoFreeze, work left running finishes while idle", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.NoFreeze = true }, Spec{Name: "worker", Handler: "handlers.leaveWorkRunning"})
		marker := filepath.Join(markerDir(t, m, "worker"), "running")
		invoke(t, m, "worker", `{"key":"running","schedule":true}`)
		time.Sleep(600 * time.Millisecond)
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("the left-running write never happened")
		}
	})

	t.Run("supports callback-style handlers", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "cb", Handler: "handlers.callback"})
		res := invoke(t, m, "cb", `{}`)
		if string(res.Payload) != `{"style":"callback"}` {
			t.Fatalf("payload %s", res.Payload)
		}
	})

	t.Run("reports a thrown error with its type and message", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "throws", Handler: "handlers.throws"})
		res := invoke(t, m, "throws", `{}`)
		if res.FunctionError != "Unhandled" || res.ErrorType != "TypeError" || res.ErrorMessage != "boom" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("times out a slow handler and recovers for the next event", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "slow", Handler: "handlers.slow", Timeout: 300 * time.Millisecond})
		for i := 0; i < 2; i++ {
			res := invoke(t, m, "slow", `{}`)
			if res.ErrorType != "Sandbox.Timedout" || !strings.Contains(res.ErrorMessage, "Task timed out after 0.30 seconds") {
				t.Fatalf("attempt %d: %+v", i, res)
			}
		}
	})

	t.Run("reports a process that exits mid-invocation and recovers", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "crash", Handler: "handlers.crash"})
		for i := 0; i < 2; i++ {
			if res := invoke(t, m, "crash", `{}`); res.ErrorType != "Runtime.ExitError" {
				t.Fatalf("attempt %d: %+v", i, res)
			}
		}
	})

	t.Run("fails each event with the init error when the module throws on load", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "badinit", Handler: "badinit.handler"})
		for i := 0; i < 2; i++ {
			res := invoke(t, m, "badinit", `{}`)
			if res.ErrorType != "Error" || res.ErrorMessage != "cannot load config" {
				t.Fatalf("attempt %d: %+v", i, res)
			}
		}
	})

	t.Run("fails an async handler whose promise can never settle with Runtime.NodejsExit, and recovers", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "stuck", Handler: "handlers.neverSettles"})
		for i := 0; i < 2; i++ {
			if res := invoke(t, m, "stuck", `{}`); res.ErrorType != "Runtime.NodejsExit" {
				t.Fatalf("attempt %d: %+v", i, res)
			}
		}
	})

	t.Run("sets Lambda's runtime variables, with a new trace id for each invocation", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "env", Handler: "handlers.runtimeEnv"})
		var first, second struct {
			ExecutionEnv       string `json:"executionEnv"`
			InitializationType string `json:"initializationType"`
			RuntimeDir         string `json:"runtimeDir"`
			TraceID            string `json:"traceId"`
		}
		_ = json.Unmarshal(invoke(t, m, "env", `{}`).Payload, &first)
		_ = json.Unmarshal(invoke(t, m, "env", `{}`).Payload, &second)
		if !regexp.MustCompile(`^AWS_Lambda_nodejs\d+\.x$`).MatchString(first.ExecutionEnv) {
			t.Errorf("AWS_EXECUTION_ENV = %q", first.ExecutionEnv)
		}
		if first.InitializationType != "on-demand" || first.RuntimeDir != filepath.Join(m.opts.DataDir, "runtime") {
			t.Errorf("AWS_LAMBDA_INITIALIZATION_TYPE = %q, LAMBDA_RUNTIME_DIR = %q", first.InitializationType, first.RuntimeDir)
		}
		if !strings.HasPrefix(first.TraceID, "Root=1-") || first.TraceID == second.TraceID {
			t.Errorf("_X_AMZN_TRACE_ID %q then %q", first.TraceID, second.TraceID)
		}
	})

	t.Run("gives a function that sets neither Lambda's default timeout and memory", func(t *testing.T) {
		m, err := NewManager(Options{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)
		m.Register(Spec{Name: "bare", Handler: "handlers.echo"})
		if spec, _ := m.Spec("bare"); spec.Timeout != 3*time.Second || spec.MemoryMB != 128 {
			t.Fatalf("timeout %s, memory %d", spec.Timeout, spec.MemoryMB)
		}
	})

	t.Run("reports a missing export as Runtime.HandlerNotFound", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "missing", Handler: "handlers.nope"})
		if res := invoke(t, m, "missing", `{}`); res.ErrorType != "Runtime.HandlerNotFound" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("retries a failed async event, as Lambda does", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "flaky", Handler: "handlers.failOnce"})
		done := make(chan *Result, 1)
		if err := m.InvokeAsync("flaky", []byte(`{"key":"a"}`), "test", func(r *Result) { done <- r }); err != nil {
			t.Fatal(err)
		}
		select {
		case res := <-done:
			if res.Failed() || string(res.Payload) != `"second attempt ok"` {
				t.Fatalf("got %+v", res)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("async invocation never finished")
		}
		records := m.History.List("flaky", 0, false)
		if len(records) != 2 || records[1].Status != "error" || records[0].Status != "ok" {
			t.Fatalf("history %+v", records)
		}
	})

	t.Run("starts a fresh environment after the code changes", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "echo", Handler: "handlers.echo"})
		invoke(t, m, "echo", `{}`)
		m.CodeChanged()
		res := invoke(t, m, "echo", `{}`)
		var out struct {
			WarmInvocations int `json:"warmInvocations"`
		}
		_ = json.Unmarshal(res.Payload, &out)
		if out.WarmInvocations != 1 {
			t.Fatalf("expected a cold start after CodeChanged, got count %d", out.WarmInvocations)
		}
	})
}

func TestInvokeAPI(t *testing.T) {
	m := newTestManager(t, Spec{Name: "echo-sandbox", Handler: "handlers.echo"})
	api := &API{Manager: m}
	post := func(invocationType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/2015-03-31/functions/echo-sandbox/invocations", strings.NewReader(body))
		req.Header.Set("X-Amz-Invocation-Type", invocationType)
		rec := httptest.NewRecorder()
		api.ServeInvoke(rec, req)
		return rec
	}
	overOneMB := `"` + strings.Repeat("x", MaxAsyncPayloadBytes) + `"`

	cases := []struct {
		name, invocationType, body, wantType string
		wantStatus                           int
	}{
		{"an Event payload over 1 MB", "Event", overOneMB, "RequestTooLargeException", http.StatusRequestEntityTooLarge},
		{"the same payload invoked synchronously", "RequestResponse", overOneMB, "", http.StatusOK},
		{"a synchronous payload over 6 MB", "RequestResponse", `"` + strings.Repeat("x", MaxSyncPayloadBytes) + `"`, "RequestTooLargeException", http.StatusRequestEntityTooLarge},
		{"a payload that isn't JSON", "RequestResponse", `{"a":`, "InvalidRequestContentException", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := post(c.invocationType, c.body)
			if rec.Code != c.wantStatus || rec.Header().Get("x-amzn-ErrorType") != c.wantType {
				t.Fatalf("got %d %q: %.200s", rec.Code, rec.Header().Get("x-amzn-ErrorType"), rec.Body.String())
			}
		})
	}
}

func TestFunctionURL(t *testing.T) {
	m := newTestManager(t, Spec{Name: "hook-sandbox", Handler: "handlers.echo", FunctionURL: true}, Spec{Name: "private", Handler: "handlers.echo"})
	api := &API{Manager: m}

	t.Run("passes a JSON body through as text", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/lambda-url/hook/events?x=1&x=2", strings.NewReader(`{"a":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", "a=1; b=2")
		rec := httptest.NewRecorder()
		api.ServeFunctionURL(rec, req)
		var out struct {
			Event struct {
				RawPath               string            `json:"rawPath"`
				RawQueryString        string            `json:"rawQueryString"`
				Body                  string            `json:"body"`
				IsBase64Encoded       bool              `json:"isBase64Encoded"`
				Cookies               []string          `json:"cookies"`
				QueryStringParameters map[string]string `json:"queryStringParameters"`
				Headers               map[string]string `json:"headers"`
				RequestContext        map[string]any    `json:"requestContext"`
			} `json:"event"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		e := out.Event
		if rec.Code != 200 || e.RawPath != "/events" || e.RawQueryString != "x=1&x=2" || e.Body != `{"a":1}` || e.IsBase64Encoded {
			t.Fatalf("event %+v", e)
		}
		if e.QueryStringParameters["x"] != "1,2" || len(e.Cookies) != 2 || e.Headers["cookie"] != "" {
			t.Fatalf("event %+v", e)
		}
		for _, key := range []string{"authentication", "authorizer"} {
			if v, ok := e.RequestContext[key]; !ok || v != nil {
				t.Errorf("requestContext.%s should be null for auth type NONE, got %v (present %v)", key, v, ok)
			}
		}
	})

	t.Run("base64-encodes a form post", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/lambda-url/hook-sandbox/", strings.NewReader("MessageStatus=delivered"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		api.ServeFunctionURL(rec, req)
		if !strings.Contains(rec.Body.String(), `"body":"TWVzc2FnZVN0YXR1cz1kZWxpdmVyZWQ="`) || !strings.Contains(rec.Body.String(), `"isBase64Encoded":true`) {
			t.Fatalf("body %s", rec.Body.String())
		}
	})

	t.Run("404s a function without a function URL", func(t *testing.T) {
		rec := httptest.NewRecorder()
		api.ServeFunctionURL(rec, httptest.NewRequest(http.MethodGet, "/lambda-url/private/", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status %d", rec.Code)
		}
	})
}

func TestWriteURLResponse(t *testing.T) {
	cases := []struct {
		name, payload, wantBody, wantType string
		wantStatus                        int
	}{
		{"structured response", `{"statusCode":201,"headers":{"content-type":"text/plain"},"body":"made"}`, "made", "text/plain", 201},
		{"base64 body", `{"statusCode":200,"body":"aGk=","isBase64Encoded":true}`, "hi", "application/json", 200},
		{"plain object is returned as JSON", `{"ok":true}`, `{"ok":true}`, "application/json", 200},
		{"null result", `null`, `null`, "application/json", 200},
		{"a status code outside 100-599", `{"statusCode":700,"body":"x"}`, `{"Message":"Internal Server Error"}`, "application/json", 502},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeURLResponse(rec, []byte(c.payload))
			if rec.Code != c.wantStatus || rec.Body.String() != c.wantBody || rec.Header().Get("Content-Type") != c.wantType {
				t.Fatalf("got %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
			}
		})
	}
}

func TestHistoryPersistence(t *testing.T) {
	h := NewHistory(10)
	done := newInvocation("fn", []byte(`{"a":1}`), "test")
	done.appendLog("hello")
	done.finish(&Result{Payload: []byte(`"ok"`)})
	running := newInvocation("fn", nil, "test")
	h.add(done)
	h.add(running)
	raw, _ := json.Marshal(h.Snapshot())

	restored := NewHistory(10)
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	records := restored.List("", 0, true)
	if len(records) != 1 || records[0].ID != done.id || records[0].Status != "ok" || records[0].Logs[0] != "hello" {
		t.Fatalf("only the finished invocation should be saved: %+v", records)
	}
	if got, ok := restored.Get(done.id[:8]); !ok || got.Response != `"ok"` {
		t.Fatalf("lookup by prefix: %+v %v", got, ok)
	}
}

// markerDir is the MARKER_DIR a test function's environment was given.
func markerDir(t *testing.T, m *Manager, name string) string {
	t.Helper()
	dir, ok := m.EnvValue(name, "MARKER_DIR")
	if !ok {
		t.Fatal("no MARKER_DIR")
	}
	return dir
}
