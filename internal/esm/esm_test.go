package esm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
