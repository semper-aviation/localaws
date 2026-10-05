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
		if res, err := e.Redrive("dlq", "q", ""); err != nil || res.Moved["q"] != 1 {
			t.Fatalf("moved %v, %v", res, err)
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
	missing := "http://local/000000000000/no-such-queue"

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
			{"a send batch to a missing queue", "SendMessageBatch", "com.amazonaws.sqs#QueueDoesNotExist", map[string]any{"QueueUrl": missing, "Entries": entries(2, seq, "x")}},
			{"a delete batch on a missing queue", "DeleteMessageBatch", "com.amazonaws.sqs#QueueDoesNotExist", map[string]any{"QueueUrl": missing, "Entries": entries(2, seq, "x")}},
			{"a visibility batch on a missing queue", "ChangeMessageVisibilityBatch", "com.amazonaws.sqs#QueueDoesNotExist", map[string]any{"QueueUrl": missing, "Entries": entries(2, seq, "x")}},
			// 18446744074 seconds in nanoseconds wraps past 2^64 to about 0.29 s.
			{"a DelaySeconds that overflows a duration", "SendMessage", "com.amazonaws.sqs#InvalidParameterValue", map[string]any{"QueueUrl": url, "MessageBody": "x", "DelaySeconds": 18446744074}},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				status, out := call(t, newAPI(), c.action, c.body)
				if status != http.StatusBadRequest || out["__type"] != c.code {
					t.Fatalf("got %d %v, want 400 %s", status, out, c.code)
				}
				if c.code == "com.amazonaws.sqs#QueueDoesNotExist" && out["message"] != "The specified queue does not exist: no-such-queue" {
					t.Fatalf("message %v", out["message"])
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

func TestAPISuccess(t *testing.T) {
	newAPI := func() *API {
		e := newEngine()
		e.Create(QueueConfig{Name: "q"})
		e.Create(QueueConfig{Name: "f.fifo"})
		return &API{Engine: e}
	}
	url := "http://local/000000000000/q"
	// Computed outside this code: md5 of the body, and SQS's attribute
	// digest (names sorted; name, type and value length-prefixed, with a
	// transport byte of 1 before a string value).
	const (
		body          = `{"tripId":42}`
		bodyMD5       = "d31846e2256067b00fb6b9fe4a2d5b3a"
		attributesMD5 = "bf1eb494fecc925abadc71de4be9785c"
	)
	attributes := map[string]any{
		"City":       map[string]any{"DataType": "String", "StringValue": "Any City"},
		"Population": map[string]any{"DataType": "Number", "StringValue": "1250800"},
	}

	t.Run("a queue URL in AWS's own forms names the local queue", func(t *testing.T) {
		// The intercept preload sends these here unchanged.
		for _, real := range []string{
			"https://sqs.us-east-2.amazonaws.com/123456789012/q",
			"https://us-east-2.queue.amazonaws.com/987654321098/q",
			"https://queue.amazonaws.com/123456789012/q/",
		} {
			api := newAPI()
			if status, sent := call(t, api, "SendMessage", map[string]any{"QueueUrl": real, "MessageBody": body}); status != http.StatusOK {
				t.Fatalf("%s: %d %v", real, status, sent)
			}
			if msgs, _ := api.Engine.Peek("q", 10); len(msgs) != 1 {
				t.Fatalf("%s: q has %d messages", real, len(msgs))
			}
		}
	})

	t.Run("SendMessage and ReceiveMessage answer the fields and digests the SDK checks", func(t *testing.T) {
		api := newAPI()
		status, sent := call(t, api, "SendMessage", map[string]any{"QueueUrl": url, "MessageBody": body, "MessageAttributes": attributes})
		if status != http.StatusOK || sent["MD5OfMessageBody"] != bodyMD5 || sent["MD5OfMessageAttributes"] != attributesMD5 {
			t.Fatalf("SendMessage %d %v", status, sent)
		}
		id, _ := sent["MessageId"].(string)
		if len(id) != 36 {
			t.Fatalf("MessageId %q", id)
		}
		status, got := call(t, api, "ReceiveMessage", map[string]any{"QueueUrl": url, "MessageAttributeNames": []string{"All"}, "MessageSystemAttributeNames": []string{"ApproximateReceiveCount"}})
		messages, _ := got["Messages"].([]any)
		if status != http.StatusOK || len(messages) != 1 {
			t.Fatalf("ReceiveMessage %d %v", status, got)
		}
		m := messages[0].(map[string]any)
		if m["MessageId"] != id || m["Body"] != body || m["MD5OfBody"] != bodyMD5 || m["MD5OfMessageAttributes"] != attributesMD5 {
			t.Fatalf("message %v", m)
		}
		if handle, _ := m["ReceiptHandle"].(string); handle == "" {
			t.Fatalf("no ReceiptHandle: %v", m)
		}
		city, _ := m["MessageAttributes"].(map[string]any)["City"].(map[string]any)
		if city["DataType"] != "String" || city["StringValue"] != "Any City" {
			t.Fatalf("MessageAttributes %v", m["MessageAttributes"])
		}
		if attrs, _ := m["Attributes"].(map[string]any); len(attrs) != 1 || attrs["ApproximateReceiveCount"] != "1" {
			t.Fatalf("Attributes %v", m["Attributes"])
		}
		if status, out := call(t, api, "DeleteMessage", map[string]any{"QueueUrl": url, "ReceiptHandle": m["ReceiptHandle"]}); status != http.StatusOK {
			t.Fatalf("DeleteMessage %d %v", status, out)
		}
	})

	t.Run("SendMessageBatch answers each entry's id, message id and digest", func(t *testing.T) {
		status, out := call(t, newAPI(), "SendMessageBatch", map[string]any{"QueueUrl": "http://local/000000000000/f.fifo", "Entries": []map[string]any{
			{"Id": "first", "MessageBody": body, "MessageGroupId": "g", "MessageDeduplicationId": "1"},
			{"Id": "second", "MessageBody": "x", "MessageGroupId": "g"},
		}})
		ok, _ := out["Successful"].([]any)
		failed, _ := out["Failed"].([]any)
		if status != http.StatusOK || len(ok) != 1 || len(failed) != 1 {
			t.Fatalf("%d %v", status, out)
		}
		entry := ok[0].(map[string]any)
		if entry["Id"] != "first" || entry["MD5OfMessageBody"] != bodyMD5 || entry["SequenceNumber"] == nil || entry["MessageId"] == nil {
			t.Fatalf("successful entry %v", entry)
		}
		if f := failed[0].(map[string]any); f["Id"] != "second" || f["Code"] != "InvalidParameterValue" || f["SenderFault"] != true {
			t.Fatalf("failed entry %v", f)
		}
	})

	t.Run("CreateQueue keeps a VisibilityTimeout of 0 and defaults a missing one to 30", func(t *testing.T) {
		api := newAPI()
		for name, attrs := range map[string]map[string]string{"zero": {"VisibilityTimeout": "0"}, "unset": {}} {
			if status, out := call(t, api, "CreateQueue", map[string]any{"QueueName": name, "Attributes": attrs}); status != http.StatusOK {
				t.Fatalf("CreateQueue %s: %d %v", name, status, out)
			}
		}
		for name, want := range map[string]string{"zero": "0", "unset": "30"} {
			_, out := call(t, api, "GetQueueAttributes", map[string]any{"QueueUrl": "http://local/000000000000/" + name, "AttributeNames": []string{"VisibilityTimeout"}})
			if got := out["Attributes"].(map[string]any)["VisibilityTimeout"]; got != want {
				t.Errorf("%s: VisibilityTimeout %v, want %s", name, got, want)
			}
		}
	})
}

func TestReceiptHandles(t *testing.T) {
	expired := func(t *testing.T, err error) {
		t.Helper()
		if se, ok := AsError(err); !ok || se.Code != "InvalidParameterValue" || !strings.Contains(se.Message, "The receipt handle has expired.") {
			t.Fatalf("got %v, want the expired-handle error", err)
		}
	}

	t.Run("a FIFO queue refuses a handle a later receive replaced", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo", VisibilityTimeout: 20 * time.Millisecond})
		_, _ = e.Send("q.fifo", SendInput{Body: "a1", GroupID: "g", DeduplicationID: "1"})
		_, _ = e.Send("q.fifo", SendInput{Body: "a2", GroupID: "g", DeduplicationID: "2"})
		stale := receive(t, e, "q.fifo", 1)[0]
		time.Sleep(30 * time.Millisecond)
		current := receive(t, e, "q.fifo", 1)[0]
		if current.Body != "a1" {
			t.Fatalf("redelivered %s", current.Body)
		}
		if err := e.ChangeVisibility("q.fifo", current.ReceiptHandle, time.Hour); err != nil {
			t.Fatal(err)
		}
		expired(t, e.DeleteMessage("q.fifo", stale.ReceiptHandle))
		if d := receive(t, e, "q.fifo", 10); len(d) != 0 {
			t.Fatalf("the stale delete released the group: %+v", d)
		}
		if err := e.DeleteMessage("q.fifo", current.ReceiptHandle); err != nil {
			t.Fatal(err)
		}
		if d := receive(t, e, "q.fifo", 10); len(d) != 1 || d[0].Body != "a2" {
			t.Fatalf("got %+v", d)
		}
	})

	t.Run("a FIFO queue refuses a handle whose visibility timeout ran out", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q.fifo", VisibilityTimeout: 10 * time.Millisecond})
		_, _ = e.Send("q.fifo", SendInput{Body: "a1", GroupID: "g", DeduplicationID: "1"})
		d := receive(t, e, "q.fifo", 1)
		time.Sleep(20 * time.Millisecond)
		expired(t, e.DeleteMessage("q.fifo", d[0].ReceiptHandle))
		if again := receive(t, e, "q.fifo", 1); len(again) != 1 {
			t.Fatal("the refused delete removed the message")
		}
	})

	t.Run("a standard queue still deletes with an older handle", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "q", VisibilityTimeout: 10 * time.Millisecond})
		_, _ = e.Send("q", SendInput{Body: "x"})
		old := receive(t, e, "q", 1)[0]
		time.Sleep(20 * time.Millisecond)
		receive(t, e, "q", 1)
		if err := e.DeleteMessage("q", old.ReceiptHandle); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if d := receive(t, e, "q", 1); len(d) != 0 {
			t.Fatalf("message survived: %+v", d)
		}
	})

	t.Run("deleting twice with the same handle succeeds", func(t *testing.T) {
		for _, name := range []string{"q", "q.fifo"} {
			e := newEngine()
			e.Create(QueueConfig{Name: name, VisibilityTimeout: time.Hour, ContentBasedDeduplication: true})
			_, _ = e.Send(name, SendInput{Body: "x", GroupID: "g"})
			d := receive(t, e, name, 1)
			for i := 0; i < 2; i++ {
				if err := e.DeleteMessage(name, d[0].ReceiptHandle); err != nil {
					t.Fatalf("%s delete %d: %v", name, i+1, err)
				}
			}
			if err := e.DeleteMessage(name, "never-issued"); err == nil {
				t.Fatalf("%s accepted an unknown handle", name)
			}
		}
	})

	t.Run("drops a message's handles once it is deleted or dead-lettered", func(t *testing.T) {
		e := newEngine()
		e.Create(QueueConfig{Name: "dlq"})
		e.Create(QueueConfig{Name: "q", VisibilityTimeout: time.Millisecond, DeadLetterQueue: "dlq", MaxReceiveCount: 3})
		_, _ = e.Send("q", SendInput{Body: "deleted"})
		var last Delivery
		for i := 0; i < 2; i++ {
			last = receive(t, e, "q", 1)[0]
			time.Sleep(3 * time.Millisecond)
		}
		if err := e.DeleteMessage("q", last.ReceiptHandle); err != nil {
			t.Fatal(err)
		}
		_, _ = e.Send("q", SendInput{Body: "poison"})
		for i := 0; i < 4; i++ {
			receive(t, e, "q", 1)
			time.Sleep(3 * time.Millisecond)
		}
		if n := len(e.queues["q"].receipts); n != 0 {
			t.Fatalf("%d receipt handles left for messages that left the queue", n)
		}
		if n := len(e.queues["dlq"].messages); n != 1 {
			t.Fatalf("dead-letter queue holds %d messages", n)
		}
	})
}

