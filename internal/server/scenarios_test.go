package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/scenarios"
)

func scenarioServer(t *testing.T, raw string) *Server {
	t.Helper()
	var set scenarios.Set
	if err := json.Unmarshal([]byte(raw), &set); err != nil {
		t.Fatal(err)
	}
	if err := set.Validate(); err != nil {
		t.Fatal(err)
	}
	return newManifestServer(t, &config.Local{Scenarios: set}, &config.Manifest{Environment: "sandbox", Queues: []config.Queue{
		{Name: "payment-jobs-sandbox"}, {Name: "plaid-jobs-sandbox.fifo", Fifo: true},
	}})
}

// finished polls the run until it is no longer running.
func finished(t *testing.T, s *Server, id string) scenarios.Run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var run scenarios.Run
		res := serve(t, s, http.MethodGet, "/_localaws/api/scenarios/runs/"+id, "")
		if err := json.Unmarshal(res.Body.Bytes(), &run); err != nil || res.Code != http.StatusOK {
			t.Fatalf("GET run: %d %s", res.Code, res.Body)
		}
		if run.Status != scenarios.StatusRunning {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s still running", id)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startRun(t *testing.T, s *Server, name, body string) scenarios.Run {
	t.Helper()
	res := serve(t, s, http.MethodPost, "/_localaws/api/scenarios/"+name+"/run", body)
	if res.Code != http.StatusAccepted {
		t.Fatalf("POST run: %d %s", res.Code, res.Body)
	}
	var run scenarios.Run
	if err := json.Unmarshal(res.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	return run
}

const scenarioConfig = `{
  "plaid-transfer-event": {
    "title": "Plaid posts a transfer event",
    "params": {"transferId": {"label": "Transfer", "required": true}, "event": {"default": "settled", "choices": ["pending", "posted", "settled"]}},
    "steps": [
      {"sqs": "plaid-jobs-sandbox.fifo", "body": {"transferId": "{{params.transferId}}", "event": "{{params.event}}"}},
      {"sqs": "payment-jobs-sandbox", "body": "after {{steps.0.messageId}}"}
    ]
  },
  "settle-ach": {
    "params": {"transferId": {"query": "SELECT transfer_id FROM payments WHERE status = 'pending'"}},
    "steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE transfer_id = :transferId"}]
  },
  "slow": {"steps": [{"wait": 60}, {"sqs": "payment-jobs-sandbox", "body": "never"}]},
  "typo": {"steps": [{"webhook": {"provider": "stripe", "evnt": "payment_intent.succeeded"}}]}
}`

func TestScenariosAPI(t *testing.T) {
	s := scenarioServer(t, scenarioConfig)

	t.Run("lists the scenarios in config order", func(t *testing.T) {
		var list []struct {
			Name   string `json:"name"`
			Title  string `json:"title"`
			Params []struct {
				Name     string             `json:"name"`
				Default  string             `json:"default"`
				Required bool               `json:"required"`
				Choices  []scenarios.Choice `json:"choices"`
				HasQuery bool               `json:"hasQuery"`
			} `json:"params"`
			Steps []struct {
				Kind  string `json:"kind"`
				Title string `json:"title"`
			} `json:"steps"`
		}
		if err := json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/scenarios", "").Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list) != 4 || list[0].Name != "plaid-transfer-event" || list[1].Name != "settle-ach" || list[3].Name != "typo" {
			t.Fatalf("list = %+v", list)
		}
		p := list[0].Params
		if len(p) != 2 || p[0].Name != "transferId" || !p[0].Required || p[1].Default != "settled" || len(p[1].Choices) != 3 {
			t.Fatalf("params = %+v", p)
		}
		if !list[1].Params[0].HasQuery || list[0].Steps[0].Kind != "sqs" || list[0].Steps[0].Title != "sqs → plaid-jobs-sandbox.fifo" {
			t.Fatalf("list = %+v", list)
		}
	})

	t.Run("runs a scenario and reports each step", func(t *testing.T) {
		started := startRun(t, s, "plaid-transfer-event", `{"params": {"transferId": "transfer_123"}}`)
		if started.Status != scenarios.StatusRunning || started.Params["event"] != "settled" {
			t.Fatalf("started = %+v", started)
		}
		run := finished(t, s, started.ID)
		if run.Status != scenarios.StatusSucceeded || run.Steps[0].Status != scenarios.StepOK || run.Steps[1].Status != scenarios.StepOK {
			t.Fatalf("run = %+v", run)
		}
		fifo, _ := s.SQS.Peek("plaid-jobs-sandbox.fifo", 10)
		plain, _ := s.SQS.Peek("payment-jobs-sandbox", 10)
		if len(fifo) != 1 || fifo[0].Body != `{"event":"settled","transferId":"transfer_123"}` || fifo[0].GroupID != "localaws" {
			t.Fatalf("fifo = %+v", fifo)
		}
		if len(plain) != 1 || plain[0].Body != "after "+fifo[0].ID {
			t.Fatalf("plain = %+v", plain)
		}
		var runs []scenarios.Run
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/scenarios/runs?scenario=plaid-transfer-event", "").Body.Bytes(), &runs)
		if len(runs) != 1 || runs[0].ID != started.ID {
			t.Fatalf("runs = %+v", runs)
		}
	})

	t.Run("refuses parameters the scenario does not take", func(t *testing.T) {
		for body, want := range map[string]string{
			`{"params": {}}`: "plaid-transfer-event needs transferId (Transfer)",
			`{"params": {"transferId": "t", "event": "returned"}}`: `"returned" is not one of pending, posted, settled`,
			`{"params": {"transferId": "t", "amount": 5}}`:         `no parameter "amount"`,
		} {
			res := serve(t, s, http.MethodPost, "/_localaws/api/scenarios/plaid-transfer-event/run", body)
			var answer struct{ Error string }
			_ = json.Unmarshal(res.Body.Bytes(), &answer)
			if res.Code != http.StatusBadRequest || !strings.Contains(answer.Error, want) {
				t.Errorf("%s: %d %q, want %q", body, res.Code, answer.Error, want)
			}
		}
		if res := serve(t, s, http.MethodPost, "/_localaws/api/scenarios/nope/run", `{}`); res.Code != http.StatusNotFound {
			t.Errorf("an unknown scenario: %d", res.Code)
		}
	})

	t.Run("SQL needs the Postgres bridge", func(t *testing.T) {
		var detail struct {
			Params []struct {
				ChoicesError string `json:"choicesError"`
			} `json:"params"`
		}
		_ = json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/scenarios/settle-ach", "").Body.Bytes(), &detail)
		if len(detail.Params) != 1 || !strings.Contains(detail.Params[0].ChoicesError, "serve --no-postgres turned the Postgres bridge off") {
			t.Fatalf("detail = %+v", detail)
		}
		run := finished(t, s, startRun(t, s, "settle-ach", `{"params": {"transferId": "ach_1"}, "dryRun": true}`).ID)
		if run.Status != scenarios.StatusFailed || !run.DryRun || !strings.Contains(run.Steps[0].Error, "no Postgres connection") {
			t.Fatalf("run = %+v", run)
		}
	})

	t.Run("the webhook step is the webhook sender's request", func(t *testing.T) {
		run := finished(t, s, startRun(t, s, "typo", `{}`).ID)
		if run.Status != scenarios.StatusFailed || !strings.Contains(run.Error, `unknown field "evnt"`) {
			t.Fatalf("run = %+v", run)
		}
	})

	t.Run("cancels a run", func(t *testing.T) {
		started := startRun(t, s, "slow", `{}`)
		if res := serve(t, s, http.MethodPost, "/_localaws/api/scenarios/runs/"+started.ID+"/cancel", `{}`); res.Code != http.StatusOK {
			t.Fatalf("cancel: %d %s", res.Code, res.Body)
		}
		if run := finished(t, s, started.ID); run.Status != scenarios.StatusCanceled || run.Steps[1].Status != scenarios.StepSkipped {
			t.Fatalf("run = %+v", run)
		}
		if res := serve(t, s, http.MethodPost, "/_localaws/api/scenarios/runs/nope/cancel", `{}`); res.Code != http.StatusNotFound {
			t.Fatalf("cancel an unknown run: %d", res.Code)
		}
	})
}

