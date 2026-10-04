package esm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/sqs"
)

func TestPartialBatchResponses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)

	run := func(t *testing.T, report bool) sqs.Stats {
		engine := sqs.NewEngine("000000000000", "us-east-2", func(n string) string { return "http://local/" + n })
		engine.Create(sqs.QueueConfig{Name: "jobs", VisibilityTimeout: time.Hour})
		manager, err := lambda.NewManager(lambda.Options{Node: node, DataDir: t.TempDir(), Region: "us-east-2", Account: "000000000000"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(manager.Shutdown)
		root, _ := filepath.Abs("../lambda/testdata")
		manager.Register(lambda.Spec{Name: "worker", Handler: "handlers.partial", TaskRoot: root, Timeout: 10 * time.Second, Env: []string{"PATH=" + os.Getenv("PATH")}})

		for _, body := range []string{"ok", "fail"} {
			if _, err := engine.Send("jobs", sqs.SendInput{Body: body}); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		retry := time.Hour
		(&Poller{Engine: engine, Lambda: manager, Region: "us-east-2", Account: "000000000000"}).Start(ctx, []Mapping{{
			Queue: "jobs", Function: "worker", BatchSize: 10, BatchingWindow: 300 * time.Millisecond,
			ReportBatchItemFailures: report, FailureVisibility: &retry,
		}})
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if records := manager.History.List("worker", 1, false); len(records) == 1 && records[0].Status == "ok" {
				time.Sleep(100 * time.Millisecond)
				return engine.Stats()[0]
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("the batch was never delivered")
		return sqs.Stats{}
	}

	t.Run("keeps only the reported records when ReportBatchItemFailures is on", func(t *testing.T) {
		if s := run(t, true); s.InFlight != 1 || s.Visible != 0 {
			t.Fatalf("expected the failed record to wait for a retry, got %+v", s)
		}
	})

	t.Run("deletes the whole batch when ReportBatchItemFailures is off, as Lambda does", func(t *testing.T) {
		if s := run(t, false); s.InFlight != 0 || s.Visible != 0 {
			t.Fatalf("expected the batch to be deleted, got %+v", s)
		}
	})
}

func TestBatchItemFailures(t *testing.T) {
	batch := []sqs.Delivery{{Message: sqs.Message{ID: "m1"}}, {Message: sqs.Message{ID: "m2"}}}
	cases := []struct {
		name, payload string
		wantOK        bool
		wantFailed    string
	}{
		{"a null response is complete success", `null`, true, ""},
		{"an empty response is complete success", `{}`, true, ""},
		{"a null list is complete success", `{"batchItemFailures":null}`, true, ""},
		{"an empty list is complete success", `{"batchItemFailures":[]}`, true, ""},
		{"a listed message is retried alone", `{"batchItemFailures":[{"itemIdentifier":"m2"}]}`, true, "m2"},
		{"an empty itemIdentifier fails the whole batch", `{"batchItemFailures":[{"itemIdentifier":""}]}`, false, ""},
		{"a null itemIdentifier fails the whole batch", `{"batchItemFailures":[{"itemIdentifier":null}]}`, false, ""},
		{"a misspelt itemIdentifier key fails the whole batch", `{"batchItemFailures":[{"itemIdentifer":"m1"}]}`, false, ""},
		{"a message id not in the batch fails the whole batch", `{"batchItemFailures":[{"itemIdentifier":"m1"},{"itemIdentifier":"m9"}]}`, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			failed, ok := batchItemFailures([]byte(c.payload), batch)
			var ids []string
			for _, d := range batch {
				if failed[d.ID] {
					ids = append(ids, d.ID)
				}
			}
			if ok != c.wantOK || strings.Join(ids, ",") != c.wantFailed {
				t.Fatalf("got ok=%v failed=%v, want ok=%v failed=%q", ok, ids, c.wantOK, c.wantFailed)
			}
		})
	}
}

// newCounter is a queue and a function, "counter", that answers how many
// records it got.
func newCounter(t *testing.T, queue sqs.QueueConfig) (*sqs.Engine, *lambda.Manager) {
	return newQueueFunction(t, queue, "handlers.countRecords")
}

// newQueueFunction is a queue and a function, "counter", running handler.
func newQueueFunction(t *testing.T, queue sqs.QueueConfig, handler string) (*sqs.Engine, *lambda.Manager) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	logx.SetQuiet(true)
	engine := sqs.NewEngine("000000000000", "us-east-2", func(n string) string { return "http://local/" + n })
	engine.Create(queue)
	manager, err := lambda.NewManager(lambda.Options{Node: node, DataDir: t.TempDir(), Region: "us-east-2", Account: "000000000000"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown)
	root, _ := filepath.Abs("../lambda/testdata")
	manager.Register(lambda.Spec{Name: "counter", Handler: handler, TaskRoot: root, Timeout: 10 * time.Second, Env: []string{"PATH=" + os.Getenv("PATH")}})
	return engine, manager
}

func TestFifoBatchingWindow(t *testing.T) {
	engine, manager := newCounter(t, sqs.QueueConfig{Name: "jobs.fifo", VisibilityTimeout: time.Hour})
	if _, err := engine.Send("jobs.fifo", sqs.SendInput{Body: "x", GroupID: "g", DeduplicationID: "1"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := time.Now()
	(&Poller{Engine: engine, Lambda: manager, Region: "us-east-2", Account: "000000000000"}).Start(ctx, []Mapping{{Queue: "jobs.fifo", Function: "counter", BatchSize: 10, BatchingWindow: 20 * time.Second}})
	for time.Since(started) < 15*time.Second {
		if records := manager.History.List("counter", 1, false); len(records) == 1 && records[0].Status == "ok" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("a FIFO queue's batch waited for the batching window, which applies only to standard queues")
}

func TestPayloadLimit(t *testing.T) {
	engine, manager := newCounter(t, sqs.QueueConfig{Name: "big", VisibilityTimeout: time.Hour})

	// Seven 1,000,000-byte messages: six fit in a 6 MB event, the seventh doesn't.
	for i := 0; i < 7; i++ {
		if _, err := engine.Send("big", sqs.SendInput{Body: strings.Repeat("x", 1000000)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	(&Poller{Engine: engine, Lambda: manager, Region: "us-east-2", Account: "000000000000"}).Start(ctx, []Mapping{{Queue: "big", Function: "counter", BatchSize: 10}})

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		records := manager.History.List("counter", 0, false)
		if len(records) == 2 && records[0].Status == "ok" && records[1].Status == "ok" {
			if records[1].Response != "6" || records[0].Response != "1" {
				t.Fatalf("records per invocation: %s then %s, want 6 then 1", records[1].Response, records[0].Response)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("expected two invocations, got %+v", manager.History.List("counter", 0, false))
}

func TestFifoChunkFailure(t *testing.T) {
	engine, manager := newQueueFunction(t, sqs.QueueConfig{Name: "big.fifo", VisibilityTimeout: time.Hour}, "handlers.failIfFirst")

	// Seven 1,000,000-byte messages in one group: two events (6 + 1), and
	// the first fails.
	for i := 0; i < 7; i++ {
		body := strings.Repeat("x", 1000000)
		if i == 0 {
			body = "fail" + body[4:]
		}
		if _, err := engine.Send("big.fifo", sqs.SendInput{Body: body, GroupID: "g", DeduplicationID: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	retry := time.Hour
	(&Poller{Engine: engine, Lambda: manager, Region: "us-east-2", Account: "000000000000"}).Start(ctx, []Mapping{{Queue: "big.fifo", Function: "counter", BatchSize: 10, FailureVisibility: &retry}})

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		records := manager.History.List("counter", 0, false)
		if len(records) > 0 && records[len(records)-1].Status == "error" {
			time.Sleep(time.Second) // time for a second event, if one were coming
			records = manager.History.List("counter", 0, false)
			if s := engine.Stats()[0]; len(records) != 1 || s.InFlight != 7 {
				t.Fatalf("after the first event failed: %d invocation(s), %d of 7 messages left in flight; the rest of the group must wait", len(records), s.InFlight)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the first event never failed: %+v", manager.History.List("counter", 0, false))
}
