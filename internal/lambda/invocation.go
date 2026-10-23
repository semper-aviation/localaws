package lambda

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	maxLogLines      = 2000
	maxRecordedBytes = 64 * 1024
)

type invocation struct {
	id       string
	function string
	payload  []byte
	source   string
	enqueued time.Time
	done     chan struct{}
	once     sync.Once
	result   *Result
	onFinish func()

	mu       sync.Mutex
	started  time.Time
	finished time.Time
	timer    *time.Timer
	logs     []string
	dropped  int
	marks    int
	logged   chan struct{} // closed once both pumps read the runtime's log mark
}

func newInvocation(function string, payload []byte, source string) *invocation {
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	return &invocation{
		id:       requestID(),
		function: function,
		payload:  payload,
		source:   source,
		enqueued: time.Now(),
		done:     make(chan struct{}),
		logged:   make(chan struct{}),
	}
}

func (inv *invocation) short() string { return inv.id[:8] }

func (inv *invocation) start(timeout time.Duration, onTimeout func()) {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.started = time.Now()
	inv.timer = time.AfterFunc(timeout, onTimeout)
}

// finish records the result once; later calls (a late response after a
// timeout, say) are ignored and return false.
func (inv *invocation) finish(res *Result) bool {
	first := false
	inv.once.Do(func() {
		first = true
		inv.mu.Lock()
		if inv.timer != nil {
			inv.timer.Stop()
		}
		inv.finished = time.Now()
		if !inv.started.IsZero() {
			res.Duration = inv.finished.Sub(inv.started)
		}
		res.Logs = append([]string(nil), inv.logs...)
		inv.mu.Unlock()
		res.RequestID = inv.id
		inv.result = res
		close(inv.done)
		if inv.onFinish != nil {
			inv.onFinish()
		}
	})
	return first
}

// markLogged counts the runtime's log mark on one of stdout and stderr.
func (inv *invocation) markLogged() {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.marks++
	if inv.marks == 2 {
		close(inv.logged)
	}
}

func (inv *invocation) appendLog(line string) {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if len(inv.logs) >= maxLogLines {
		inv.dropped++
		return
	}
	inv.logs = append(inv.logs, line)
}

// Record is a snapshot of one invocation for the dashboard and CLI.
type Record struct {
	ID           string    `json:"id"`
	Function     string    `json:"function"`
	Source       string    `json:"source"`
	Status       string    `json:"status"`
	Enqueued     time.Time `json:"enqueued"`
	Started      time.Time `json:"started,omitempty"`
	DurationMS   int64     `json:"durationMs"`
	ErrorType    string    `json:"errorType,omitempty"`
	ErrorMessage string    `json:"errorMessage,omitempty"`
	Request      string    `json:"request"`
	Response     string    `json:"response,omitempty"`
	Logs         []string  `json:"logs"`
}

func (inv *invocation) record(withLogs bool) Record {
	inv.mu.Lock()
	r := Record{
		ID:       inv.id,
		Function: inv.function,
		Source:   inv.source,
		Enqueued: inv.enqueued,
		Started:  inv.started,
		Request:  clip(inv.payload),
		Status:   "queued",
	}
	if !inv.started.IsZero() {
		r.Status = "running"
		r.DurationMS = time.Since(inv.started).Milliseconds()
	}
	if withLogs {
		r.Logs = append([]string(nil), inv.logs...)
		if inv.dropped > 0 {
			r.Logs = append(r.Logs, fmt.Sprintf("… %d more lines not kept", inv.dropped))
		}
	}
	inv.mu.Unlock()
	select {
	case <-inv.done:
		res := inv.result
		r.DurationMS = res.Duration.Milliseconds()
		r.Response = clip(res.Payload)
		if res.Failed() {
			r.Status = "error"
			r.ErrorType = res.ErrorType
			r.ErrorMessage = res.ErrorMessage
		} else {
			r.Status = "ok"
		}
	default:
	}
	return r
}

func clip(b []byte) string {
	if len(b) > maxRecordedBytes {
		return string(b[:maxRecordedBytes]) + fmt.Sprintf("… (%d bytes)", len(b))
	}
	return string(b)
}

// entry is a live invocation or one restored from a previous run.
type entry interface {
	entryID() string
	functionName() string
	record(withLogs bool) Record
}