func TestAScenarioWebhookStepRunsAnEventsAction(t *testing.T) {
	var received []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = append(received, r.Header.Get("Plaid-Verification")[:2]+" "+string(body))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(api.Close)
	var set scenarios.Set
	if err := json.Unmarshal([]byte(`{
	  "ach-returned": {"params": {"transferId": {"required": true}, "amount": {"default": "12.5"}}, "steps": [
	    {"id": "plaid", "webhook": {"provider": "plaid", "action": "transfer",
	      "fields": {"transferId": "{{params.transferId}}", "eventType": "returned", "amount": "{{params.amount | number}}"}}}]},
	  "ach-posted": {"steps": [{"webhook": {"provider": "plaid", "action": "transfer", "fields": {"transferId": "tr_8"}}}]},
	  "mixed": {"steps": [{"webhook": {"provider": "plaid", "action": "transfer", "event": "TRANSFER_EVENTS_UPDATE"}}]},
	  "unknown": {"steps": [{"webhook": {"provider": "plaid", "action": "refund"}}]}
	}`), &set); err != nil {
		t.Fatal(err)
	}
	if err := set.Validate(); err != nil {
		t.Fatal(err)
	}
	s := newManifestServer(t, &config.Local{Scenarios: set, Webhooks: map[string]config.WebhookTarget{"plaid": {URL: api.URL + "/plaid/webhook"}}},
		&config.Manifest{Environment: "sandbox"})

	run := finished(t, s, startRun(t, s, "ach-returned", `{"params": {"transferId": "tr_9"}}`).ID)

	if run.Status != scenarios.StatusSucceeded || run.Steps[0].Summary != "plaid TRANSFER_EVENTS_UPDATE → 200" {
		t.Fatalf("run %s: %s, step %+v", run.Status, run.Error, run.Steps[0])
	}
	// The event the action queued, with the number the template made a field value.
	out, _ := json.Marshal(run.Steps[0].Output)
	for _, want := range []string{`"transfer_id":"tr_9"`, `"event_type":"returned"`, `"transfer_amount":"12.50"`, `"ach_return_code":"R01"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output %s lacks %s", out, want)
		}
	}
	if len(received) != 1 || !strings.HasPrefix(received[0], `ey {"environment":"sandbox","webhook_code":"TRANSFER_EVENTS_UPDATE"`) {
		t.Fatalf("received %q", received)
	}

	// A field not given takes the form's default (Plaid itself needs an event type).
	run = finished(t, s, startRun(t, s, "ach-posted", `{}`).ID)
	if out, _ := json.Marshal(run.Steps[0].Output); run.Status != scenarios.StatusSucceeded || !strings.Contains(string(out), `"event_type":"posted"`) {
		t.Fatalf("run %s: %s, output %s", run.Status, run.Error, out)
	}

	for name, want := range map[string]string{
		"mixed":   "a webhook step with an action takes only provider, action and fields",
		"unknown": `plaid has no action "refund"`,
	} {
		if run := finished(t, s, startRun(t, s, name, `{}`).ID); run.Status != scenarios.StatusFailed || !strings.Contains(run.Error, want) {
			t.Errorf("%s: %s %q, want %q", name, run.Status, run.Error, want)
		}
	}
}
