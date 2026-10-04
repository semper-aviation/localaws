// Package esm is Lambda's SQS event source mapping: poll a queue, invoke the
// function with a batch, delete what succeeded.
package esm

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Mapping is one queue -> function subscription.
type Mapping struct {
	Queue                   string
	Function                string
	BatchSize               int
	BatchingWindow          time.Duration
	ReportBatchItemFailures bool
	Pollers                 int
	// FailureVisibility, when set, replaces the queue's visibility timeout
	// for a failed batch so the retry comes sooner than it would in AWS.
	FailureVisibility *time.Duration
}

// Poller runs mappings.
type Poller struct {
	Engine  *sqs.Engine
	Lambda  *lambda.Manager
	Region  string
	Account string
}

// Start runs every mapping until ctx is done.
func (p *Poller) Start(ctx context.Context, mappings []Mapping) {
	for _, m := range mappings {
		if m.BatchSize <= 0 {
			m.BatchSize = 10
		}
		if m.Pollers <= 0 {
			m.Pollers = 1
		}
		if cfg, ok := p.Engine.Config(m.Queue); ok {
			// The batching window applies only to standard queues.
			if cfg.Fifo {
				m.BatchingWindow = 0
			}
			if spec, ok := p.Lambda.Spec(m.Function); ok && spec.Timeout > cfg.VisibilityTimeout {
				logx.Warnf("sqs→"+m.Function, "its timeout (%s) is longer than %s's visibility timeout (%s); Lambda refuses to create this event source mapping",
					spec.Timeout, m.Queue, cfg.VisibilityTimeout)
			}
		}
		for i := 0; i < m.Pollers; i++ {
			go p.run(ctx, m)
		}
	}
}

func (p *Poller) run(ctx context.Context, m Mapping) {
	for ctx.Err() == nil {
		batch := p.receive(ctx, m)
		if len(batch) == 0 {
			continue
		}
		p.deliver(ctx, m, batch)
	}
}

func (p *Poller) receive(ctx context.Context, m Mapping) []sqs.Delivery {
	max := m.BatchSize
	if max > 10 {
		max = 10
	}
	batch, err := p.Engine.Receive(ctx, m.Queue, max, 20*time.Second, nil)
	if err != nil {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return nil
	}
	// A batch larger than one receive, or a batching window, gathers more.
	deadline := time.Now().Add(m.BatchingWindow)
	for len(batch) > 0 && len(batch) < m.BatchSize && time.Now().Before(deadline) {
		more, err := p.Engine.Receive(ctx, m.Queue, min(10, m.BatchSize-len(batch)), time.Until(deadline), nil)
		if err != nil || len(more) == 0 {
			break
		}
		batch = append(batch, more...)
	}
	return batch
}

type sqsRecord struct {
	MessageID              string                    `json:"messageId"`
	ReceiptHandle          string                    `json:"receiptHandle"`
	Body                   string                    `json:"body"`
	Attributes             map[string]string         `json:"attributes"`
	MessageAttributes      map[string]eventAttribute `json:"messageAttributes"`
	MD5OfBody              string                    `json:"md5OfBody"`
	MD5OfMessageAttributes string                    `json:"md5OfMessageAttributes,omitempty"`
	EventSource            string                    `json:"eventSource"`
	EventSourceARN         string                    `json:"eventSourceARN"`
	AWSRegion              string                    `json:"awsRegion"`
}

type eventAttribute struct {
	StringValue      *string  `json:"stringValue,omitempty"`
	BinaryValue      []byte   `json:"binaryValue,omitempty"`
	StringListValues []string `json:"stringListValues"`
	BinaryListValues []string `json:"binaryListValues"`
	DataType         string   `json:"dataType"`
}

// eventOverhead is the bytes of {"Records":[]} around the records.
const eventOverhead = len(`{"Records":[]}`)

func (p *Poller) deliver(ctx context.Context, m Mapping, batch []sqs.Delivery) {
	records := make([][]byte, 0, len(batch))
	for _, d := range batch {
		attrs := map[string]eventAttribute{}
		for name, a := range d.Attributes {
			attrs[name] = eventAttribute{StringValue: a.StringValue, BinaryValue: a.BinaryValue, StringListValues: []string{}, BinaryListValues: []string{}, DataType: a.DataType}
		}
		system := sqs.SystemAttributes(d.Message, []string{"All"}, p.Account)
		record, _ := json.Marshal(sqsRecord{
			MessageID:              d.ID,
			ReceiptHandle:          d.ReceiptHandle,
			Body:                   d.Body,
			Attributes:             system,
			MessageAttributes:      attrs,
			MD5OfBody:              d.MD5OfBody,
			MD5OfMessageAttributes: d.MD5OfAttributes,
			EventSource:            "aws:sqs",
			EventSourceARN:         p.Engine.ARN(m.Queue),
			AWSRegion:              p.Region,
		})
		records = append(records, record)
	}
	// Lambda puts no more records in one event than fit a synchronous
	// invocation's payload; the rest go in the next.
	// https://docs.aws.amazon.com/lambda/latest/dg/services-sqs-configure.html
	cfg, _ := p.Engine.Config(m.Queue)
	for start := 0; start < len(records); {
		end, size := start+1, eventOverhead+len(records[start])
		for end < len(records) && size+1+len(records[end]) <= lambda.MaxSyncPayloadBytes {
			size += 1 + len(records[end])
			end++
		}
		if !p.invoke(ctx, m, batch[start:end], records[start:end]) && cfg.Fifo && end < len(records) {
			// A FIFO queue keeps a message group in order, so nothing after a
			// failure may run before it does: the rest wait for the retry.
			p.retryLater(m, batch[end:])
			return
		}
		start = end
	}
}