func TestRedrive(t *testing.T) {
	deadLetter := func(t *testing.T, e *Engine, queue, body string) {
		t.Helper()
		_, _ = e.Send(queue, SendInput{Body: body})
		receive(t, e, queue, 1)
		time.Sleep(3 * time.Millisecond)
		if d := receive(t, e, queue, 1); len(d) != 0 {
			t.Fatalf("%s was not dead-lettered", body)
		}
	}
	shared := func(t *testing.T) *Engine {
		e := newEngine()
		e.Create(QueueConfig{Name: "dlq"})
		e.Create(QueueConfig{Name: "a", VisibilityTimeout: time.Millisecond, DeadLetterQueue: "dlq", MaxReceiveCount: 1})
		e.Create(QueueConfig{Name: "b", VisibilityTimeout: time.Millisecond, DeadLetterQueue: "dlq", MaxReceiveCount: 1})
		deadLetter(t, e, "a", "from a")
		deadLetter(t, e, "b", "from b")
		return e
	}

	t.Run("sends each message of a shared dead-letter queue back where it came from", func(t *testing.T) {
		e := shared(t)
		res, err := e.Redrive("dlq", "", "")
		if err != nil || res.Moved["a"] != 1 || res.Moved["b"] != 1 || res.Left != 0 {
			t.Fatalf("%+v %v", res, err)
		}
		for queue, body := range map[string]string{"a": "from a", "b": "from b"} {
			d := receive(t, e, queue, 10)
			if len(d) != 1 || d[0].Body != body || d[0].ReceiveCount != 1 || d[0].DeadLetterSource != "" {
				t.Fatalf("%s got %+v", queue, d)
			}
		}
	})

	t.Run("a target overrides each message's source", func(t *testing.T) {
		e := shared(t)
		if res, err := e.Redrive("dlq", "a", ""); err != nil || res.Moved["a"] != 2 {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("a message with no source goes to the fallback, or stays", func(t *testing.T) {
		e := shared(t)
		_, _ = e.Send("dlq", SendInput{Body: "sent directly"})
		res, err := e.Redrive("dlq", "", "")
		if err != nil || res.Left != 1 || res.Moved["a"] != 1 || res.Moved["b"] != 1 {
			t.Fatalf("%+v %v", res, err)
		}
		if res, err := e.Redrive("dlq", "", "b"); err != nil || res.Moved["b"] != 1 || res.Left != 0 {
			t.Fatalf("with a fallback: %+v %v", res, err)
		}
	})

	t.Run("refuses to redrive a queue into itself", func(t *testing.T) {
		e := shared(t)
		if _, err := e.Redrive("dlq", "dlq", ""); err == nil {
			t.Fatal("redrive into itself succeeded")
		}
		if n := len(e.queues["dlq"].messages); n != 2 {
			t.Fatalf("dead-letter queue holds %d messages, want 2", n)
		}
	})

	t.Run("SourcesOf lists the queues that dead-letter to a queue", func(t *testing.T) {
		if got := strings.Join(shared(t).SourcesOf("dlq"), ","); got != "a,b" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestPersistedDeduplication(t *testing.T) {
	e := newEngine()
	e.Create(QueueConfig{Name: "f.fifo"})
	first, _ := e.Send("f.fifo", SendInput{Body: "once", GroupID: "g", DeduplicationID: "d"})
	raw, _ := json.Marshal(e.Snapshot())

	restored := newEngine()
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	again, err := restored.Send("f.fifo", SendInput{Body: "once", GroupID: "g", DeduplicationID: "d"})
	if err != nil || again.MessageID != first.MessageID {
		t.Fatalf("a resend after a restart was not deduplicated: %+v %v", again, err)
	}
	if d := receive(t, restored, "f.fifo", 10); len(d) != 1 {
		t.Fatalf("got %d messages", len(d))
	}
}