func (inv *invocation) entryID() string      { return inv.id }
func (inv *invocation) functionName() string { return inv.function }

type restored struct{ Record }

func (r restored) entryID() string      { return r.ID }
func (r restored) functionName() string { return r.Function }
func (r restored) record(withLogs bool) Record {
	out := r.Record
	if !withLogs {
		out.Logs = nil
	}
	return out
}

// History keeps the most recent invocations.
type History struct {
	mu      sync.Mutex
	max     int
	entries []entry
	// OnChange is called when an invocation finishes.
	OnChange func()
}

// NewHistory keeps up to max invocations.
func NewHistory(max int) *History { return &History{max: max} }

func (h *History) add(e entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = append(h.entries, e)
	if len(h.entries) > h.max {
		h.entries = h.entries[len(h.entries)-h.max:]
	}
}

func (h *History) changed() {
	if h.OnChange != nil {
		h.OnChange()
	}
}

func (h *History) snapshotEntries() []entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]entry(nil), h.entries...)
}

// List returns the newest invocations first, optionally for one function.
func (h *History) List(function string, limit int, withLogs bool) []Record {
	entries := h.snapshotEntries()
	var out []Record
	for i := len(entries) - 1; i >= 0; i-- {
		if function != "" && entries[i].functionName() != function {
			continue
		}
		out = append(out, entries[i].record(withLogs))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// find returns the newest invocation whose request ID is id or starts with
// it (8+ characters).
func (h *History) find(id string) (entry, bool) {
	entries := h.snapshotEntries()
	for i := len(entries) - 1; i >= 0; i-- {
		rid := entries[i].entryID()
		if len(id) >= 8 && len(rid) >= len(id) && rid[:len(id)] == id {
			return entries[i], true
		}
	}
	return nil, false
}

// Get returns one invocation by request ID (or a prefix of 8+ characters).
func (h *History) Get(id string) (Record, bool) {
	e, ok := h.find(id)
	if !ok {
		return Record{}, false
	}
	return e.record(true), true
}

var (
	// ErrInvocationNotFound is a request ID the history doesn't have.
	ErrInvocationNotFound = errors.New("invocation not found")
	// ErrRequestNotKept is an invocation whose full request is gone: a saved
	// invocation keeps only the first 64 KiB of a larger one (saving more
	// would bloat the state file that is rewritten on every invocation).
	ErrRequestNotKept = errors.New("only the first 64 KiB of this invocation's request was saved, so it can't be replayed; invoke the function with the full event instead")
)

// Payload returns an invocation's full request, for a replay.
func (h *History) Payload(id string) ([]byte, error) {
	e, ok := h.find(id)
	if !ok {
		return nil, ErrInvocationNotFound
	}
	if inv, live := e.(*invocation); live {
		return inv.payload, nil
	}
	// clip leaves a longer request over maxRecordedBytes, with a size suffix.
	request := e.record(false).Request
	if len(request) > maxRecordedBytes {
		return nil, ErrRequestNotKept
	}
	return []byte(request), nil
}

// persistedLogLines caps what a saved invocation keeps of its logs.
const persistedLogLines = 300

// Snapshot returns finished invocations for persistence.
func (h *History) Snapshot() any {
	var out []Record
	for _, e := range h.snapshotEntries() {
		r := e.record(true)
		if r.Status == "queued" || r.Status == "running" {
			continue
		}
		if len(r.Logs) > persistedLogLines {
			r.Logs = append(r.Logs[:persistedLogLines:persistedLogLines], fmt.Sprintf("… %d more lines not saved", len(r.Logs)-persistedLogLines))
		}
		out = append(out, r)
	}
	return out
}

// Restore loads invocations saved by Snapshot, ahead of any new ones.
func (h *History) Restore(raw []byte) error {
	var records []Record
	if err := json.Unmarshal(raw, &records); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	restoredEntries := make([]entry, 0, len(records)+len(h.entries))
	for _, r := range records {
		restoredEntries = append(restoredEntries, restored{r})
	}
	h.entries = append(restoredEntries, h.entries...)
	if len(h.entries) > h.max {
		h.entries = h.entries[len(h.entries)-h.max:]
	}
	return nil
}

// Reset forgets every invocation.
func (h *History) Reset() {
	h.mu.Lock()
	h.entries = nil
	h.mu.Unlock()
	h.changed()
}

func requestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