// invoke runs one event and deletes what succeeded; it reports whether every
// record did.
func (p *Poller) invoke(ctx context.Context, m Mapping, batch []sqs.Delivery, records [][]byte) bool {
	payload := append(append([]byte(`{"Records":[`), bytes.Join(records, []byte(","))...), "]}"...)
	source := "sqs " + m.Queue
	if len(batch) == 1 {
		source += " (receive #" + strconv.Itoa(batch[0].ReceiveCount) + ")"
	} else {
		source += " (" + strconv.Itoa(len(batch)) + " messages)"
	}
	res, err := p.Lambda.Invoke(ctx, m.Function, payload, source)
	if err != nil {
		logx.Errorf("sqs→"+m.Function, "%v", err)
		p.retryLater(m, batch)
		return false
	}
	if res.Failed() {
		p.retryLater(m, batch)
		return false
	}

	var failedIDs map[string]bool
	if m.ReportBatchItemFailures {
		var ok bool
		if failedIDs, ok = batchItemFailures(res.Payload, batch); !ok {
			logx.Warnf(m.Function, "returned a batchItemFailures entry with an empty, missing or unknown itemIdentifier; Lambda fails the whole batch")
			p.retryLater(m, batch)
			return false
		}
	} else if n := listedFailures(res.Payload); n > 0 {
		logx.Warnf(m.Function, "returned batchItemFailures for %d record(s), but its event source mapping does not enable ReportBatchItemFailures. "+
			"Lambda ignores the list and deletes the whole batch, so those records are NOT retried and never reach the DLQ.", n)
	}
	var retry []sqs.Delivery
	for _, d := range batch {
		if failedIDs[d.ID] {
			retry = append(retry, d)
			continue
		}
		_ = p.Engine.DeleteMessage(m.Queue, d.ReceiptHandle)
	}
	if len(retry) > 0 {
		p.retryLater(m, retry)
	}
	return len(retry) == 0
}

// retryLater leaves failed messages for the queue's redrive policy to count.
func (p *Poller) retryLater(m Mapping, batch []sqs.Delivery) {
	cfg, _ := p.Engine.Config(m.Queue)
	wait := cfg.VisibilityTimeout
	if m.FailureVisibility != nil {
		wait = *m.FailureVisibility
		for _, d := range batch {
			_ = p.Engine.ChangeVisibility(m.Queue, d.ReceiptHandle, wait)
		}
	}
	next := "the dead-letter queue " + cfg.DeadLetterQueue
	if cfg.DeadLetterQueue == "" || cfg.MaxReceiveCount == 0 {
		next = "no dead-letter queue"
	}
	logx.Printf("sqs→"+m.Function, "%d message(s) back on %s in %s (receive %d of %d before %s)",
		len(batch), m.Queue, wait, batch[0].ReceiveCount, cfg.MaxReceiveCount, next)
}

// batchItemFailures reads a partial batch response: the message ids to
// retry, or ok=false when the response fails the whole batch. A null or empty
// response or list is complete success; an entry whose itemIdentifier is
// missing, null, empty or not a message in the batch is complete failure.
// https://docs.aws.amazon.com/lambda/latest/dg/services-sqs-errorhandling.html
// The docs don't cover a response that isn't an object, or a list that isn't
// one of objects; those keep counting as success.
func batchItemFailures(payload []byte, batch []sqs.Delivery) (map[string]bool, bool) {
	var resp struct {
		BatchItemFailures []map[string]json.RawMessage `json:"batchItemFailures"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, true
	}
	inBatch := map[string]bool{}
	for _, d := range batch {
		inBatch[d.ID] = true
	}
	failed := map[string]bool{}
	for _, entry := range resp.BatchItemFailures {
		var id string
		if err := json.Unmarshal(entry["itemIdentifier"], &id); err != nil || !inBatch[id] {
			return nil, false
		}
		failed[id] = true
	}
	return failed, true
}

// listedFailures counts the entries of a batchItemFailures list.
func listedFailures(payload []byte) int {
	var resp struct {
		BatchItemFailures []json.RawMessage `json:"batchItemFailures"`
	}
	_ = json.Unmarshal(payload, &resp)
	return len(resp.BatchItemFailures)
}
