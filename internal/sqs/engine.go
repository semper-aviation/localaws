// Package sqs is an in-memory SQS: standard and FIFO queues, visibility
// timeouts, long polling, delay, deduplication and dead-letter redrive.
package sqs

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

const (
	maxMessageBytes  = 1024 * 1024 // raised from 256 KiB in August 2025
	dedupWindow      = 5 * time.Minute
	maxWait          = 20 * time.Second
	maxVisibility    = 12 * time.Hour
	maxDelay         = 15 * time.Minute
	purgeWindow      = 60 * time.Second
	defaultRetention = 4 * 24 * time.Hour
	// DefaultVisibilityTimeout is SQS's when a queue doesn't set one.
	DefaultVisibilityTimeout = 30 * time.Second
	// A repeat delete of a just-deleted message succeeds, as on SQS, until the
	// handle would have expired; tombstones are swept once there are this many.
	minTombstoneSweep = 1024
)

// Error is an SQS API error; Code is the JSON-protocol shape name.
type Error struct {
	Code      string
	QueryCode string
	Message   string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func errQueueMissing(name string) *Error {
	return &Error{"QueueDoesNotExist", "AWS.SimpleQueueService.NonExistentQueue", "The specified queue does not exist: " + name}
}

func errInvalid(msg string) *Error {
	return &Error{"InvalidParameterValue", "InvalidParameterValue", msg}
}

func errMissing(msg string) *Error {
	return &Error{"MissingParameter", "MissingParameter", msg}
}

// Attribute is a message attribute in the SDK's wire shape.
type Attribute struct {
	DataType    string  `json:"DataType"`
	StringValue *string `json:"StringValue,omitempty"`
	BinaryValue []byte  `json:"BinaryValue,omitempty"`
}

// QueueConfig is a queue's static configuration.
type QueueConfig struct {
	Name                      string
	Fifo                      bool
	VisibilityTimeout         time.Duration
	Delay                     time.Duration
	ContentBasedDeduplication bool
	DeadLetterQueue           string
	MaxReceiveCount           int
	// ReceiveMessageWait applies to a ReceiveMessage without WaitTimeSeconds.
	ReceiveMessageWait time.Duration
	// MaximumMessageSize in bytes; 0 is SQS's default, 1 MiB.
	MaximumMessageSize int
	// MessageRetention is reported, not enforced: messages never expire here.
	MessageRetention time.Duration
}

func (c QueueConfig) maxMessageSize() int {
	if c.MaximumMessageSize > 0 {
		return c.MaximumMessageSize
	}
	return maxMessageBytes
}

// Message is one stored message.
type Message struct {
	ID               string
	Body             string
	MD5OfBody        string
	Attributes       map[string]Attribute
	MD5OfAttributes  string
	SystemAttributes map[string]Attribute
	SentAt           time.Time
	VisibleAt        time.Time
	ReceiveCount     int
	FirstReceivedAt  time.Time
	ReceivedAt       time.Time // the receive that issued the current receipt handle
	GroupID          string
	DeduplicationID  string
	SequenceNumber   string
	DeadLetterSource string
	receipt          string
	handles          []string // every receipt handle issued for it, live in q.receipts
	deleted          bool
}

// Delivery is a received message plus its receipt handle.
type Delivery struct {
	Message
	ReceiptHandle string
}

type dedupEntry struct {
	messageID string
	sequence  string
	at        time.Time
}

type queue struct {
	cfg      QueueConfig
	created  time.Time
	purgedAt time.Time
	messages []*Message
	receipts map[string]*Message
	// tombstones are the handles that deleted a message, until they expire.
	tombstones map[string]time.Time
	sweepAt    int
	dedup      map[string]dedupEntry
	wake       chan struct{}
	notify     func()
}

// SendInput is one message to enqueue.
type SendInput struct {
	Body             string
	Delay            *time.Duration
	Attributes       map[string]Attribute
	SystemAttributes map[string]Attribute
	GroupID          string
	DeduplicationID  string
}

// SendOutput describes an enqueued (or deduplicated) message.
type SendOutput struct {
	MessageID       string
	MD5OfBody       string
	MD5OfAttributes string
	SequenceNumber  string
}

// Stats is a queue's current depth.
type Stats struct {
	Name                     string `json:"name"`
	URL                      string `json:"url"`
	Fifo                     bool   `json:"fifo"`
	Visible                  int    `json:"visible"`
	InFlight                 int    `json:"inFlight"`
	Delayed                  int    `json:"delayed"`
	DLQ                      string `json:"deadLetterQueue,omitempty"`
	MaxReceiveCount          int    `json:"maxReceiveCount,omitempty"`
	VisibilityTimeoutSeconds int    `json:"visibilityTimeoutSeconds"`
}

// Engine holds every queue.
type Engine struct {
	mu       sync.Mutex
	queues   map[string]*queue
	sequence uint64
	account  string
	region   string
	urlFor   func(string) string
	// OnChange is called after any change worth persisting.
	OnChange func()
}

// NewEngine returns an empty engine.
func NewEngine(account, region string, urlFor func(string) string) *Engine {
	return &Engine{queues: map[string]*queue{}, account: account, region: region, urlFor: urlFor}
}

// ARN returns the queue's ARN.
func (e *Engine) ARN(name string) string {
	return fmt.Sprintf("arn:aws:sqs:%s:%s:%s", e.region, e.account, name)
}

// URL returns the queue's URL.
func (e *Engine) URL(name string) string { return e.urlFor(name) }

// Create adds a queue (or returns the existing one unchanged). A zero
// VisibilityTimeout means SQS's default, 30 seconds.
func (e *Engine) Create(cfg QueueConfig) {
	if cfg.VisibilityTimeout == 0 {
		cfg.VisibilityTimeout = DefaultVisibilityTimeout
	}
	e.createExact(cfg)
}

// createExact creates the queue as configured: CreateQueue may set a
// VisibilityTimeout of 0.
func (e *Engine) createExact(cfg QueueConfig) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.createLocked(cfg)
}

