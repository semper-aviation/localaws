package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/sqs"
)

func TestBuildRule(t *testing.T) {
	logx.SetQuiet(true)
	manager, err := lambda.NewManager(lambda.Options{DataDir: t.TempDir(), Region: "us-east-2", Account: "000000000000", Environment: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown)
	pattern := json.RawMessage(`{"source":["aws.s3"]}`)
	both := config.Rule{Name: "both", Schedule: "rate(5 minutes)", EventPattern: pattern, Targets: []config.RuleTarget{{Function: "fn"}}}
	cases := []struct {
		name        string
		rule        config.Rule
		schedulesOn bool
		only        []string
		enabled     bool
	}{
		{"a schedule with a pattern stays off with schedules off", both, false, nil, false},
		{"a schedule with a pattern stays off outside the only list", both, true, []string{"another-fn"}, false},
		{"a schedule with a pattern runs with schedules on", both, true, nil, true},
		{"a pattern-only rule is enabled with schedules off", config.Rule{Name: "pattern", EventPattern: pattern}, false, nil, true},
		{"a schedule-only rule stays off with schedules off", config.Rule{Name: "cron", Schedule: "rate(1 hour)"}, false, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := buildRule(c.rule, c.schedulesOn, c.only, manager)
			if err != nil {
				t.Fatal(err)
			}
			if r.Enabled != c.enabled {
				t.Fatalf("Enabled = %v, want %v", r.Enabled, c.enabled)
			}
			if (len(c.rule.EventPattern) > 0) != (r.Pattern != nil) || (c.rule.Schedule != "") != (r.Schedule != nil) {
				t.Fatalf("lost the pattern or the schedule: %+v", r)
			}
		})
	}
}

func TestRedriveEndpoint(t *testing.T) {
	logx.SetQuiet(true)
	redrive := func(s *Server, body string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/_localaws/api/sqs/redrive", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.internal(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	deadLetter := func(t *testing.T, e *sqs.Engine, queue, body string) {
		t.Helper()
		_, _ = e.Send(queue, sqs.SendInput{Body: body})
		for i := 0; i < 2; i++ {
			_, _ = e.Receive(t.Context(), queue, 1, 0, nil)
			time.Sleep(3 * time.Millisecond)
		}
	}
	// Two queues share a dead-letter queue that only CreateQueue declared.
	newServer := func(t *testing.T) *Server {
		e := sqs.NewEngine("000000000000", "us-east-2", func(n string) string { return n })
		e.Create(sqs.QueueConfig{Name: "dlq"})
		for _, name := range []string{"a", "b"} {
			e.Create(sqs.QueueConfig{Name: name, VisibilityTimeout: time.Millisecond, DeadLetterQueue: "dlq", MaxReceiveCount: 1})
		}
		deadLetter(t, e, "a", "from a")
		deadLetter(t, e, "b", "from b")
		return &Server{SQS: e, Manifest: &config.Manifest{}}
	}

	t.Run("sends a shared dead-letter queue's messages back to their own queues", func(t *testing.T) {
		s := newServer(t)
		status, out := redrive(s, `{"queue":"dlq"}`)
		if status != http.StatusOK || out["moved"] != float64(2) || out["to"] != "a, b" {
			t.Fatalf("%d %v", status, out)
		}
		for queue, body := range map[string]string{"a": "from a", "b": "from b"} {
			got, _ := s.SQS.Peek(queue, 10)
			if len(got) != 1 || got[0].Body != body {
				t.Fatalf("%s holds %+v", queue, got)
			}
		}
	})

	t.Run("refuses a redrive into the dead-letter queue itself", func(t *testing.T) {
		s := newServer(t)
		if status, out := redrive(s, `{"queue":"dlq","target":"dlq"}`); status != http.StatusBadRequest {
			t.Fatalf("%d %v", status, out)
		}
		if got, _ := s.SQS.Peek("dlq", 10); len(got) != 2 {
			t.Fatalf("dead-letter queue holds %d messages, want 2", len(got))
		}
	})

	t.Run("says so when no message has a queue to go back to", func(t *testing.T) {
		s := newServer(t)
		_, _ = s.SQS.Redrive("dlq", "a", "")
		s.SQS.Create(sqs.QueueConfig{Name: "orphans"})
		_, _ = s.SQS.Send("orphans", sqs.SendInput{Body: "sent directly"})
		if status, out := redrive(s, `{"queue":"orphans"}`); status != http.StatusBadRequest {
			t.Fatalf("%d %v", status, out)
		}
	})
}
