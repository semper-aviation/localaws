package scenarios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/lambda"
)

func decodeSet(t *testing.T, raw string) (Set, error) {
	t.Helper()
	var set Set
	if err := decodeStrict([]byte(raw), &set); err != nil {
		return nil, err
	}
	return set, set.Validate()
}

func mustSet(t *testing.T, raw string) Set {
	t.Helper()
	set, err := decodeSet(t, raw)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestConfigKeepsTheWrittenOrder(t *testing.T) {
	set := mustSet(t, `{
	  "zeta": {"params": {"b": {}, "a": {"default": 5}, "c": {"choices": ["x", {"value": true, "label": "yes"}]}}, "steps": [{"wait": 1}]},
	  "alpha": {"steps": [{"wait": {"seconds": 0.5}}]}
	}`)
	if set[0].Name != "zeta" || set[1].Name != "alpha" {
		t.Fatalf("scenarios in order %s, %s", set[0].Name, set[1].Name)
	}
	var names []string
	for _, p := range set[0].Params {
		names = append(names, p.Name)
	}
	if strings.Join(names, ",") != "b,a,c" {
		t.Fatalf("params in order %v", names)
	}
	if set[0].Params[1].Default != "5" {
		t.Errorf("a number default = %q, want \"5\"", set[0].Params[1].Default)
	}
	if got := set[0].Params[2].Choices; !reflect.DeepEqual(got, []Choice{{Value: "x"}, {Value: "true", Label: "yes"}}) {
		t.Errorf("choices = %+v", got)
	}
	if set[1].Steps[0].Wait.Seconds != 0.5 {
		t.Errorf("wait = %+v", set[1].Steps[0].Wait)
	}
}

func TestConfigValidation(t *testing.T) {
	cases := []struct{ name, config, want string }{
		{"no steps", `{"a": {"steps": []}}`, "needs at least one step"},
		{"two kinds in a step", `{"a": {"steps": [{"sql": "SELECT 1", "invoke": "fn"}]}}`, "exactly one of"},
		{"no kind", `{"a": {"steps": [{"title": "nothing"}]}}`, "exactly one of"},
		{"a field of another kind", `{"a": {"steps": [{"sql": "SELECT 1", "payload": {}}]}}`, "payload does not apply to a sql step"},
		{"an unknown field", `{"a": {"steps": [{"sql": "SELECT 1", "rollback": true}]}}`, `unknown field "rollback"`},
		{"an unknown param field", `{"a": {"params": {"p": {"lable": "x"}}, "steps": [{"wait": 1}]}}`, `unknown field "lable"`},
		{"an unknown parameter in SQL", `{"a": {"steps": [{"sql": "SELECT :missing"}]}}`, `:missing: the scenario has no parameter "missing"`},
		{"an unknown parameter in a template", `{"a": {"steps": [{"invoke": "fn", "payload": {"x": "{{params.nope}}"}}]}}`, `no parameter "nope"`},
		{"a later step", `{"a": {"steps": [{"invoke": "fn", "payload": {"x": "{{steps.1.requestId}}"}}, {"wait": 1}]}}`, "only use the steps before it"},
		{"an unknown step id", `{"a": {"steps": [{"wait": 1}, {"sqs": "q", "body": "{{steps.first.x}}"}]}}`, `no earlier step has the id "first"`},
		{"a duplicate step id", `{"a": {"steps": [{"id": "x", "wait": 1}, {"id": "x", "wait": 1}]}}`, "used by an earlier step"},
		{"a $1 placeholder", `{"a": {"steps": [{"sql": "UPDATE t SET a = $1"}]}}`, "not $1 placeholders"},
		{"an unterminated literal", `{"a": {"steps": [{"sql": "SELECT 'abc"}]}}`, "unterminated string literal"},
		{"a malformed template", `{"a": {"steps": [{"sqs": "q", "body": "{{params}}"}]}}`, "a template is params.<name>"},
		{"an unknown filter", `{"a": {"params": {"n": {}}, "steps": [{"sqs": "q", "body": {"n": "{{params.n | upper}}"}}]}}`, "unknown filter"},
		{"a remote http URL", `{"a": {"steps": [{"http": "POST", "url": "https://api.example.com/hook"}]}}`, "not this machine"},
		{"an http step without a method", `{"a": {"steps": [{"http": "POST it", "url": "/x"}]}}`, "http is the method"},
		{"a wait with seconds and until", `{"a": {"steps": [{"wait": {"seconds": 1, "until": "SELECT true"}}]}}`, "wait is a number of seconds"},
		{"a wait with neither", `{"a": {"steps": [{"wait": {}}]}}`, "wait is a number of seconds"},
		{"an sqs step without a body", `{"a": {"steps": [{"sqs": "q"}]}}`, "needs a body"},
		{"a webhook without a provider", `{"a": {"steps": [{"webhook": {"event": "x"}}]}}`, "needs a provider"},
		{"a default its choices lack", `{"a": {"params": {"s": {"default": "z", "choices": ["x", "y"]}}, "steps": [{"wait": 1}]}}`, `the default "z" is not one of its choices`},
		{"a choices query with a parameter", `{"a": {"params": {"s": {"query": "SELECT id FROM t WHERE x = :s"}}, "steps": [{"wait": 1}]}}`, "cannot use parameters"},
		{"a reserved name", `{"runs": {"steps": [{"wait": 1}]}}`, "not \"runs\""},
		{"a bad parameter name", `{"a": {"params": {"1x": {}}, "steps": [{"wait": 1}]}}`, "a parameter's name"},
		{"a scenario twice", `{"a": {"steps": [{"wait": 1}]}, "a": {"steps": [{"wait": 1}]}}`, "defined twice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decodeSet(t, c.config)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}

	t.Run("a valid scenario of every kind", func(t *testing.T) {
		mustSet(t, `{"settle": {
		  "params": {"transferId": {"required": true, "query": "SELECT transfer_id FROM payments"}, "status": {"default": "settled", "choices": ["posted", "settled"]}},
		  "steps": [
		    {"id": "update", "sql": ["UPDATE payments SET status = :status WHERE transfer_id = :transferId RETURNING id", "SELECT 1"]},
		    {"invoke": "notify", "payload": {"id": "{{steps.update.rows.0.id | number}}"}, "async": true},
		    {"sqs": "jobs.fifo", "body": {"id": "{{steps.0.rows.0.id}}"}, "groupId": "g"},
		    {"webhook": {"provider": "stripe", "event": "payment_intent.succeeded", "ref": "{{params.transferId}}"}},
		    {"http": "post", "url": "http://localhost:3000/hooks/{{params.transferId}}", "headers": {"X-Id": "{{params.status}}"}, "body": "raw"},
		    {"wait": {"until": "SELECT status = :status FROM payments WHERE transfer_id = :transferId", "timeoutSeconds": 5}}
		  ]}}`)
	})
}

// testScope has two parameters and one finished step.
func testScope() *scope {
	return &scope{
		params: map[string]string{"id": "42", "name": `Robert'); DROP TABLE students;--`, "amount": "125.50"},
		steps: []stepValue{{done: true, output: map[string]any{
			"rows":  []any{map[string]any{"id": json.Number("7"), "meta": map[string]any{"a": true}, "note": nil}},
			"count": json.Number("1"),
		}}},
		ids: map[string]int{"first": 0},
	}
}

func TestJSONTemplatesKeepValuesValues(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"a whole-string template keeps the value's type", `{"id": "{{steps.0.rows.0.id}}", "meta": "{{steps.first.rows.0.meta}}"}`, `{"id":7,"meta":{"a":true}}`},
		{"a parameter is a string", `{"id": "{{params.id}}"}`, `{"id":"42"}`},
		{"| number makes a number", `{"amount": "{{params.amount | number}}"}`, `{"amount":125.50}`},
		{"| string makes a string", `{"id": "{{steps.0.rows.0.id | string}}"}`, `{"id":"7"}`},
		{"a null stays null", `{"note": "{{steps.0.rows.0.note}}"}`, `{"note":null}`},
		{"text around a template is text", `{"msg": "payment {{params.id}} is {{steps.0.count}}"}`, `{"msg":"payment 42 is 1"}`},
		{"quotes in a value stay inside the string", `{"name": "{{params.name}}", "x": "a {{params.name}}"}`,
			`{"name":"Robert'); DROP TABLE students;--","x":"a Robert'); DROP TABLE students;--"}`},
		{"nested values", `{"list": ["{{params.id}}", {"deep": "{{steps.0.rows.0.id}}"}]}`, `{"list":["42",{"deep":7}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := testScope().expandJSON(json.RawMessage(c.in))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}

	t.Run("a value that looks like JSON cannot add a field", func(t *testing.T) {
		sc := testScope()
		sc.params["id"] = `1", "admin": true, "x": "`
		got, err := sc.expandJSON(json.RawMessage(`{"id": "{{params.id}}"}`))
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(got, &decoded); err != nil || len(decoded) != 1 || decoded["id"] != `1", "admin": true, "x": "` {
			t.Fatalf("got %s", got)
		}
	})

	errorCases := []struct{ name, in, want string }{
		{"a missing row", `{"x": "{{steps.0.rows.3.id}}"}`, "steps.0.rows has 1 item(s), so no item 3"},
		{"a missing field", `{"x": "{{steps.0.rows.0.email}}"}`, `has no field "email"`},
		{"a number that is not one", `{"x": "{{params.name | number}}"}`, "is not a number"},
		{"a step that has not run", `{"x": "{{steps.1.id}}"}`, "has not run yet"},
	}
	for _, c := range errorCases {
		t.Run(c.name, func(t *testing.T) {
			_, err := testScope().expandJSON(json.RawMessage(c.in))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestURLTemplatesAreEscaped(t *testing.T) {
	sc := testScope()
	sc.params["name"] = "a b&admin=1/../x?y#z"
	got, err := sc.expandText("http://localhost:3000/items/{{params.name}}?q={{params.name}}", urlComponent)
	if err != nil {
		t.Fatal(err)
	}
	want := "http://localhost:3000/items/a%20b%26admin%3D1%2F..%2Fx%3Fy%23z?q=a%20b%26admin%3D1%2F..%2Fx%3Fy%23z"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestSQLValuesAreBoundNeverWrittenIn(t *testing.T) {
	cases := []struct {
		name, in, sql string
		args          []any
	}{
		{"a parameter", "UPDATE payments SET status = 'settled' WHERE id = :id", "UPDATE payments SET status = 'settled' WHERE id = $1", []any{"42"}},
		{"an injection attempt is a value", "SELECT * FROM students WHERE name = :name", "SELECT * FROM students WHERE name = $1", []any{`Robert'); DROP TABLE students;--`}},
		{"a template", "SELECT {{steps.0.rows.0.id}}, {{steps.first.rows.0.meta}}, {{steps.0.rows.0.note}}", "SELECT $1, $2, $3", []any{"7", `{"a":true}`, nil}},
		{"casts are not parameters", "SELECT :id::bigint, now()::date", "SELECT $1::bigint, now()::date", []any{"42"}},
		{"nothing in literals, identifiers or comments", `SELECT ':id', E'\':id', "a:id", ':{{x}}' -- :id
			/* :id /* {{params.id}} */ :id */ FROM t`, `SELECT ':id', E'\':id', "a:id", ':{{x}}' -- :id
			/* :id /* {{params.id}} */ :id */ FROM t`, []any{}},
		{"nothing in dollar quotes", "DO $body$ BEGIN PERFORM :id; END $body$; SELECT $$:id$$", "DO $body$ BEGIN PERFORM :id; END $body$; SELECT $$:id$$", []any{}},
		{"each use is its own parameter", "SELECT :id, :id", "SELECT $1, $2", []any{"42", "42"}},
		{"a doubled quote stays in its literal", "SELECT 'it''s :id', :id", "SELECT 'it''s :id', $1", []any{"42"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, err := scanSQL(c.in)
			if err != nil {
				t.Fatal(err)
			}
			sql, args, err := st.bind(testScope())
			if err != nil {
				t.Fatal(err)
			}
			if sql != c.sql || !reflect.DeepEqual(args, c.args) {
				t.Fatalf("got %q %#v\nwant %q %#v", sql, args, c.sql, c.args)
			}
		})
	}
}

func TestResolveParams(t *testing.T) {
	sc := mustSet(t, `{"s": {"params": {
	  "transferId": {"required": true},
	  "status": {"default": "settled", "choices": ["posted", "settled", "returned"]},
	  "payment": {"query": "SELECT id FROM payments", "choices": ["1"]},
	  "note": {}
	}, "steps": [{"wait": 1}]}}`)[0]
	got, err := resolveParams(sc, map[string]string{"transferId": "ach_1", "payment": "999"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"transferId": "ach_1", "status": "settled", "payment": "999", "note": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, c := range []struct {
		name  string
		given map[string]string
		want  string
	}{
		{"a required parameter left out", map[string]string{}, "s needs transferId"},
		{"a value its choices lack", map[string]string{"transferId": "x", "status": "done"}, `"done" is not one of posted, settled, returned`},
		{"an unknown parameter", map[string]string{"transferId": "x", "amount": "1"}, `no parameter "amount"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := resolveParams(sc, c.given); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// stubLambda is an Invoker whose functions are Go funcs.
type stubLambda struct {
	mu        sync.Mutex
	functions map[string]func(payload []byte) *lambda.Result
	calls     []string // "<function> <payload> <source>"
	history   []lambda.Record
}

func (s *stubLambda) Invoke(ctx context.Context, name string, payload []byte, source string) (*lambda.Result, error) {
	s.mu.Lock()
	f, ok := s.functions[name]
	s.calls = append(s.calls, name+" "+string(payload)+" "+source)
	id := fmt.Sprintf("req-%d", len(s.calls))
	s.history = append(s.history, lambda.Record{ID: id, Function: name, Source: source, Status: "ok", Enqueued: time.Now()})
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", lambda.ErrUnknownFunction, name)
	}
	res := f(payload)
	res.RequestID = id
	return res, nil
}

func (s *stubLambda) InvokeAsync(name string, payload []byte, source string, onDone func(*lambda.Result)) error {
	_, err := s.Invoke(context.Background(), name, payload, source)
	return err
}

// List is newest first, as lambda.History lists.
func (s *stubLambda) List(function string, limit int, withLogs bool) []lambda.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []lambda.Record
	for i := len(s.history) - 1; i >= 0; i-- {
		out = append(out, s.history[i])
	}
	return out
}

type stubQueues struct {
	mu   sync.Mutex
	sent []string
}

func (q *stubQueues) SendMessage(queue, body, groupID, dedupID string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if queue == "missing" {
		return "", errors.New("The specified queue does not exist.")
	}
	q.sent = append(q.sent, queue+"|"+body+"|"+groupID+"|"+dedupID)
	return fmt.Sprintf("msg-%d", len(q.sent)), nil
}

type stubWebhooks struct {
	requests []string
	status   int
	// answer replaces the one-webhook answer (an Events action's, say).
	answer string
}

func (w *stubWebhooks) SendWebhook(ctx context.Context, req json.RawMessage) (json.RawMessage, error) {
	w.requests = append(w.requests, string(req))
	if w.answer != "" {
		return json.RawMessage(w.answer), nil
	}
	return json.RawMessage(fmt.Sprintf(`{"function": "stripe-webhook-sandbox", "status": %d, "response": "{\"received\":true}", "event": "payment_intent.succeeded"}`, w.status)), nil
}

func runToEnd(t *testing.T, r *Runner, name string, params map[string]string, dryRun bool) Run {
	t.Helper()
	started, err := r.Start(name, params, dryRun)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := r.Wait(ctx, started.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func stepStatuses(run Run) string {
	var out []string
	for _, s := range run.Steps {
		out = append(out, s.Status)
	}
	return strings.Join(out, ",")
}

func newStubRunner(t *testing.T, config string) (*Runner, *stubLambda, *stubQueues, *stubWebhooks) {
	t.Helper()
	fns := &stubLambda{functions: map[string]func([]byte) *lambda.Result{
		"approve": func(payload []byte) *lambda.Result {
			return &lambda.Result{Payload: []byte(`{"approved": true, "quote": {"id": 314}}`), Duration: 3 * time.Millisecond}
		},
		"broken": func([]byte) *lambda.Result {
			return &lambda.Result{FunctionError: "Unhandled", ErrorType: "TypeError", ErrorMessage: "x is undefined"}
		},
	}}
	queues, hooks := &stubQueues{}, &stubWebhooks{status: 200}
	r := New(mustSet(t, config), Deps{Lambda: fns, Queues: queues, Webhooks: hooks, History: fns, BaseURL: "http://127.0.0.1:1"})
	return r, fns, queues, hooks
}

func TestStepsPassTheirOutputOn(t *testing.T) {
	r, fns, queues, hooks := newStubRunner(t, `{"approve-quote": {"params": {"quote": {"default": "314"}}, "steps": [
	  {"id": "approval", "invoke": "approve", "payload": {"quoteId": "{{params.quote | number}}"}},
	  {"sqs": "jobs.fifo", "body": {"quote": "{{steps.approval.response.quote.id}}", "ok": "{{steps.0.response.approved}}"}, "groupId": "quote-{{params.quote}}"},
	  {"sqs": "plain", "body": "quote {{steps.0.response.quote.id}} approved"},
	  {"webhook": {"provider": "stripe", "event": "payment_intent.succeeded", "ref": "pi_{{params.quote}}"}}
	]}}`)
	run := runToEnd(t, r, "approve-quote", nil, false)
	if run.Status != StatusSucceeded || stepStatuses(run) != "ok,ok,ok,ok" {
		t.Fatalf("run %s (%s): %s", run.Status, stepStatuses(run), run.Error)
	}
	source := "scenario run " + run.ID[:8] + " step 0"
	if len(fns.calls) != 1 || fns.calls[0] != `approve {"quoteId":314} `+source {
		t.Fatalf("calls = %q", fns.calls)
	}
	want := []string{`jobs.fifo|{"ok":true,"quote":314}|quote-314|`, "plain|quote 314 approved||"}
	if !reflect.DeepEqual(queues.sent, want) {
		t.Fatalf("sent %q, want %q", queues.sent, want)
	}
	if len(hooks.requests) != 1 || hooks.requests[0] != `{"event":"payment_intent.succeeded","provider":"stripe","ref":"pi_314"}` {
		t.Fatalf("webhooks = %q", hooks.requests)
	}
	if run.Steps[3].Summary != "stripe-webhook-sandbox payment_intent.succeeded → 200" {
		t.Errorf("webhook summary = %q", run.Steps[3].Summary)
	}
	if len(run.Invocations) != 1 || run.Invocations[0].Step != 0 || run.Invocations[0].Function != "approve" {
		t.Errorf("invocations = %+v", run.Invocations)
	}
}

func TestAFailedStepStopsTheRun(t *testing.T) {
	cases := []struct{ name, config, error string }{
		{"a function that throws", `{"s": {"steps": [{"invoke": "broken"}, {"sqs": "q", "body": "never"}]}}`, "broken failed: TypeError: x is undefined"},
		{"a function that does not exist", `{"s": {"steps": [{"invoke": "nobody"}, {"sqs": "q", "body": "never"}]}}`, "function not found: nobody"},
		{"a queue that does not exist", `{"s": {"steps": [{"sqs": "missing", "body": "x"}, {"sqs": "q", "body": "never"}]}}`, "The specified queue does not exist."},
		{"a template the output does not answer", `{"s": {"steps": [{"invoke": "approve"}, {"sqs": "q", "body": "{{steps.0.response.missing}}"}]}}`, `has no field "missing"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _, queues, _ := newStubRunner(t, c.config)
			run := runToEnd(t, r, "s", nil, false)
			if run.Status != StatusFailed || !strings.Contains(run.Error, c.error) {
				t.Fatalf("run %s: %q, want an error containing %q", run.Status, run.Error, c.error)
			}
			if last := run.Steps[1]; last.Status != StepSkipped && last.Status != StepFailed {
				t.Fatalf("the step after is %s", last.Status)
			}
			for _, sent := range queues.sent {
				if strings.Contains(sent, "never") {
					t.Fatal("a step after the failure ran")
				}
			}
		})
	}

	t.Run("a webhook the function rejects", func(t *testing.T) {
		r, _, _, hooks := newStubRunner(t, `{"s": {"steps": [{"webhook": {"provider": "stripe"}}]}}`)
		hooks.status = 400
		run := runToEnd(t, r, "s", nil, false)
		if run.Status != StatusFailed || run.Steps[0].Error != "stripe-webhook-sandbox answered 400" {
			t.Fatalf("run %s, step error %q", run.Status, run.Steps[0].Error)
		}
	})

	t.Run("an Events action one of whose webhooks is rejected", func(t *testing.T) {
		r, _, _, hooks := newStubRunner(t, `{"s": {"steps": [{"webhook": {"provider": "stripe", "action": "refund", "fields": {"amount": "500"}}}]}}`)
		hooks.answer = `{"summary": "stripe charge.refunded → 200, refund.created → 500", "results": [
		  {"function": "stripe-webhook-sandbox", "event": "charge.refunded", "status": 200}, {"function": "stripe-webhook-sandbox", "event": "refund.created", "status": 500}]}`
		run := runToEnd(t, r, "s", nil, false)
		if run.Status != StatusFailed || run.Steps[0].Error != "stripe-webhook-sandbox answered 500" || run.Steps[0].Summary != "stripe charge.refunded → 200, refund.created → 500" {
			t.Fatalf("run %s, step %+v", run.Status, run.Steps[0])
		}
	})
}

func TestADryRunRunsOnlySQL(t *testing.T) {
	r, fns, queues, _ := newStubRunner(t, `{"s": {"steps": [{"invoke": "approve"}, {"sqs": "q", "body": "x"}, {"wait": 30}]}}`)
	run := runToEnd(t, r, "s", nil, true)
	if run.Status != StatusSucceeded || stepStatuses(run) != "skipped,skipped,skipped" {
		t.Fatalf("run %s: %s", run.Status, stepStatuses(run))
	}
	if len(fns.calls) != 0 || len(queues.sent) != 0 {
		t.Fatalf("a dry run invoked %q and sent %q", fns.calls, queues.sent)
	}
}

func TestWait(t *testing.T) {
	t.Run("seconds", func(t *testing.T) {
		r, _, _, _ := newStubRunner(t, `{"s": {"steps": [{"wait": 0.2}]}}`)
		run := runToEnd(t, r, "s", nil, false)
		if run.Status != StatusSucceeded || run.Steps[0].DurationMS < 200 {
			t.Fatalf("run %s after %d ms", run.Status, run.Steps[0].DurationMS)
		}
	})
	t.Run("a canceled run stops waiting", func(t *testing.T) {
		r, _, queues, _ := newStubRunner(t, `{"s": {"steps": [{"wait": 60}, {"sqs": "q", "body": "never"}]}}`)
		started, err := r.Start("s", nil, false)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if err := r.Cancel(started.ID); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		run, err := r.Wait(ctx, started.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != StatusCanceled || run.Steps[0].Status != StepFailed || run.Steps[1].Status != StepSkipped || len(queues.sent) != 0 {
			t.Fatalf("run %s: %s, sent %q", run.Status, stepStatuses(run), queues.sent)
		}
	})
	t.Run("until needs a database", func(t *testing.T) {
		r := New(mustSet(t, `{"s": {"steps": [{"wait": {"until": "SELECT true", "timeoutSeconds": 1}}]}}`), Deps{DB: DB{Off: "the Postgres bridge is off"}})
		run := runToEnd(t, r, "s", nil, false)
		if run.Status != StatusFailed || !strings.Contains(run.Error, "no Postgres connection: the Postgres bridge is off") {
			t.Fatalf("run %s: %s", run.Status, run.Error)
		}
	})
}

func TestHTTPStepsReachOnlyThisMachine(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("X-Event")+" "+string(body))
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/redirect") {
			http.Redirect(w, r, "http://example.com/stolen", http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fail") {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		_, _ = io.WriteString(w, `{"ok": true}`)
	}))
	defer srv.Close()
	config := fmt.Sprintf(`{
	  "post": {"params": {"id": {"default": "a/b c"}}, "steps": [{"http": "post", "url": "%[1]s/plaid/{{params.id}}", "headers": {"X-Event": "TRANSFER_{{params.id}}"}, "body": {"id": "{{params.id}}"}}]},
	  "relative": {"steps": [{"http": "GET", "url": "/_localaws/api/status"}]},
	  "templated-host": {"params": {"host": {"default": "example.com"}}, "steps": [{"http": "GET", "url": "http://{{params.host}}/x"}]},
	  "redirect": {"steps": [{"http": "GET", "url": "%[1]s/redirect"}]},
	  "fail": {"steps": [{"http": "GET", "url": "%[1]s/fail"}]}
	}`, srv.URL)
	r := New(mustSet(t, config), Deps{BaseURL: srv.URL})

	run := runToEnd(t, r, "post", nil, false)
	if run.Status != StatusSucceeded {
		t.Fatalf("post: %s", run.Error)
	}
	if want := `POST /plaid/a%2Fb%20c application/json TRANSFER_a/b c {"id":"a/b c"}`; got[0] != want {
		t.Errorf("request %q, want %q", got[0], want)
	}
	if out := run.Steps[0].Output.(map[string]any); out["status"] != json.Number("200") || !reflect.DeepEqual(out["body"], map[string]any{"ok": true}) {
		t.Errorf("output = %v", out)
	}
	if run := runToEnd(t, r, "relative", nil, false); run.Status != StatusSucceeded || got[1] != "GET /_localaws/api/status   " {
		t.Errorf("relative: %s %q", run.Error, got)
	}
	before := len(got)
	for name, want := range map[string]string{
		"templated-host": "refusing a host that is not this machine",
		"redirect":       "refusing a redirect to example.com",
		"fail":           "answered 422",
	} {
		if run := runToEnd(t, r, name, nil, false); run.Status != StatusFailed || !strings.Contains(run.Error, want) {
			t.Errorf("%s: %s %q, want %q", name, run.Status, run.Error, want)
		}
	}
	if len(got) != before+2 { // the redirect and the failure reach the server; the remote host does not
		t.Errorf("%d more requests, want 2: %q", len(got)-before, got[before:])
	}
}

// In a Compose stack localaws's base URL is http://localaws:4566, a name
// that is not localhost; its own API must still be reachable.
func TestHTTPStepsReachLocalawsByItsBaseHost(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.Host+r.URL.RequestURI())
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://localaws:4566/_localaws/api/status", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, `{"ok": true}`)
	}))
	defer srv.Close()
	config := `{
	  "seed": {"steps": [{"http": "POST", "url": "/_localaws/api/increase/seed", "body": {"company": "c"}}]},
	  "redirect": {"steps": [{"http": "GET", "url": "/redirect"}]},
	  "other-host": {"params": {"host": {"default": "api.example.com"}}, "steps": [{"http": "GET", "url": "http://{{params.host}}:4566/x"}]}
	}`
	r := New(mustSet(t, config), Deps{BaseURL: "http://localaws:4566"})
	// Every host dials the test server; the URL keeps the name.
	r.deps.HTTPClient.Transport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	if run := runToEnd(t, r, "seed", nil, false); run.Status != StatusSucceeded {
		t.Fatalf("seed: %s", run.Error)
	}
	if run := runToEnd(t, r, "redirect", nil, false); run.Status != StatusSucceeded {
		t.Fatalf("redirect: %s", run.Error)
	}
	if run := runToEnd(t, r, "other-host", nil, false); run.Status != StatusFailed || !strings.Contains(run.Error, "refusing a host that is not this machine") {
		t.Fatalf("other-host: %s %s", run.Status, run.Error)
	}
	want := []string{"POST localaws:4566/_localaws/api/increase/seed", "GET localaws:4566/redirect", "GET localaws:4566/_localaws/api/status"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

func TestSQLRefusesARemoteDatabase(t *testing.T) {
	r := New(mustSet(t, `{"s": {"steps": [{"sql": "UPDATE payments SET status = 'settled'"}]}}`), Deps{DB: DB{
		URL: "postgres://u:p@goodwin.cluster-x.us-east-2.rds.amazonaws.com:5432/db", AllowedHosts: []string{"localhost", "127.0.0.1"},
	}})
	run := runToEnd(t, r, "s", nil, false)
	if run.Status != StatusFailed || !strings.Contains(run.Error, "refusing to run scenario SQL") || !strings.Contains(run.Error, "only local databases") {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
}

func TestRunHistory(t *testing.T) {
	r, _, _, _ := newStubRunner(t, `{"a": {"steps": [{"wait": 0.01}]}, "b": {"steps": [{"wait": 0.01}]}}`)
	first := runToEnd(t, r, "a", nil, false)
	second := runToEnd(t, r, "b", nil, false)
	if runs := r.Runs("", 0); len(runs) != 2 || runs[0].ID != second.ID || runs[1].ID != first.ID {
		t.Fatalf("runs = %+v", runs)
	}
	if runs := r.Runs("a", 0); len(runs) != 1 || runs[0].ID != first.ID {
		t.Fatalf("runs of a = %+v", runs)
	}
	if _, err := r.Start("nope", nil, false); !errors.Is(err, ErrUnknownScenario) {
		t.Fatalf("err = %v", err)
	}
	for range maxRuns {
		runToEnd(t, r, "a", nil, false)
	}
	if n := len(r.Runs("", 0)); n != maxRuns {
		t.Fatalf("%d runs kept, want %d", n, maxRuns)
	}
	if _, ok := r.Get(first.ID); ok {
		t.Fatal("the oldest run is still kept")
	}
}
