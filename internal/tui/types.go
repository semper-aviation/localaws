package tui

import (
	"encoding/json"
	"time"
)

// The shapes below are what internal/server answers, declared again here
// rather than imported so the TUI depends only on the wire format. They
// hold just the fields the TUI shows; decoding skips the rest.

// serverStatus is the server's view of everything, polled every second.
type serverStatus struct {
	DataDir      string            `json:"dataDir"`
	Postgres     string            `json:"postgres"`
	Functions    []functionInfo    `json:"functions"`
	Queues       []queueInfo       `json:"queues"`
	Rules        []ruleInfo        `json:"rules"`
	Outbox       map[string]int    `json:"outbox"`
	HubSpotTypes map[string]int    `json:"hubspotTypes"`
	Hooks        []hookInfo        `json:"hooks"`
	Replay       []replayService   `json:"replay"`
	Components   []string          `json:"components"`
	Webhooks     map[string]string `json:"webhooks"`
	Egress       []egressHost      `json:"egress"`
}

// functionInfo is a Lambda function and what invokes it.
type functionInfo struct {
	Name           string   `json:"name"`
	Stack          string   `json:"stack"`
	Handler        string   `json:"handler"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	Concurrency    int      `json:"concurrency"`
	Disabled       bool     `json:"disabled"`
	FunctionURL    string   `json:"functionUrl"`
	Triggers       []string `json:"triggers"`
}

// queueInfo is an SQS queue and its message counts.
type queueInfo struct {
	Name                     string `json:"name"`
	URL                      string `json:"url"`
	FIFO                     bool   `json:"fifo"`
	Visible                  int    `json:"visible"`
	InFlight                 int    `json:"inFlight"`
	Delayed                  int    `json:"delayed"`
	DeadLetterQueue          string `json:"deadLetterQueue"`
	MaxReceiveCount          int    `json:"maxReceiveCount"`
	VisibilityTimeoutSeconds int    `json:"visibilityTimeoutSeconds"`
}

// ruleInfo is an EventBridge schedule or event-pattern rule.
type ruleInfo struct {
	Name     string    `json:"name"`
	Schedule string    `json:"schedule"`
	Enabled  bool      `json:"enabled"`
	NextRun  time.Time `json:"nextRun"`
	Targets  []string  `json:"targets"`
}

// hookInfo is a catch-all hook and what it answers.
type hookInfo struct {
	Name   string          `json:"name"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// replayService is a partner API that localaws records and plays back.
type replayService struct {
	Var        string `json:"var"`
	Upstream   string `json:"upstream"`
	Mode       string `json:"mode"`
	MatchBody  bool   `json:"matchBody"`
	Recordings int    `json:"recordings"`
}

// invocation is one run of a function. Lists leave Logs out.
type invocation struct {
	ID           string    `json:"id"`
	Function     string    `json:"function"`
	Source       string    `json:"source"`
	Status       string    `json:"status"`
	Enqueued     time.Time `json:"enqueued"`
	Started      time.Time `json:"started"`
	DurationMS   int64     `json:"durationMs"`
	ErrorType    string    `json:"errorType"`
	ErrorMessage string    `json:"errorMessage"`
	Request      string    `json:"request"`
	Response     string    `json:"response"`
	Logs         []string  `json:"logs"`
}

// invokeResult answers a synchronous invoke or a replay.
type invokeResult struct {
	RequestID string `json:"requestId"`
	Failed    bool   `json:"failed"`
}

// queueMessage is a message peeked from a queue.
type queueMessage struct {
	ID           string    `json:"id"`
	Body         string    `json:"body"`
	GroupID      string    `json:"groupId"`
	ReceiveCount int       `json:"receiveCount"`
	SentAt       time.Time `json:"sentAt"`
	Visible      bool      `json:"visible"`
}

// sendRequest is a message to put on a queue.
type sendRequest struct {
	Queue   string `json:"queue"`
	Body    string `json:"body"`
	GroupID string `json:"groupId,omitempty"`
	DedupID string `json:"dedupId,omitempty"`
}

// outboxItem is a captured mail, Slack message, SMS, push or webhook post.
// Lists leave Payload out.
type outboxItem struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	At      time.Time         `json:"at"`
	From    string            `json:"from"`
	To      []string          `json:"to"`
	Subject string            `json:"subject"`
	Meta    map[string]string `json:"meta"`
	Payload json.RawMessage   `json:"payload"`
}

// webhookRequest asks the server to sign and send a provider webhook to the
// local webhook function. Ref picks what it reports on: a PaymentIntent, an
// SMS SID or a mail ID.
type webhookRequest struct {
	Provider string `json:"provider"`
	Event    string `json:"event,omitempty"`
	Ref      string `json:"ref,omitempty"`
}

// webhookResult is the webhook function's answer.
type webhookResult struct {
	Function string `json:"function"`
	Status   int    `json:"status"`
	Response string `json:"response"`
	Event    string `json:"event"`
}

// hubspotObject is a CRM object in the local HubSpot.
type hubspotObject struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	Properties map[string]string `json:"properties"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
	Archived   bool              `json:"archived"`
}

// hubspotAssociation links two HubSpot objects.
type hubspotAssociation struct {
	FromType string `json:"fromType"`
	FromID   string `json:"fromId"`
	ToType   string `json:"toType"`
	ToID     string `json:"toId"`
	Types    []struct {
		Category string `json:"associationCategory"`
		TypeID   int    `json:"associationTypeId"`
	} `json:"types"`
}

// hubspotRecord is one object with its associations, and the objects they
// link it to (see tab_hubspot.go).
type hubspotRecord struct {
	Object       hubspotObject        `json:"object"`
	Associations []hubspotAssociation `json:"associations"`
	Links        []hubspotLink        `json:"links"`
}

// stripeIntent is a PaymentIntent in the local Stripe. Raw keeps the whole
// object for the detail view, since Stripe's shape is much wider than the
// fields listed here.
type stripeIntent struct {
	ID            string          `json:"id"`
	Amount        int64           `json:"amount"`
	Currency      string          `json:"currency"`
	Status        string          `json:"status"`
	CaptureMethod string          `json:"capture_method"`
	Created       int64           `json:"created"`
	Raw           json.RawMessage `json:"-"`
}