func (e *Engine) createLocked(cfg QueueConfig) *queue {
	if q, ok := e.queues[cfg.Name]; ok {
		return q
	}
	if strings.HasSuffix(cfg.Name, ".fifo") {
		cfg.Fifo = true
	}
	q := &queue{
		cfg:        cfg,
		created:    time.Now(),
		receipts:   map[string]*Message{},
		tombstones: map[string]time.Time{},
		dedup:      map[string]dedupEntry{},
		wake:       make(chan struct{}),
		notify:     e.changed,
	}
	e.queues[cfg.Name] = q
	e.changed()
	return q
}

// Exists reports whether a queue exists.
func (e *Engine) Exists(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.queues[name]
	return ok
}

// Config returns a queue's configuration.
func (e *Engine) Config(name string) (QueueConfig, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return QueueConfig{}, false
	}
	return q.cfg, true
}

// Names lists every queue.
func (e *Engine) Names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.queues))
	for name := range e.queues {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DeleteQueue removes a queue.
func (e *Engine) DeleteQueue(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.queues[name]; !ok {
		return errQueueMissing(name)
	}
	delete(e.queues, name)
	e.changed()
	return nil
}

// Send enqueues a message.
func (e *Engine) Send(name string, in SendInput) (SendOutput, error) {
	if in.Body == "" {
		return SendOutput{}, errMissing("The request must contain the parameter MessageBody.")
	}
	if err := validateSend(in); err != nil {
		return SendOutput{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		logx.Warnf("sqs", "send to unknown queue %s (declare queues the stacks don't create in localaws.json extraQueues)", name)
		return SendOutput{}, errQueueMissing(name)
	}
	// Message attributes count toward the limit as well as the body.
	if limit := q.cfg.maxMessageSize(); messageSize(in.Body, in.Attributes) > limit {
		return SendOutput{}, errInvalid(fmt.Sprintf("One or more parameters are invalid. Reason: Message must be shorter than %d bytes.", limit))
	}
	now := time.Now()
	msg := &Message{
		ID:               newID(),
		Body:             in.Body,
		MD5OfBody:        md5Hex(in.Body),
		Attributes:       in.Attributes,
		MD5OfAttributes:  MD5OfAttributes(in.Attributes),
		SystemAttributes: in.SystemAttributes,
		SentAt:           now,
		VisibleAt:        now,
	}
	if q.cfg.Fifo {
		if in.GroupID == "" {
			return SendOutput{}, errMissing("The request must contain the parameter MessageGroupId.")
		}
		// Checked before deduplication so a refused send doesn't claim its id.
		if in.Delay != nil && *in.Delay > 0 {
			return SendOutput{}, errInvalid("Value for parameter DelaySeconds is invalid. Reason: The request include parameter that is not valid for this queue type.")
		}
		dedupID := in.DeduplicationID
		if dedupID == "" {
			if !q.cfg.ContentBasedDeduplication {
				return SendOutput{}, errInvalid("The queue should either have ContentBasedDeduplication enabled or MessageDeduplicationId provided explicitly")
			}
			sum := sha256.Sum256([]byte(in.Body))
			dedupID = hex.EncodeToString(sum[:])
		}
		for id, entry := range q.dedup {
			if now.Sub(entry.at) > dedupWindow {
				delete(q.dedup, id)
			}
		}
		if entry, dup := q.dedup[dedupID]; dup {
			return SendOutput{MessageID: entry.messageID, MD5OfBody: msg.MD5OfBody, MD5OfAttributes: msg.MD5OfAttributes, SequenceNumber: entry.sequence}, nil
		}
		e.sequence++
		msg.DeduplicationID = dedupID
		msg.SequenceNumber = fmt.Sprintf("%020d", e.sequence)
		q.dedup[dedupID] = dedupEntry{messageID: msg.ID, sequence: msg.SequenceNumber, at: now}
	} else if in.DeduplicationID != "" {
		return SendOutput{}, errInvalid("Value " + in.DeduplicationID + " for parameter MessageDeduplicationId is invalid. Reason: The request includes a parameter that is not valid for this queue type.")
	}
	// A standard queue keeps a group id too (fair queues) and reports it.
	msg.GroupID = in.GroupID
	delay := q.cfg.Delay
	if in.Delay != nil {
		delay = *in.Delay
	}
	msg.VisibleAt = now.Add(delay)
	q.messages = append(q.messages, msg)
	q.broadcast()
	return SendOutput{MessageID: msg.ID, MD5OfBody: msg.MD5OfBody, MD5OfAttributes: msg.MD5OfAttributes, SequenceNumber: msg.SequenceNumber}, nil
}

func (q *queue) broadcast() {
	close(q.wake)
	q.wake = make(chan struct{})
	if q.notify != nil {
		q.notify()
	}
}

// Receive returns up to max messages, waiting up to wait for one to arrive.
// visibility overrides the queue default when non-nil.
func (e *Engine) Receive(ctx context.Context, name string, max int, wait time.Duration, visibility *time.Duration) ([]Delivery, error) {
	if max <= 0 {
		max = 1
	}
	if max > 10 {
		return nil, errInvalid("Value for parameter MaxNumberOfMessages is invalid. Reason: Must be between 1 and 10.")
	}
	if wait > maxWait {
		wait = maxWait
	}
	deadline := time.Now().Add(wait)
	for {
		e.mu.Lock()
		q, ok := e.queues[name]
		if !ok {
			e.mu.Unlock()
			return nil, errQueueMissing(name)
		}
		deliveries := e.collectLocked(q, max, visibility)
		wake := q.wake
		e.mu.Unlock()
		if len(deliveries) > 0 {
			return deliveries, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil
		}
		// A visibility timeout or delay can expire without a send, so poll
		// on a short tick as well as waking on new messages.
		tick := 200 * time.Millisecond
		if remaining < tick {
			tick = remaining
		}
		timer := time.NewTimer(tick)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (e *Engine) collectLocked(q *queue, max int, visibility *time.Duration) []Delivery {
	now := time.Now()
	vt := q.cfg.VisibilityTimeout
	if visibility != nil {
		vt = *visibility
	}
	blocked := map[string]bool{}
	var out []Delivery
	for i := 0; i < len(q.messages) && len(out) < max; i++ {
		m := q.messages[i]
		if now.Before(m.VisibleAt) {
			if q.cfg.Fifo {
				blocked[m.GroupID] = true
			}
			continue
		}
		if q.cfg.Fifo && blocked[m.GroupID] {
			continue
		}
		if q.cfg.DeadLetterQueue != "" && q.cfg.MaxReceiveCount > 0 && m.ReceiveCount >= q.cfg.MaxReceiveCount {
			if dlq, ok := e.queues[q.cfg.DeadLetterQueue]; ok {
				q.messages = append(q.messages[:i], q.messages[i+1:]...)
				i--
				e.moveToDeadLetterLocked(q, dlq, m)
				continue
			}
		}
		m.ReceiveCount++
		if m.FirstReceivedAt.IsZero() {
			m.FirstReceivedAt = now
		}
		m.VisibleAt = now.Add(vt)
		m.ReceivedAt = now
		m.receipt = newReceipt()
		m.handles = append(m.handles, m.receipt)
		q.receipts[m.receipt] = m
		out = append(out, Delivery{Message: *m, ReceiptHandle: m.receipt})
	}
	if len(out) > 0 {
		e.changed()
	}
	return out
}

func (e *Engine) moveToDeadLetterLocked(source, dlq *queue, m *Message) {
	source.forget(m)
	moved := *m
	moved.VisibleAt = time.Now()
	moved.receipt = ""
	moved.DeadLetterSource = e.ARN(source.cfg.Name)
	if dlq.cfg.Fifo {
		e.sequence++
		moved.SequenceNumber = fmt.Sprintf("%020d", e.sequence)
	}
	m.deleted = true
	dlq.messages = append(dlq.messages, &moved)
	dlq.broadcast()
	logx.Warnf("sqs", "message %s moved from %s to dead-letter queue %s after %d receives", m.ID, source.cfg.Name, dlq.cfg.Name, m.ReceiveCount)
}

// DeleteMessage removes a received message.
func (e *Engine) DeleteMessage(name, receipt string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return errQueueMissing(name)
	}
	now := time.Now()
	m, ok := q.receipts[receipt]
	if !ok {
		if until, dead := q.tombstones[receipt]; dead && now.Before(until) {
			return nil
		}
		return errReceiptInvalid()
	}
	// A FIFO queue refuses a handle whose visibility timeout ran out, or that
	// a later receive replaced: honouring it would delete a message another
	// consumer holds and release its group out of order. A standard queue
	// still deletes with an old handle.
	if q.cfg.Fifo && (m.receipt != receipt || !now.Before(m.VisibleAt)) {
		return errInvalid("Value " + receipt + " for parameter ReceiptHandle is invalid. Reason: The receipt handle has expired.")
	}
	q.forget(m)
	q.bury(receipt, m.VisibleAt, now)
	m.deleted = true
	for i, candidate := range q.messages {
		if candidate == m {
			q.messages = append(q.messages[:i], q.messages[i+1:]...)
			break
		}
	}
	q.broadcast()
	return nil
}

func errReceiptInvalid() *Error {
	return &Error{"ReceiptHandleIsInvalid", "ReceiptHandleIsInvalid", "The input receipt handle is invalid."}
}

// forget drops every receipt handle issued for m, once m leaves the queue.
func (q *queue) forget(m *Message) {
	for _, h := range m.handles {
		delete(q.receipts, h)
	}
	m.handles = nil
}

// bury keeps the handle that deleted a message until its visibility timeout
// would have ended, so a repeat delete still succeeds, and sweeps expired
// tombstones once their count doubles.
func (q *queue) bury(receipt string, until, now time.Time) {
	if until.After(now) {
		q.tombstones[receipt] = until
	}
	if len(q.tombstones) < max(q.sweepAt, minTombstoneSweep) {
		return
	}
	for h, t := range q.tombstones {
		if !now.Before(t) {
			delete(q.tombstones, h)
		}
	}
	q.sweepAt = 2 * len(q.tombstones)
}

// ChangeVisibility resets an in-flight message's visibility timeout.
func (e *Engine) ChangeVisibility(name, receipt string, timeout time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return errQueueMissing(name)
	}
	now := time.Now()
	m, ok := q.receipts[receipt]
	if !ok {
		if until, dead := q.tombstones[receipt]; dead && now.Before(until) {
			return &Error{"MessageNotInflight", "AWS.SimpleQueueService.MessageNotInflight", "The message referred to isn't in flight."}
		}
		return errReceiptInvalid()
	}
	if m.deleted || m.receipt != receipt || !now.Before(m.VisibleAt) {
		return &Error{"MessageNotInflight", "AWS.SimpleQueueService.MessageNotInflight", "The message referred to isn't in flight."}
	}
	// The 12 hours run from the receive; extending doesn't restart them.
	// https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-visibility-timeout.html
	if elapsed := now.Sub(m.ReceivedAt).Truncate(time.Second); elapsed+timeout > maxVisibility {
		return errRange("VisibilityTimeout", int(timeout/time.Second), "Total VisibilityTimeout for the message is beyond the limit [43200 seconds]")
	}
	m.VisibleAt = now.Add(timeout)
	q.broadcast()
	return nil
}

// Purge drops every message in a queue.
func (e *Engine) Purge(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return errQueueMissing(name)
	}
	e.purgeLocked(q)
	return nil
}

// PurgeQueue is the API's purge, which SQS refuses within 60 seconds of the
// last one. (localaws's own `sqs purge` doesn't wait.)
func (e *Engine) PurgeQueue(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return errQueueMissing(name)
	}
	if time.Since(q.purgedAt) < purgeWindow {
		return &Error{"PurgeQueueInProgress", "AWS.SimpleQueueService.PurgeQueueInProgress", "Only one PurgeQueue operation on " + name + " is allowed every 60 seconds."}
	}
	q.purgedAt = time.Now()
	e.purgeLocked(q)
	return nil
}

