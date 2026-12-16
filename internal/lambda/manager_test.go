package lambda

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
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

	t.Run("reports a thrown error in Lambda's shape: errorType, errorMessage, trace", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "throws", Handler: "handlers.throws"})
		res := invoke(t, m, "throws", `{}`)
		if res.FunctionError != "Unhandled" || res.ErrorType != "TypeError" || res.ErrorMessage != "boom" {
			t.Fatalf("got %+v", res)
		}
		var payload struct {
			Trace []string `json:"trace"`
		}
		if err := json.Unmarshal(res.Payload, &payload); err != nil || len(payload.Trace) < 2 || payload.Trace[0] != "TypeError: boom" {
			t.Fatalf("trace missing or not the stack's lines: %s", res.Payload)
		}
	})

	t.Run("reports a thrown cyclic object without crashing the runtime", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "cyclic", Handler: "handlers.throwsCyclic"})
		if res := invoke(t, m, "cyclic", `{}`); res.ErrorType != "object" || res.ErrorMessage != "[object Object]" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("keeps reading output after a line longer than the log buffer", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "loud", Handler: "handlers.hugeLogLine"})
		// Unread, the rest of the 9 MB line would fill the pipe and block
		// the handler's console.log until it timed out.
		if res := invoke(t, m, "loud", `{}`); res.Failed() || string(res.Payload) != `"ok"` {
			t.Fatalf("got %s %s", res.ErrorType, res.ErrorMessage)
		}
		if res := invoke(t, m, "loud", `{"quiet":true}`); strings.Join(res.Logs, "\n") != "after" {
			t.Fatalf("logs after the long line: %q", res.Logs)
		}
	})

	t.Run("fails an event with Sandbox.Timedout when INIT never finishes, and tries again for the next", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.InitTimeout = 200 * time.Millisecond }, Spec{Name: "hang", Handler: "hanginit.handler", Timeout: 300 * time.Millisecond})
		for i := 0; i < 2; i++ {
			started := time.Now()
			res := invoke(t, m, "hang", `{}`)
			if res.ErrorType != "Sandbox.Timedout" || !strings.Contains(res.ErrorMessage, "Task timed out after 0.30 seconds") {
				t.Fatalf("attempt %d: %+v", i, res)
			}
			if waited := time.Since(started); waited < 500*time.Millisecond {
				t.Fatalf("attempt %d failed after %s, before INIT (200ms) and the invocation's timeout (300ms) ran out", i, waited)
			}
		}
	})

	t.Run("restarts an environment stuck in INIT when the code changes", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.InitTimeout = time.Minute }, Spec{Name: "hang", Handler: "hanginit.handler"})
		done := make(chan *Result, 1)
		if err := m.InvokeAsync("hang", []byte(`{}`), "test", func(r *Result) { done <- r }); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond) // the environment is loading, stuck
		if err := os.WriteFile(filepath.Join(markerDir(t, m, "hang"), "ready"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		m.CodeChanged()
		select {
		case res := <-done:
			if res.Failed() || string(res.Payload) != `"loaded"` {
				t.Fatalf("got %+v", res)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the stuck environment was not replaced")
		}
	})

	t.Run("loads an ES module with top-level await", func(t *testing.T) {
		for _, handler := range []string{"esm/tla.handler", "tla.handler"} {
			m := newTestManager(t, Spec{Name: "tla", Handler: handler})
			if res := invoke(t, m, "tla", `{}`); res.Failed() || string(res.Payload) != "42" {
				t.Fatalf("%s: %s %s", handler, res.ErrorType, res.Payload)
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

	// nodejs22.x (Runtime.js, CallbackContext.js): a plain function answers
	// through callback/context, or with null once the event loop is empty.
	callbackModel := []struct{ name, handler, want string }{
		{"ignores a plain function's return value, answering null", "handlers.syncReturn", `null`},
		{"answers with context.succeed called from a timer", "handlers.succeedLater", `{"later":true}`},
		{"answers null for a plain function whose promise never settles", "handlers.plainNeverSettles", `null`},
		{"still answers with an async handler's result", "handlers.countRecords", `0`},
	}
	for _, c := range callbackModel {
		t.Run(c.name, func(t *testing.T) {
			m := newTestManager(t, Spec{Name: "fn", Handler: c.handler, Env: []string{"LOCALAWS_LAMBDA_RUNTIME=nodejs22.x"}})
			if res := invoke(t, m, "fn", `{"Records":[]}`); res.Failed() || string(res.Payload) != c.want {
				t.Fatalf("got %s %s, want %s", res.ErrorType, res.Payload, c.want)
			}
		})
	}

	t.Run("a callback answer waits for the event loop to empty unless told not to", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "cb", Handler: "handlers.callbackBeforeWork"})
		dir := markerDir(t, m, "cb")
		for _, c := range []struct {
			key       string
			wait      bool
			wantWrote bool
		}{{"waited", true, true}, {"early", false, false}} {
			res := invoke(t, m, "cb", fmt.Sprintf(`{"key":%q,"wait":%v}`, c.key, c.wait))
			_, err := os.Stat(filepath.Join(dir, c.key))
			if string(res.Payload) != `"answered"` || (err == nil) != c.wantWrote {
				t.Fatalf("callbackWaitsForEmptyEventLoop=%v: payload %s, write done before the answer: %v", c.wait, res.Payload, err == nil)
			}
		}
	})

	t.Run("follows nodejs24.x: the handler's return value is its answer and callbacks are refused", func(t *testing.T) {
		cases := []struct{ name, handler, wantType, wantPayload string }{
			{"plain function", "handlers.syncReturn", "", `{"ignored":true}`},
			{"callback handler", "handlers.callback", "Runtime.CallbackHandlerDeprecated", ""},
			{"promise that never settles", "handlers.neverSettles", "Runtime.ExitError", ""},
		}
		for _, c := range cases {
			m := newTestManager(t, Spec{Name: "fn", Handler: c.handler, Env: []string{"LOCALAWS_LAMBDA_RUNTIME=nodejs24.x"}})
			res := invoke(t, m, "fn", `{}`)
			if res.ErrorType != c.wantType || (c.wantPayload != "" && string(res.Payload) != c.wantPayload) {
				t.Fatalf("%s: got %s %s", c.name, res.ErrorType, res.Payload)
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
		if records[0].ID != records[1].ID {
			t.Fatalf("the retry got request ID %s, the first attempt %s; Lambda keeps one", records[0].ID, records[1].ID)
		}
	})

	t.Run("settles every async event when it shuts down", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.AsyncRetryDelays = []time.Duration{time.Hour} },
			Spec{Name: "hang", Handler: "hanginit.handler"}, Spec{Name: "throws", Handler: "handlers.throws"})
		done := make(chan *Result, 3)
		onDone := func(r *Result) { done <- r }
		_ = m.InvokeAsync("hang", []byte(`{}`), "test", onDone)   // queued behind an INIT that never ends
		_ = m.InvokeAsync("throws", []byte(`{}`), "test", onDone) // fails, then waits an hour to retry
		deadline := time.Now().Add(10 * time.Second)
		for len(m.History.List("throws", 0, false)) == 0 || m.History.List("throws", 0, false)[0].Status != "error" {
			if time.Now().After(deadline) {
				t.Fatal("the first attempt never failed")
			}
			time.Sleep(20 * time.Millisecond)
		}
		m.Shutdown()
		_ = m.InvokeAsync("throws", []byte(`{}`), "test", onDone) // after shutdown
		got := map[string]int{}
		for i := 0; i < 3; i++ {
			select {
			case res := <-done:
				got[res.ErrorType]++
			case <-time.After(10 * time.Second):
				t.Fatalf("only %d of 3 async events settled: %v", i, got)
			}
		}
		if got["Localaws.Shutdown"] != 2 || got["TypeError"] != 1 {
			t.Fatalf("results %v", got)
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

	t.Run("answers with the invocation's request ID", func(t *testing.T) {
		for _, invocationType := range []string{"RequestResponse", "Event"} {
			rec := post(invocationType, `{}`)
			id := rec.Header().Get("x-amzn-RequestId")
			deadline := time.Now().Add(5 * time.Second) // an Event is recorded once its goroutine runs
			for _, ok := m.History.Get(id); !ok || len(id) != 36; _, ok = m.History.Get(id) {
				if time.Now().After(deadline) {
					t.Fatalf("%s: x-amzn-RequestId %q is not an invocation's ID", invocationType, id)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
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
		// The response names the invocation, so a webhook sender can link it.
		if id := rec.Header().Get("x-amzn-RequestId"); id == "" {
			t.Error("no x-amzn-RequestId on the response")
		} else if _, ok := m.History.Get(id); !ok {
			t.Errorf("x-amzn-RequestId %q is not an invocation's ID", id)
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

func TestHistoryPayload(t *testing.T) {
	big := []byte(`"` + strings.Repeat("x", maxRecordedBytes+10) + `"`)
	h := NewHistory(10)
	small := newInvocation("fn", []byte(`{"a":1}`), "test")
	large := newInvocation("fn", big, "test")
	for _, inv := range []*invocation{small, large} {
		inv.finish(&Result{Payload: []byte(`null`)})
		h.add(inv)
	}
	raw, _ := json.Marshal(h.Snapshot())
	restored := NewHistory(10)
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		history *History
		id      string
		want    []byte
		wantErr error
	}{
		{"a live invocation over 64 KiB replays in full", h, large.id, big, nil},
		{"a restored small invocation replays", restored, small.id, []byte(`{"a":1}`), nil},
		{"a restored invocation over 64 KiB is refused, not clipped", restored, large.id, nil, ErrRequestNotKept},
		{"an unknown invocation", h, "00000000-0000", nil, ErrInvocationNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.history.Payload(c.id)
			if err != c.wantErr || string(got) != string(c.want) {
				t.Fatalf("got %d bytes, %v", len(got), err)
			}
		})
	}
}

func TestReadLine(t *testing.T) {
	long := strings.Repeat("x", 100)
	cases := []struct {
		name, input string
		want        []string
	}{
		{"lines", "a\nb\n", []string{"a", "b"}},
		{"a CRLF line and a last line without a newline", "a\r\nb", []string{"a", "b"}},
		{"a line over the limit keeps its start and says how long it was", long + "\nafter\n", []string{strings.Repeat("x", 40) + "… (100 bytes)", "after"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A buffer smaller than the line, as with a multi-megabyte line.
			r := bufio.NewReaderSize(strings.NewReader(c.input), 16)
			var got []string
			for {
				line, err := readLine(r, 40)
				if err != nil {
					break
				}
				got = append(got, line)
			}
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestInitTimeout(t *testing.T) {
	cases := []struct {
		name     string
		nodeArgs []string
		env      []string
		want     time.Duration
	}{
		{"Lambda's 10s INIT plus the function timeout", nil, nil, 13 * time.Second},
		{"none with --inspect-brk", []string{"--inspect-brk"}, nil, 0},
		{"none with --inspect in NODE_OPTIONS", nil, []string{"NODE_OPTIONS=--enable-source-maps --inspect=0.0.0.0:9229"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &function{m: &Manager{opts: Options{NodeArgs: c.nodeArgs}}, spec: Spec{Timeout: 3 * time.Second, Env: c.env}}
			if got := f.initTimeout(); got != c.want {
				t.Fatalf("got %s", got)
			}
		})
	}
}

// A /next request can reach the worker after wait() has seen its process exit.
func TestNextAfterExit(t *testing.T) {
	newFunction := func(t *testing.T) (*function, *worker) {
		m, err := NewManager(Options{DataDir: t.TempDir(), NoFreeze: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)
		m.Register(Spec{Name: "fn", Handler: "handlers.echo"})
		f := m.functions["fn"]
		w := &worker{fn: f, id: 1, recycle: make(chan struct{}), exited: make(chan struct{})}
		f.mu.Lock()
		f.workers[w] = struct{}{} // at Concurrency, so a requeue starts nothing
		f.mu.Unlock()
		return f, w
	}
	next := func(w *worker) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		w.handleNext(rec, httptest.NewRequest(http.MethodGet, "/2018-06-01/runtime/invocation/next", nil))
		return rec
	}

	t.Run("arriving after the exit, it takes no event and leaves the start count alone", func(t *testing.T) {
		f, w := newFunction(t)
		f.mu.Lock()
		f.starting = 1
		f.mu.Unlock()
		w.gone = true
		close(w.exited)
		f.queue <- newInvocation("fn", nil, "test")
		rec := next(w)
		f.mu.Lock()
		starting := f.starting
		f.mu.Unlock()
		if rec.Code != http.StatusGone || len(f.queue) != 1 || starting != 1 {
			t.Fatalf("status %d, queued %d, starting %d", rec.Code, len(f.queue), starting)
		}
	})

	t.Run("waiting when the process exits, it puts back the event it takes", func(t *testing.T) {
		f, w := newFunction(t)
		w.ready = true
		returned := make(chan struct{})
		go func() { next(w); close(returned) }()
		for f.idle.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		w.mu.Lock()
		w.gone = true // wait() has run; exited is left open so the select takes the event
		w.mu.Unlock()
		inv := newInvocation("fn", nil, "test")
		f.queue <- inv
		<-returned
		if len(f.queue) != 1 || w.current != nil || !inv.record(false).Started.IsZero() {
			t.Fatalf("queued %d, current %v, the event was started", len(f.queue), w.current)
		}
	})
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

// An idle environment's long poll for the next event has no time limit
// (fetch's 300 s headersTimeout used to end it). Takes over five minutes.
func TestIdleLongPoll(t *testing.T) {
	if os.Getenv("LOCALAWS_LONG_TESTS") == "" {
		t.Skip("set LOCALAWS_LONG_TESTS=1 to run (over five minutes)")
	}
	m := newTestManagerWith(t, func(o *Options) { o.NoFreeze = true }, Spec{Name: "echo", Handler: "handlers.echo"})
	invoke(t, m, "echo", `{}`)
	time.Sleep(310 * time.Second)
	var out struct {
		WarmInvocations int `json:"warmInvocations"`
	}
	res := invoke(t, m, "echo", `{}`)
	if err := json.Unmarshal(res.Payload, &out); err != nil || out.WarmInvocations != 2 {
		t.Fatalf("the idle environment did not survive: %s %s", res.ErrorType, res.Payload)
	}
}

func TestIdleTimeout(t *testing.T) {
	warm := func(t *testing.T, res *Result) int {
		t.Helper()
		var out struct {
			WarmInvocations int `json:"warmInvocations"`
		}
		if err := json.Unmarshal(res.Payload, &out); err != nil {
			t.Fatalf("%s %s", res.ErrorType, res.Payload)
		}
		return out.WarmInvocations
	}
	workers := func(m *Manager, name string) int {
		m.mu.Lock()
		f := m.functions[name]
		m.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.workers)
	}
	waitFor := func(t *testing.T, what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timed out waiting: %s", what)
	}

	t.Run("recycles an environment that waited longer than the timeout, and the next event cold-starts", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.IdleTimeout = 300 * time.Millisecond }, Spec{Name: "echo", Handler: "handlers.echo"})
		if got := warm(t, invoke(t, m, "echo", `{}`)); got != 1 {
			t.Fatalf("first invocation warm count %d", got)
		}
		if got := warm(t, invoke(t, m, "echo", `{}`)); got != 2 {
			t.Fatalf("an event within the timeout should reuse the environment, got count %d", got)
		}
		waitFor(t, "the idle environment to exit", func() bool { return workers(m, "echo") == 0 })
		if got := warm(t, invoke(t, m, "echo", `{}`)); got != 1 {
			t.Fatalf("expected a cold start after the idle timeout, got count %d", got)
		}
	})

	t.Run("never recycles an environment that is running an invocation", func(t *testing.T) {
		m := newTestManagerWith(t, func(o *Options) { o.IdleTimeout = 100 * time.Millisecond }, Spec{Name: "slow", Handler: "handlers.slow"})
		res := invoke(t, m, "slow", `{}`) // 5 seconds, far past the timeout
		if res.Failed() {
			t.Fatalf("the invocation failed: %s %s", res.ErrorType, res.ErrorMessage)
		}
	})

	t.Run("zero keeps warm environments", func(t *testing.T) {
		m := newTestManager(t, Spec{Name: "echo", Handler: "handlers.echo"})
		invoke(t, m, "echo", `{}`)
		time.Sleep(600 * time.Millisecond)
		if got := warm(t, invoke(t, m, "echo", `{}`)); got != 2 {
			t.Fatalf("expected the warm environment to be reused, got count %d", got)
		}
	})
}
