package sqs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

	t.Run("refuses what SQS refuses", func(t *testing.T) {
		str := func(s string) *string { return &s }
		delay := 901 * time.Second
		tenAttributes := map[string]Attribute{}
		for _, name := range strings.Split("a b c d e f g h i j k", " ") {
			tenAttributes[name] = Attribute{DataType: "String", StringValue: str("v")}
		}
		cases := []struct {
			name, code string
			in         SendInput
		}{
			{"a body with a NUL character", "InvalidMessageContents", SendInput{Body: "a\x00b"}},
			{"a body with U+FFFE", "InvalidMessageContents", SendInput{Body: "a\uFFFEb"}},
			{"a body that fits 1 MiB only without its attributes", "InvalidParameterValue",
				SendInput{Body: strings.Repeat("x", maxMessageBytes-10), Attributes: map[string]Attribute{"key": {DataType: "String", StringValue: str("value")}}}},
			{"DelaySeconds over 900", "InvalidParameterValue", SendInput{Body: "x", Delay: &delay}},
			{"a message group id with a space", "InvalidParameterValue", SendInput{Body: "x", GroupID: "tenant 1"}},
			{"a message group id over 128 characters", "InvalidParameterValue", SendInput{Body: "x", GroupID: strings.Repeat("g", 129)}},
			{"an eleventh message attribute", "InvalidParameterValue", SendInput{Body: "x", Attributes: tenAttributes}},
			{"an attribute name with the reserved AWS. prefix", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"aws.trace": {DataType: "String", StringValue: str("v")}}}},
			{"an attribute name with two periods in a row", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"a..b": {DataType: "String", StringValue: str("v")}}}},
			{"an attribute with an unknown data type", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"k": {DataType: "Text", StringValue: str("v")}}}},
			{"an attribute with an empty value", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"k": {DataType: "String", StringValue: str("")}}}},
			{"a Number attribute that isn't a number", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"k": {DataType: "Number", StringValue: str("12abc")}}}},
			{"a Number attribute with 39 significant digits", "InvalidParameterValue", SendInput{Body: "x", Attributes: map[string]Attribute{"k": {DataType: "Number", StringValue: str(strings.Repeat("9", 39))}}}},
			{"a system attribute other than AWSTraceHeader", "InvalidParameterValue", SendInput{Body: "x", SystemAttributes: map[string]Attribute{"Trace": {DataType: "String", StringValue: str("v")}}}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				e := newEngine()
				e.Create(QueueConfig{Name: "q"})
				_, err := e.Send("q", c.in)
				if se, ok := AsError(err); !ok || se.Code != c.code {
					t.Fatalf("got %v, want %s", err, c.code)
				}
			})
		}
	})

	t.Run("accepts what SQS accepts", func(t *testing.T) {
		str := func(s string) *string { return &s }
		cases := []struct {
			name string
			in   SendInput
		}{
			{"a body of exactly 1 MiB", SendInput{Body: strings.Repeat("x", maxMessageBytes)}},
			{"tabs, newlines and emoji", SendInput{Body: "a\tb\r\nc 🛩"}},
			{"a group id of punctuation-separated ids, as the Zapier publisher sends", SendInput{Body: "x", GroupID: "4f1c2a9e-1111-4b4b-9c9c-0123456789ab:trip:42"}},
			{"a String attribute named MessageGroupId, as the API's DLQ send has", SendInput{Body: "x", Attributes: map[string]Attribute{"MessageGroupId": {DataType: "String", StringValue: str("LONG_QUEUE")}}}},
			{"a custom Number type in exponent form", SendInput{Body: "x", Attributes: map[string]Attribute{"n": {DataType: "Number.float", StringValue: str("-1.5e10")}}}},
			{"a Binary attribute", SendInput{Body: "x", Attributes: map[string]Attribute{"b": {DataType: "Binary", BinaryValue: []byte{0, 1}}}}},
			{"an AWSTraceHeader", SendInput{Body: "x", SystemAttributes: map[string]Attribute{"AWSTraceHeader": {DataType: "String", StringValue: str("Root=1-5759e988-bd862e3fe1be46a994272793")}}}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				e := newEngine()
				e.Create(QueueConfig{Name: "q"})
				if _, err := e.Send("q", c.in); err != nil {
					t.Fatal(err)
				}
			})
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

	t.Run("a send refused for its DelaySeconds doesn't claim its deduplication id", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo"})
		delay := 5 * time.Second
		if _, err := e.Send("q.fifo", SendInput{Body: "first", GroupID: "g", DeduplicationID: "d", Delay: &delay}); err == nil {
			t.Fatal("a FIFO queue accepted a per-message delay")
		}
		if _, err := e.Send("q.fifo", SendInput{Body: "second", GroupID: "g", DeduplicationID: "d"}); err != nil {
			t.Fatal(err)
		}
		if d := receive(t, e, "q.fifo", 10); len(d) != 1 || d[0].Body != "second" {
			t.Fatalf("got %+v", d)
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

func TestVisibility(t *testing.T) {
	t.Run("extends a message's visibility to at most 12 hours from its receive", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		_, _ = e.Send("q", SendInput{Body: "x"})
		d := receive(t, e, "q", 1)
		if err := e.ChangeVisibility("q", d[0].ReceiptHandle, 12*time.Hour); err != nil {
			t.Fatalf("12 hours right after the receive: %v", err)
		}
		e.queues["q"].messages[0].ReceivedAt = time.Now().Add(-time.Hour)
		if err := e.ChangeVisibility("q", d[0].ReceiptHandle, 11*time.Hour); err != nil {
			t.Fatalf("11 hours an hour after the receive: %v", err)
		}
		err := e.ChangeVisibility("q", d[0].ReceiptHandle, 11*time.Hour+time.Second)
		if se, ok := AsError(err); !ok || se.Code != "InvalidParameterValue" {
			t.Fatalf("one second past 12 hours: got %v", err)
		}
	})
}

func TestPurgeQueue(t *testing.T) {
	e := newEngine()
	e.Create(QueueConfig{Name: "q"})
	_, _ = e.Send("q", SendInput{Body: "x"})
	if err := e.PurgeQueue("q"); err != nil {
		t.Fatal(err)
	}
	_, _ = e.Send("q", SendInput{Body: "y"})
	if se, ok := AsError(e.PurgeQueue("q")); !ok || se.Code != "PurgeQueueInProgress" {
		t.Fatalf("a second PurgeQueue within 60 seconds: got %v", se)
	}
	if d := receive(t, e, "q", 10); len(d) != 1 || d[0].Body != "y" {
		t.Fatalf("the refused purge dropped messages: %+v", d)
	}
	if err := e.Purge("q"); err != nil {
		t.Fatalf("localaws's own purge waits for nothing: %v", err)
	}
}

// call sends one JSON-protocol request and returns the status and body.
func call(t *testing.T, api *API, action string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	req.Header.Set("X-Amz-Target", "AmazonSQS."+action)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestAPI(t *testing.T) {
	newAPI := func() *API {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		e.Create(QueueConfig{Name: "f.fifo", ContentBasedDeduplication: true})
		return &API{Engine: e}
	}
	url := "http://local/000000000000/q"

	t.Run("answers each invalid request with SQS's error", func(t *testing.T) {
		big := strings.Repeat("x", 200*1024)
		entries := func(n int, id func(int) string, body string) []map[string]any {
			out := []map[string]any{}
			for i := 0; i < n; i++ {
				out = append(out, map[string]any{"Id": id(i), "MessageBody": body, "ReceiptHandle": "r", "VisibilityTimeout": 1})
			}
			return out
		}
		seq := func(i int) string { return "m" + string(rune('a'+i)) }
		cases := []struct {
			name, action, code string
			body               map[string]any
		}{
			{"MaxNumberOfMessages of 0", "ReceiveMessage", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "MaxNumberOfMessages": 0}},
			{"MaxNumberOfMessages of 11", "ReceiveMessage", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "MaxNumberOfMessages": 11}},
			{"WaitTimeSeconds of 21", "ReceiveMessage", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "WaitTimeSeconds": 21}},
			{"a receive VisibilityTimeout over 12 hours", "ReceiveMessage", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "VisibilityTimeout": 43201}},
			{"a negative VisibilityTimeout", "ChangeMessageVisibility", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "ReceiptHandle": "r", "VisibilityTimeout": -1}},
			{"ChangeMessageVisibility without VisibilityTimeout", "ChangeMessageVisibility", "com.amazonaws.sqs#MissingParameter", map[string]any{"QueueUrl": url, "ReceiptHandle": "r"}},
			{"DeleteMessage without ReceiptHandle", "DeleteMessage", "com.amazonaws.sqs#MissingParameter", map[string]any{"QueueUrl": url}},
			{"a batch entry id with a period", "SendMessageBatch", "com.amazonaws.sqs#InvalidBatchEntryId", map[string]any{"QueueUrl": url, "Entries": entries(1, func(int) string { return "a.b" }, "x")}},
			{"a batch entry id over 80 characters", "DeleteMessageBatch", "com.amazonaws.sqs#InvalidBatchEntryId", map[string]any{"QueueUrl": url, "Entries": entries(1, func(int) string { return strings.Repeat("i", 81) }, "x")}},
			{"a batch whose messages total over 1 MiB", "SendMessageBatch", "com.amazonaws.sqs#BatchRequestTooLong", map[string]any{"QueueUrl": url, "Entries": entries(6, seq, big)}},
			{"eleven visibility changes in one batch", "ChangeMessageVisibilityBatch", "com.amazonaws.sqs#TooManyEntriesInBatchRequest", map[string]any{"QueueUrl": url, "Entries": entries(11, seq, "x")}},
			{"an unknown queue attribute", "GetQueueAttributes", "com.amazonaws.sqs#InvalidAttributeName", map[string]any{"QueueUrl": url, "AttributeNames": []string{"Depth"}}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				status, out := call(t, newAPI(), c.action, c.body)
				if status != http.StatusBadRequest || out["__type"] != c.code {
					t.Fatalf("got %d %v, want 400 %s", status, out, c.code)
				}
			})
		}
	})

	t.Run("GetQueueAttributes returns only the attributes asked for", func(t *testing.T) {
		api := newAPI()
		if _, out := call(t, api, "GetQueueAttributes", map[string]any{"QueueUrl": url}); len(out) != 0 {
			t.Fatalf("without AttributeNames: %v", out)
		}
		_, out := call(t, api, "GetQueueAttributes", map[string]any{"QueueUrl": url, "AttributeNames": []string{"VisibilityTimeout", "MaximumMessageSize"}})
		want := map[string]any{"VisibilityTimeout": "30", "MaximumMessageSize": "1048576"}
		if attrs, _ := out["Attributes"].(map[string]any); len(attrs) != 2 || attrs["VisibilityTimeout"] != want["VisibilityTimeout"] || attrs["MaximumMessageSize"] != want["MaximumMessageSize"] {
			t.Fatalf("got %v", out)
		}
	})

	t.Run("GetQueueAttributes reports FifoQueue only for a FIFO queue", func(t *testing.T) {
		api := newAPI()
		_, standard := call(t, api, "GetQueueAttributes", map[string]any{"QueueUrl": url, "AttributeNames": []string{"All"}})
		if attrs := standard["Attributes"].(map[string]any); attrs["FifoQueue"] != nil || attrs["ContentBasedDeduplication"] != nil || attrs["MessageRetentionPeriod"] != "345600" {
			t.Fatalf("standard queue: %v", attrs)
		}
		_, fifo := call(t, api, "GetQueueAttributes", map[string]any{"QueueUrl": "http://local/000000000000/f.fifo", "AttributeNames": []string{"All"}})
		if attrs := fifo["Attributes"].(map[string]any); attrs["FifoQueue"] != "true" || attrs["ContentBasedDeduplication"] != "true" {
			t.Fatalf("FIFO queue: %v", attrs)
		}
	})

	t.Run("ReceiveMessage without WaitTimeSeconds waits the queue's ReceiveMessageWaitTimeSeconds", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q", ReceiveMessageWait: 300 * time.Millisecond})
		api := &API{Engine: e}
		go func() {
			time.Sleep(100 * time.Millisecond)
			_, _ = e.Send("q", SendInput{Body: "late"})
		}()
		if _, out := call(t, api, "ReceiveMessage", map[string]any{"QueueUrl": url}); out["Messages"] == nil {
			t.Fatalf("returned before the message arrived: %v", out)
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