func (e *Engine) purgeLocked(q *queue) {
	for _, m := range q.messages {
		m.deleted = true
	}
	q.messages = nil
	q.receipts = map[string]*Message{}
	q.tombstones = map[string]time.Time{}
	e.changed()
}

// SourcesOf lists the queues whose redrive policy names dlq.
func (e *Engine) SourcesOf(dlq string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var names []string
	for name, q := range e.queues {
		if q.cfg.DeadLetterQueue == dlq && name != dlq {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// RedriveResult is what a redrive moved, by destination queue, and how many
// messages it left in the dead-letter queue.
type RedriveResult struct {
	Moved map[string]int
	Left  int
}

// Redrive moves a dead-letter queue's messages back to the queues they were
// dead-lettered from (their DeadLetterQueueSourceArn), as SQS's redrive does,
// or every one to target when target is set. A message with no source (sent
// to the dead-letter queue directly) goes to fallback; it stays put when
// fallback is empty, as does one whose source queue no longer exists.
func (e *Engine) Redrive(dlqName, target, fallback string) (RedriveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	result := RedriveResult{Moved: map[string]int{}}
	dlq, ok := e.queues[dlqName]
	if !ok {
		return result, errQueueMissing(dlqName)
	}
	if target == dlqName {
		return result, errInvalid("The source queue and the destination queue must be different.")
	}
	if _, ok := e.queues[target]; target != "" && !ok {
		return result, errQueueMissing(target)
	}
	now := time.Now()
	var kept []*Message
	touched := map[*queue]bool{}
	for _, m := range dlq.messages {
		to := target
		if to == "" {
			to = lastSegment(m.DeadLetterSource, ":")
		}
		if to == "" {
			to = fallback
		}
		dest, ok := e.queues[to]
		if !ok || to == dlqName {
			kept = append(kept, m)
			continue
		}
		dlq.forget(m)
		restored := *m
		restored.ReceiveCount = 0
		restored.FirstReceivedAt = time.Time{}
		restored.VisibleAt = now
		restored.receipt = ""
		restored.DeadLetterSource = ""
		if dest.cfg.Fifo {
			e.sequence++
			restored.SequenceNumber = fmt.Sprintf("%020d", e.sequence)
		}
		dest.messages = append(dest.messages, &restored)
		m.deleted = true
		touched[dest] = true
		result.Moved[to]++
	}
	dlq.messages = kept
	result.Left = len(kept)
	for dest := range touched {
		dest.broadcast()
	}
	return result, nil
}

// Stats reports every queue's depth.
func (e *Engine) Stats() []Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Stats, 0, len(e.queues))
	for name, q := range e.queues {
		out = append(out, e.statsLocked(name, q))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Engine) statsLocked(name string, q *queue) Stats {
	now := time.Now()
	s := Stats{Name: name, URL: e.urlFor(name), Fifo: q.cfg.Fifo, DLQ: q.cfg.DeadLetterQueue, MaxReceiveCount: q.cfg.MaxReceiveCount, VisibilityTimeoutSeconds: int(q.cfg.VisibilityTimeout / time.Second)}
	for _, m := range q.messages {
		switch {
		case !now.Before(m.VisibleAt):
			s.Visible++
		case m.ReceiveCount > 0:
			s.InFlight++
		default:
			s.Delayed++
		}
	}
	return s
}

// Attributes returns every attribute GetQueueAttributes can report for a
// queue. FifoQueue and ContentBasedDeduplication exist only on FIFO queues.
func (e *Engine) Attributes(name string) (map[string]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return nil, errQueueMissing(name)
	}
	s := e.statsLocked(name, q)
	seconds := func(d time.Duration) string { return strconv.Itoa(int(d / time.Second)) }
	retention := q.cfg.MessageRetention
	if retention == 0 {
		retention = defaultRetention
	}
	attrs := map[string]string{
		"QueueArn":                              e.ARN(name),
		"ApproximateNumberOfMessages":           strconv.Itoa(s.Visible),
		"ApproximateNumberOfMessagesNotVisible": strconv.Itoa(s.InFlight),
		"ApproximateNumberOfMessagesDelayed":    strconv.Itoa(s.Delayed),
		"CreatedTimestamp":                      strconv.FormatInt(q.created.Unix(), 10),
		"LastModifiedTimestamp":                 strconv.FormatInt(q.created.Unix(), 10),
		"VisibilityTimeout":                     seconds(q.cfg.VisibilityTimeout),
		"DelaySeconds":                          seconds(q.cfg.Delay),
		"ReceiveMessageWaitTimeSeconds":         seconds(q.cfg.ReceiveMessageWait),
		"MaximumMessageSize":                    strconv.Itoa(q.cfg.maxMessageSize()),
		"MessageRetentionPeriod":                seconds(retention),
	}
	if q.cfg.Fifo {
		attrs["FifoQueue"] = "true"
		attrs["ContentBasedDeduplication"] = strconv.FormatBool(q.cfg.ContentBasedDeduplication)
	}
	if q.cfg.DeadLetterQueue != "" {
		attrs["RedrivePolicy"] = fmt.Sprintf(`{"deadLetterTargetArn":"%s","maxReceiveCount":%d}`, e.ARN(q.cfg.DeadLetterQueue), q.cfg.MaxReceiveCount)
	}
	return attrs, nil
}

// Peek returns copies of a queue's messages without receiving them.
func (e *Engine) Peek(name string, limit int) ([]Message, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.queues[name]
	if !ok {
		return nil, errQueueMissing(name)
	}
	var out []Message
	for _, m := range q.messages {
		if limit > 0 && len(out) >= limit {
			break
		}
		out = append(out, *m)
	}
	return out, nil
}

// MD5OfAttributes is SQS's digest of message attributes (sorted by name;
// each name, type and value length-prefixed, with a transport byte).
func MD5OfAttributes(attrs map[string]Attribute) string {
	if len(attrs) == 0 {
		return ""
	}
	names := make([]string, 0, len(attrs))
	for name := range attrs {
		names = append(names, name)
	}
	sort.Strings(names)
	h := md5.New()
	for _, name := range names {
		a := attrs[name]
		writePrefixed(h, []byte(name))
		writePrefixed(h, []byte(a.DataType))
		if strings.HasPrefix(a.DataType, "Binary") {
			h.Write([]byte{2})
			writePrefixed(h, a.BinaryValue)
		} else {
			h.Write([]byte{1})
			value := ""
			if a.StringValue != nil {
				value = *a.StringValue
			}
			writePrefixed(h, []byte(value))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writePrefixed(h hash.Hash, b []byte) {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(b)))
	h.Write(size[:])
	h.Write(b)
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewID returns a random UUID.
func NewID() string { return newID() }

func newReceipt() string {
	var b [48]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// AsError unwraps an *Error.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}
