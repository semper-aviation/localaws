// Package outbox keeps what the code tried to send to the outside world —
// email, Slack messages, SMS, push notifications, webhook posts — so it can
// be inspected instead of reaching real people.
package outbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"maps"
	"sync"
	"time"
)

// Kinds of captured message.
const (
	Mail    = "mail"
	Slack   = "slack"
	SMS     = "sms"
	Push    = "push"
	Webhook = "webhook"
)

// Item is one captured message. From/To/Subject summarise it for lists;
// Payload is the request as the code sent it.
type Item struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	At      time.Time         `json:"at"`
	From    string            `json:"from,omitempty"`
	To      []string          `json:"to,omitempty"`
	Subject string            `json:"subject,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
	Payload json.RawMessage   `json:"payload"`
}

// Store holds the newest items of each kind.
type Store struct {
	mu       sync.Mutex
	items    []Item
	perKind  int
	OnChange func()
}

// New keeps up to perKind items of each kind.
func New(perKind int) *Store { return &Store{perKind: perKind} }

// NewID returns a random hex id.
func NewID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Add stores an item, filling in its ID and time. It keeps its own copy of
// Meta, so the caller's map is never shared with readers.
func (s *Store) Add(item Item) Item {
	item.Meta = maps.Clone(item.Meta)
	if item.ID == "" {
		item.ID = NewID(11)
	}
	if item.At.IsZero() {
		item.At = time.Now()
	}
	if len(item.Payload) == 0 {
		item.Payload = json.RawMessage("null")
	}
	s.mu.Lock()
	s.items = append(s.items, item)
	s.trimLocked(item.Kind)
	s.mu.Unlock()
	s.changed()
	return item
}

func (s *Store) trimLocked(kind string) {
	count := 0
	for _, it := range s.items {
		if it.Kind == kind {
			count++
		}
	}
	for i := 0; count > s.perKind && i < len(s.items); {
		if s.items[i].Kind == kind {
			s.items = append(s.items[:i], s.items[i+1:]...)
			count--
			continue
		}
		i++
	}
}

// Update replaces an item's metadata (a delivery status, say). It writes a
// new map rather than changing the old one: List, Get, Find and Snapshot hand
// out items sharing their Meta, which callers read (and encode) unlocked.
func (s *Store) Update(id string, meta map[string]string) {
	s.mu.Lock()
	for i := range s.items {
		if s.items[i].ID == id {
			updated := make(map[string]string, len(s.items[i].Meta)+len(meta))
			maps.Copy(updated, s.items[i].Meta)
			maps.Copy(updated, meta)
			s.items[i].Meta = updated
		}
	}
	s.mu.Unlock()
	s.changed()
}

// List returns items newest first, for one kind or all ("").
func (s *Store) List(kind string, limit int) []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Item
	for i := len(s.items) - 1; i >= 0; i-- {
		if kind != "" && s.items[i].Kind != kind {
			continue
		}
		out = append(out, s.items[i])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Get returns one item.
func (s *Store) Get(id string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.items) - 1; i >= 0; i-- {
		if s.items[i].ID == id {
			return s.items[i], true
		}
	}
	return Item{}, false
}

// Find returns the newest item of a kind matching ref: "latest" (or ""), its
// ID, or the value of the metadata field key (a Twilio SID, say). Only that
// field is compared, so an account SID or channel name never stands in for a
// message's own id.
func (s *Store) Find(kind, ref, key string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.items) - 1; i >= 0; i-- {
		it := s.items[i]
		if it.Kind != kind {
			continue
		}
		if ref == "" || ref == "latest" || it.ID == ref || (key != "" && it.Meta[key] == ref) {
			return it, true
		}
	}
	return Item{}, false
}

// Clear drops items of one kind, or all ("").
func (s *Store) Clear(kind string) {
	s.mu.Lock()
	kept := s.items[:0]
	for _, it := range s.items {
		if kind != "" && it.Kind != kind {
			kept = append(kept, it)
		}
	}
	s.items = kept
	s.mu.Unlock()
	s.changed()
}

// Counts returns how many items of each kind are held.
func (s *Store) Counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, it := range s.items {
		out[it.Kind]++
	}
	return out
}

func (s *Store) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// Snapshot returns every item.
func (s *Store) Snapshot() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Item(nil), s.items...)
}

// Restore loads items saved by Snapshot.
func (s *Store) Restore(raw []byte) error {
	var items []Item
	if err := json.Unmarshal(raw, &items); err != nil {
		return err
	}
	s.mu.Lock()
	s.items = append(items, s.items...)
	s.mu.Unlock()
	return nil
}

// Reset drops everything.
func (s *Store) Reset() { s.Clear("") }
