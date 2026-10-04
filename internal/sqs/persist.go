package sqs

import (
	"encoding/json"
	"time"
)

type queueSnapshot struct {
	Config   QueueConfig `json:"config"`
	Messages []Message   `json:"messages"`
	// Dedup keeps a FIFO queue's deduplication window across a restart.
	Dedup map[string]dedupSnapshot `json:"dedup,omitempty"`
}

type dedupSnapshot struct {
	MessageID string    `json:"messageId"`
	Sequence  string    `json:"sequence"`
	At        time.Time `json:"at"`
}

type engineSnapshot struct {
	Sequence uint64          `json:"sequence"`
	Queues   []queueSnapshot `json:"queues"`
}

func (e *Engine) changed() {
	if e.OnChange != nil {
		e.OnChange()
	}
}

// Snapshot returns every queue and its messages.
func (e *Engine) Snapshot() any {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap := engineSnapshot{Sequence: e.sequence}
	for _, q := range e.queues {
		qs := queueSnapshot{Config: q.cfg}
		for _, m := range q.messages {
			qs.Messages = append(qs.Messages, *m)
		}
		for id, entry := range q.dedup {
			if qs.Dedup == nil {
				qs.Dedup = map[string]dedupSnapshot{}
			}
			qs.Dedup[id] = dedupSnapshot{MessageID: entry.messageID, Sequence: entry.sequence, At: entry.at}
		}
		snap.Queues = append(snap.Queues, qs)
	}
	return snap
}

// Restore loads messages saved by Snapshot. Queues the manifest already
// created keep their current configuration. A message that was in flight
// becomes visible: whoever held its receipt handle went away with the
// previous process, as if its visibility timeout had expired.
func (e *Engine) Restore(raw []byte) error {
	var snap engineSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if snap.Sequence > e.sequence {
		e.sequence = snap.Sequence
	}
	now := time.Now()
	for _, qs := range snap.Queues {
		q := e.createLocked(qs.Config)
		q.messages = nil
		q.receipts = map[string]*Message{}
		q.tombstones = map[string]time.Time{}
		for id, entry := range qs.Dedup {
			if now.Sub(entry.At) <= dedupWindow {
				q.dedup[id] = dedupEntry{messageID: entry.MessageID, sequence: entry.Sequence, at: entry.At}
			}
		}
		for i := range qs.Messages {
			m := qs.Messages[i]
			if m.ReceiveCount > 0 && m.VisibleAt.After(now) {
				m.VisibleAt = now
			}
			q.messages = append(q.messages, &m)
		}
	}
	return nil
}

// Reset drops every message; queues stay.
func (e *Engine) Reset() {
	e.mu.Lock()
	for _, q := range e.queues {
		for _, m := range q.messages {
			m.deleted = true
		}
		q.messages = nil
		q.receipts = map[string]*Message{}
		q.tombstones = map[string]time.Time{}
		q.dedup = map[string]dedupEntry{}
	}
	e.mu.Unlock()
	e.changed()
}
