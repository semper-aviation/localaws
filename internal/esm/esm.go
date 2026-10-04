// Package esm is Lambda's SQS event source mapping: poll a queue, invoke the
// function with a batch, delete what succeeded.
package esm

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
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

func (p *Poller) deliver(ctx context.Context, m Mapping, batch []sqs.Delivery) {
	records := make([]sqsRecord, 0, len(batch))
	for _, d := range batch {
		attrs := map[string]eventAttribute{}
		for name, a := range d.Attributes {
			attrs[name] = eventAttribute{StringValue: a.StringValue, BinaryValue: a.BinaryValue, StringListValues: []string{}, BinaryListValues: []string{}, DataType: a.DataType}
		}
		system := sqs.SystemAttributes(d.Message, []string{"All"}, p.Account)
		records = append(records, sqsRecord{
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
	}
	payload, _ := json.Marshal(map[string]any{"Records": records})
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
		return
	}
	if res.Failed() {
		p.retryLater(m, batch)
		return
	}

	failed := batchItemFailures(res.Payload)
	if len(failed) > 0 && !m.ReportBatchItemFailures {
		logx.Warnf(m.Function, "returned batchItemFailures for %d record(s), but its event source mapping does not enable ReportBatchItemFailures. "+
			"Lambda ignores the list and deletes the whole batch, so those records are NOT retried and never reach the DLQ.", len(failed))
		failed = nil
	}
	failedIDs := map[string]bool{}
	for _, id := range failed {
		failedIDs[id] = true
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

// batchItemFailures reads a partial-batch response; null and non-object
// responses mean "all succeeded", as in Lambda.
func batchItemFailures(payload []byte) []string {
	var resp struct {
		BatchItemFailures []struct {
			ItemIdentifier string `json:"itemIdentifier"`
		} `json:"batchItemFailures"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil
	}
	var ids []string
	for _, f := range resp.BatchItemFailures {
		if strings.TrimSpace(f.ItemIdentifier) != "" {
			ids = append(ids, f.ItemIdentifier)
		}
	}
	return ids
}
