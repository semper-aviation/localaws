package sqs

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

func newEngine() *Engine {
	logx.SetQuiet(true)
	return NewEngine("000000000000", "us-east-2", func(n string) string { return "http://local/000000000000/" + n })
}

func receive(t *testing.T, e *Engine, queue string, max int) []Delivery {
	t.Helper()
	d, err := e.Receive(context.Background(), queue, max, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStandardQueue(t *testing.T) {
	t.Run("hides a received message until its visibility timeout passes", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q", VisibilityTimeout: 50 * time.Millisecond})
		if _, err := e.Send("q", SendInput{Body: "hello"}); err != nil {
			t.Fatal(err)
		}
		first := receive(t, e, "q", 1)
		if len(first) != 1 || first[0].ReceiveCount != 1 || first[0].MD5OfBody != "5d41402abc4b2a76b9719d911017c592" {
			t.Fatalf("first receive %+v", first)
		}
		if again := receive(t, e, "q", 1); len(again) != 0 {
			t.Fatal("message was visible while in flight")
		}
		time.Sleep(80 * time.Millisecond)
		second := receive(t, e, "q", 1)
		if len(second) != 1 || second[0].ReceiveCount != 2 {
			t.Fatalf("second receive %+v", second)
		}
	})

	t.Run("deletes a message by its receipt handle", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q", VisibilityTimeout: time.Millisecond})
		_, _ = e.Send("q", SendInput{Body: "x"})
		d := receive(t, e, "q", 1)
		if err := e.DeleteMessage("q", d[0].ReceiptHandle); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		if left := receive(t, e, "q", 10); len(left) != 0 {
			t.Fatalf("deleted message came back: %+v", left)
		}
	})

	t.Run("moves a message to the dead-letter queue after maxReceiveCount receives", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "dlq"})
		e.Create(QueueConfig{Name: "q", VisibilityTimeout: time.Millisecond, DeadLetterQueue: "dlq", MaxReceiveCount: 2})
		_, _ = e.Send("q", SendInput{Body: "poison"})
		for i := 0; i < 2; i++ {
			if d := receive(t, e, "q", 1); len(d) != 1 {
				t.Fatalf("receive %d returned nothing", i+1)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if d := receive(t, e, "q", 1); len(d) != 0 {
			t.Fatal("third receive should have redriven the message instead")
		}
		dead := receive(t, e, "dlq", 1)
		if len(dead) != 1 || dead[0].Body != "poison" || dead[0].DeadLetterSource != "arn:aws:sqs:us-east-2:000000000000:q" {
			t.Fatalf("dead-letter queue %+v", dead)
		}
	})

	t.Run("delays a message by DelaySeconds", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		delay := 60 * time.Millisecond
		_, _ = e.Send("q", SendInput{Body: "later", Delay: &delay})
		if d := receive(t, e, "q", 1); len(d) != 0 {
			t.Fatal("delayed message was visible immediately")
		}
		time.Sleep(80 * time.Millisecond)
		if d := receive(t, e, "q", 1); len(d) != 1 {
			t.Fatal("delayed message never became visible")
		}
	})

	t.Run("long polling returns as soon as a message arrives", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		go func() {
			time.Sleep(50 * time.Millisecond)
			_, _ = e.Send("q", SendInput{Body: "x"})
		}()
		started := time.Now()
		d, err := e.Receive(context.Background(), "q", 1, 5*time.Second, nil)
		if err != nil || len(d) != 1 {
			t.Fatalf("got %v %v", d, err)
		}
		if waited := time.Since(started); waited > time.Second {
			t.Fatalf("long poll waited %s", waited)
		}
	})

	t.Run("redrive moves dead letters back with a fresh receive count", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "dlq"})
		e.Create(QueueConfig{Name: "q"})
		_, _ = e.Send("dlq", SendInput{Body: "retry me"})
		receive(t, e, "dlq", 1)
		if moved, err := e.Redrive("dlq", "q"); err != nil || moved != 1 {
			t.Fatalf("moved %d, %v", moved, err)
		}
		d := receive(t, e, "q", 1)
		if len(d) != 1 || d[0].ReceiveCount != 1 {
			t.Fatalf("redriven %+v", d)
		}
	})
}

func TestSendErrors(t *testing.T) {
	t.Run("answers QueueDoesNotExist for a queue nobody declared", func(t *testing.T) {
		_, err := newEngine().Send("typo-queue", SendInput{Body: "x"})
		if e, ok := err.(*Error); !ok || e.Code != "QueueDoesNotExist" {
			t.Fatalf("%v", err)
		}
	})

	t.Run("rejects a deduplication id on a standard queue", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		_, err := e.Send("q", SendInput{Body: "x", GroupID: "g", DeduplicationID: "d"})
		if e, ok := err.(*Error); !ok || e.Code != "InvalidParameterValue" {
			t.Fatalf("%v", err)
		}
	})

	t.Run("a standard queue keeps a message group and reports only it", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		if _, err := e.Send("q", SendInput{Body: "x", GroupID: "tenant-1"}); err != nil {
			t.Fatal(err)
		}
		got := SystemAttributes(receive(t, e, "q", 1)[0].Message, []string{"All"}, "000000000000")
		if got["MessageGroupId"] != "tenant-1" {
			t.Fatalf("%v", got)
		}
		if _, ok := got["SequenceNumber"]; ok {
			t.Fatalf("reported FIFO attributes: %v", got)
		}
	})
}

