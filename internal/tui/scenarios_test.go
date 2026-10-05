package tui

import (
	"strings"
	"testing"
)

const scenariosJSON = `[
  {"name": "ach-status", "title": "Banking moves an ACH payment", "params": [
     {"name": "transferId", "label": "Transfer", "required": true, "choices": [], "hasQuery": true},
     {"name": "status", "default": "settled", "choices": [{"value": "pending"}, {"value": "posted"}, {"value": "settled"}]}],
   "steps": [{"index": 0, "kind": "sql", "title": "sql UPDATE payments SET status = :status …"}]},
  {"name": "seed-inbox", "title": "Seed an operator inbox", "params": [],
   "steps": [{"index": 0, "kind": "sql", "title": "sql INSERT INTO email_inboxes …"}]}
]`

const achStatusJSON = `{"name": "ach-status", "title": "Banking moves an ACH payment", "params": [
     {"name": "transferId", "label": "Transfer", "required": true, "hasQuery": true,
      "choices": [{"value": "ach_1", "label": "payment 1 · $125.50"}, {"value": "ach_2", "label": "payment 2 · $9.99"}]},
     {"name": "status", "default": "settled", "choices": [{"value": "pending"}, {"value": "posted"}, {"value": "settled"}]}],
   "steps": [{"index": 0, "kind": "sql", "title": "sql UPDATE payments SET status = :status …"}]}`

const achRunJSON = `{"id": "a1b2c3d4e5f60718", "scenario": "ach-status", "params": {"transferId": "ach_2", "status": "posted"},
  "status": "succeeded", "startedAt": "2026-10-05T09:00:00Z", "finishedAt": "2026-10-05T09:00:01Z",
  "steps": [{"index": 0, "kind": "sql", "title": "sql UPDATE payments SET status = :status …", "status": "ok",
             "summary": "1 row affected, 1 trigger invocation", "durationMs": 12, "output": {"rowsAffected": 1}}],
  "invocations": [{"id": "5f1c2a9e-0000-4000-8000-000000000001", "function": "payment-update-notifications-sandbox",
                   "source": "postgres trigger (localaws.lambda_invocations #4)", "status": "error", "step": 0}]}`

// scenariosModel is a model on the Scenarios tab of a server with two
// scenarios.
func scenariosModel(t *testing.T, f *fakeServer) *Model {
	t.Helper()
	f.answer("GET /_localaws/api/scenarios", scenariosJSON)
	f.answer("GET /_localaws/api/scenarios/ach-status", achStatusJSON)
	f.answer("POST /_localaws/api/scenarios/ach-status/run", achRunJSON)
	f.answer("POST /_localaws/api/scenarios/seed-inbox/run", `{"id": "ffff000011112222", "scenario": "seed-inbox", "status": "running", "steps": []}`)
	f.answer("GET /_localaws/api/scenarios/runs/a1b2c3d4e5f60718", achRunJSON)
	m := start(t, f)
	for i, tab := range m.tabs {
		if tab.view.name() == "Scenarios" {
			drive(t, m, m.switchTab(i))
		}
	}
	mustShow(t, m, "ach-status", "Banking moves an ACH payment", "seed-inbox")
	return m
}

func TestScenarioRunAsksForItsParameters(t *testing.T) {
	f := newFakeServer(t)
	m := scenariosModel(t, f)
	press(t, m, "x")
	mustShow(t, m, "Run ach-status", "transferId · Transfer *", "↑/↓ for the 2 choices", "choice 3 of 3")

	press(t, m, "enter")
	mustShow(t, m, "transferId is required")
	noPost(t, f, "/_localaws/api/scenarios/ach-status/run")

	press(t, m, "down")
	mustShow(t, m, "› ach_1", "choice 1 of 2 payment 1 · $125.50")
	press(t, m, "down", "tab", "up")
	mustShow(t, m, "› ach_2", "› posted", "choice 2 of 3")
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/scenarios/ach-status/run", `{"params": {"transferId": "ach_2", "status": "posted"}, "dryRun": false}`)
	if m.detail == nil || m.modal != nil {
		t.Fatal("the run is not shown")
	}
	mustShow(t, m, "Run of ach-status", "succeeded", "Params   status=posted transferId=ach_2",
		"0  ok       sql UPDATE payments SET status = :status … — 1 row affected, 1 trigger invocation (12 ms)",
		"5f1c2a9e  step 0  error    payment-update-notifications-sandbox")
}

func TestScenarioFormTakesAnyTypedValue(t *testing.T) {
	f := newFakeServer(t)
	m := scenariosModel(t, f)
	press(t, m, "x", "ach_9", "tab", "backspace", "backspace", "backspace", "backspace", "backspace", "backspace", "backspace", "returned", "enter")
	onePost(t, f, "/_localaws/api/scenarios/ach-status/run", `{"params": {"transferId": "ach_9", "status": "returned"}, "dryRun": false}`)
}

func TestScenarioDryRunWithoutParametersAsksFirst(t *testing.T) {
	f := newFakeServer(t)
	m := scenariosModel(t, f)
	press(t, m, "j", "D")
	mustShow(t, m, "Dry-run seed-inbox? Its SQL is rolled back and the other steps are skipped.")
	noPost(t, f, "/_localaws/api/scenarios/seed-inbox/run")
	press(t, m, "y")
	onePost(t, f, "/_localaws/api/scenarios/seed-inbox/run", `{"params": null, "dryRun": true}`)
}

func TestScenarioChoicesQueryErrorIsShown(t *testing.T) {
	f := newFakeServer(t)
	m := scenariosModel(t, f)
	f.answer("GET /_localaws/api/scenarios/ach-status", strings.Replace(achStatusJSON, `"hasQuery": true,`,
		`"hasQuery": true, "choicesError": "relation \"payments\" does not exist",`, 1))
	press(t, m, "x")
	mustShow(t, m, `choices query failed: relation "payments" does not exist`)
}

func TestScenarioInvocationKeyOpensTheInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/scenarios/runs", "["+achRunJSON+"]")
	m := scenariosModel(t, f)
	mustShow(t, m, "succeeded")
	press(t, m, "v")
	mustShow(t, m, "Open which invocation?", "5f1c2a9e  error   payment-update-notifications-sandbox")
	press(t, m, "enter")
	if m.current().view.name() != "Invocations" || m.detail == nil {
		t.Fatalf("tab %s, detail %v", m.current().view.name(), m.detail)
	}
	mustShow(t, m, "INFO hello from the handler")
}

func TestScenarioCancelNeedsARunningRun(t *testing.T) {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/scenarios/runs", "["+achRunJSON+"]")
	m := scenariosModel(t, f)
	press(t, m, "c")
	mustShow(t, m, "ach-status is not running")
	noPost(t, f, "/_localaws/api/scenarios/runs/a1b2c3d4e5f60718/cancel")

	running := strings.Replace(achRunJSON, `"status": "succeeded"`, `"status": "running"`, 1)
	f.answer("GET /_localaws/api/scenarios/runs/a1b2c3d4e5f60718", running)
	press(t, m, "c")
	if n := len(f.sent("POST", "/_localaws/api/scenarios/runs/a1b2c3d4e5f60718/cancel")); n != 1 {
		t.Fatalf("%d cancels posted", n)
	}
	mustShow(t, m, "canceled ach-status (a1b2c3d4)")
}