func TestFifoQueue(t *testing.T) {
	t.Run("requires a message group", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo"})
		_, err := e.Send("q.fifo", SendInput{Body: "x", DeduplicationID: "1"})
		if se, ok := AsError(err); !ok || se.Code != "MissingParameter" {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("requires a deduplication id unless content-based deduplication is on", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo"})
		_, err := e.Send("q.fifo", SendInput{Body: "x", GroupID: "g"})
		if se, ok := AsError(err); !ok || se.Code != "InvalidParameterValue" {
			t.Fatalf("got %v", err)
		}
		e.Create(QueueConfig{Name: "cbd.fifo", ContentBasedDeduplication: true})
		a, _ := e.Send("cbd.fifo", SendInput{Body: "same", GroupID: "g"})
		b, _ := e.Send("cbd.fifo", SendInput{Body: "same", GroupID: "g"})
		if a.MessageID != b.MessageID {
			t.Fatal("identical bodies were not deduplicated")
		}
	})

	t.Run("drops a duplicate deduplication id and returns the original message id", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo"})
		a, _ := e.Send("q.fifo", SendInput{Body: "one", GroupID: "g", DeduplicationID: "d"})
		b, _ := e.Send("q.fifo", SendInput{Body: "two", GroupID: "g", DeduplicationID: "d"})
		if a.MessageID != b.MessageID || a.SequenceNumber != b.SequenceNumber {
			t.Fatalf("%+v vs %+v", a, b)
		}
		if d := receive(t, e, "q.fifo", 10); len(d) != 1 {
			t.Fatalf("got %d messages", len(d))
		}
	})

	t.Run("delivers a group in order and blocks it while a message is in flight", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo", VisibilityTimeout: time.Hour})
		for i, msg := range []struct{ body, group string }{{"a1", "a"}, {"a2", "a"}, {"b1", "b"}} {
			_, _ = e.Send("q.fifo", SendInput{Body: msg.body, GroupID: msg.group, DeduplicationID: string(rune('0' + i))})
		}
		first := receive(t, e, "q.fifo", 1)
		if first[0].Body != "a1" {
			t.Fatalf("first %s", first[0].Body)
		}
		next := receive(t, e, "q.fifo", 10)
		if len(next) != 1 || next[0].Body != "b1" {
			t.Fatalf("group a should be blocked, got %+v", next)
		}
		_ = e.DeleteMessage("q.fifo", first[0].ReceiptHandle)
		after := receive(t, e, "q.fifo", 10)
		if len(after) != 1 || after[0].Body != "a2" {
			t.Fatalf("a2 should follow a1, got %+v", after)
		}
	})
}

func TestQueueName(t *testing.T) {
	api := &API{Engine: newEngine()}
	cases := map[string]string{
		"http://127.0.0.1:4566/000000000000/goodwin-pass-update-sandbox":           "goodwin-pass-update-sandbox",
		"https://sqs.us-east-2.amazonaws.com/776188173690/goodwin-x-sandbox.fifo/": "goodwin-x-sandbox.fifo",
	}
	for url, want := range cases {
		if got, err := api.queueName(url); err != nil || got != want {
			t.Errorf("queueName(%q) = %q, %v; want %q", url, got, err, want)
		}
	}
}

func TestPersistence(t *testing.T) {
	e := newEngine()
	e.Create(QueueConfig{Name: "q", VisibilityTimeout: time.Hour})
	e.Create(QueueConfig{Name: "f.fifo"})
	_, _ = e.Send("q", SendInput{Body: "in flight"})
	_, _ = e.Send("q", SendInput{Body: "waiting"})
	_, _ = e.Send("f.fifo", SendInput{Body: "ordered", GroupID: "g", DeduplicationID: "1"})
	receive(t, e, "q", 1)
	raw, _ := json.Marshal(e.Snapshot())

	restored := newEngine()
	restored.Create(QueueConfig{Name: "q", VisibilityTimeout: time.Hour})
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	got := receive(t, restored, "q", 10)
	if len(got) != 2 || got[0].Body != "in flight" || got[0].ReceiveCount != 2 {
		t.Fatalf("an in-flight message should be visible again with its receive count: %+v", got)
	}
	fifo := receive(t, restored, "f.fifo", 1)
	if len(fifo) != 1 || fifo[0].SequenceNumber == "" {
		t.Fatalf("fifo %+v", fifo)
	}
	out, _ := restored.Send("f.fifo", SendInput{Body: "next", GroupID: "g", DeduplicationID: "2"})
	if out.SequenceNumber <= fifo[0].SequenceNumber {
		t.Fatalf("sequence went backwards: %s after %s", out.SequenceNumber, fifo[0].SequenceNumber)
	}
}
