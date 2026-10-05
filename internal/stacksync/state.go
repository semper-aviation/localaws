package stacksync

import (
	"encoding/json"
	"slices"
	"sync"
)

// Link is the association a row of an association table stands for. TypeID
// 0 is a row with no type id.
type Link struct {
	From   string `json:"from"`
	To     string `json:"to"`
	TypeID int64  `json:"typeId,omitempty"`
}

// item is HubSpot → database work: an object to write to its tables, or a
// pair of objects whose association rows to bring in line.
type item struct {
	Key string `json:"key"`
	// Object
	Type  string   `json:"type,omitempty"`
	ID    string   `json:"id,omitempty"`
	Props []string `json:"props,omitempty"` // properties to write; all when Full
	Full  bool     `json:"full,omitempty"`
	// Association pair (a canonical order, so either side's change is one item)
	FromType string `json:"fromType,omitempty"`
	FromID   string `json:"fromId,omitempty"`
	ToType   string `json:"toType,omitempty"`
	ToID     string `json:"toId,omitempty"`
}

func (it *item) isObject() bool { return it.Type != "" }

func objectKey(typ, id string) string { return "o/" + typ + "/" + id }

func pairItem(aType, aID, bType, bID string) item {
	if aType > bType || (aType == bType && aID > bID) {
		aType, aID, bType, bID = bType, bID, aType, aID
	}
	return item{Key: "a/" + aType + "/" + aID + "/" + bType + "/" + bID, FromType: aType, FromID: aID, ToType: bType, ToID: bID}
}

// State is what the sync keeps across restarts: the HubSpot ids of the rows
// it has seen, which a DELETE in the change log no longer carries (it has
// only the row's StackSync uuid), and the HubSpot changes not yet written to
// the database.
type State struct {
	mu      sync.Mutex
	objects map[string]map[string]string // table → uuid → object id
	links   map[string]map[string]Link   // table → uuid → link
	queue   []string
	items   map[string]*item
	// reload is set by Reset: the maps are read from the tables again.
	reload   bool
	OnChange func()
}

// NewState returns an empty state.
func NewState() *State {
	return &State{objects: map[string]map[string]string{}, links: map[string]map[string]Link{}, items: map[string]*item{}}
}

func (s *State) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

func (s *State) objectID(table, uuid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[table][uuid]
}

func (s *State) setObjectID(table, uuid, id string) {
	s.mu.Lock()
	if s.objects[table] == nil {
		s.objects[table] = map[string]string{}
	}
	same := s.objects[table][uuid] == id
	s.objects[table][uuid] = id
	s.mu.Unlock()
	if !same {
		s.changed()
	}
}

func (s *State) forgetObject(table, uuid string) {
	s.mu.Lock()
	_, had := s.objects[table][uuid]
	delete(s.objects[table], uuid)
	s.mu.Unlock()
	if had {
		s.changed()
	}
}

func (s *State) link(table, uuid string) (Link, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[table][uuid]
	return l, ok
}

func (s *State) setLink(table, uuid string, l Link) {
	s.mu.Lock()
	if s.links[table] == nil {
		s.links[table] = map[string]Link{}
	}
	old, had := s.links[table][uuid]
	s.links[table][uuid] = l
	s.mu.Unlock()
	if !had || old != l {
		s.changed()
	}
}

func (s *State) forgetLink(table, uuid string) {
	s.mu.Lock()
	_, had := s.links[table][uuid]
	delete(s.links[table], uuid)
	s.mu.Unlock()
	if had {
		s.changed()
	}
}

// replaceObjects sets a table's ids to what the table holds, keeping the
// entries in keep (rows with a change still to be processed).
func (s *State) replaceObjects(table string, rows map[string]string, keep map[string]bool) {
	s.mu.Lock()
	for uuid, id := range s.objects[table] {
		if _, ok := rows[uuid]; !ok && keep[uuid] {
			rows[uuid] = id
		}
	}
	s.objects[table] = rows
	s.mu.Unlock()
	s.changed()
}

func (s *State) replaceLinks(table string, rows map[string]Link, keep map[string]bool) {
	s.mu.Lock()
	for uuid, l := range s.links[table] {
		if _, ok := rows[uuid]; !ok && keep[uuid] {
			rows[uuid] = l
		}
	}
	s.links[table] = rows
	s.mu.Unlock()
	s.changed()
}

// enqueue adds HubSpot → database work, merging it into the same object's or
// pair's waiting item.
func (s *State) enqueue(it item) {
	s.mu.Lock()
	if have, ok := s.items[it.Key]; ok {
		have.Full = have.Full || it.Full
		for _, p := range it.Props {
			if !slices.Contains(have.Props, p) {
				have.Props = append(have.Props, p)
			}
		}
	} else {
		cp := it
		s.items[it.Key] = &cp
		s.queue = append(s.queue, it.Key)
	}
	s.mu.Unlock()
	s.changed()
}

// take removes and returns the waiting items, in order, that ready allows.
func (s *State) take(ready func(key string) bool) []item {
	s.mu.Lock()
	var out []item
	kept := s.queue[:0]
	for _, key := range s.queue {
		if ready(key) {
			out = append(out, *s.items[key])
			delete(s.items, key)
			continue
		}
		kept = append(kept, key)
	}
	s.queue = kept
	s.mu.Unlock()
	if len(out) > 0 {
		s.changed()
	}
	return out
}

func (s *State) queued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

func (s *State) needsReload() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	reload := s.reload
	s.reload = false
	return reload
}

type snapshot struct {
	Objects map[string]map[string]string `json:"objects"`
	Links   map[string]map[string]Link   `json:"links"`
	Queue   []item                       `json:"queue"`
}

// Snapshot persists the id maps and the waiting HubSpot changes.
func (s *State) Snapshot() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := snapshot{Objects: map[string]map[string]string{}, Links: map[string]map[string]Link{}, Queue: []item{}}
	for table, m := range s.objects {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		snap.Objects[table] = cp
	}
	for table, m := range s.links {
		cp := make(map[string]Link, len(m))
		for k, v := range m {
			cp[k] = v
		}
		snap.Links[table] = cp
	}
	for _, key := range s.queue {
		it := *s.items[key]
		it.Props = append([]string(nil), it.Props...)
		snap.Queue = append(snap.Queue, it)
	}
	return snap
}

// Restore loads a snapshot.
func (s *State) Restore(raw []byte) error {
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for table, m := range snap.Objects {
		if m != nil {
			s.objects[table] = m
		}
	}
	for table, m := range snap.Links {
		if m != nil {
			s.links[table] = m
		}
	}
	for _, it := range snap.Queue {
		if _, ok := s.items[it.Key]; ok || it.Key == "" {
			continue
		}
		cp := it
		s.items[it.Key] = &cp
		s.queue = append(s.queue, it.Key)
	}
	return nil
}

// Reset forgets everything; a running sync reads the ids from the tables
// again.
func (s *State) Reset() {
	s.mu.Lock()
	s.objects, s.links, s.items, s.queue = map[string]map[string]string{}, map[string]map[string]Link{}, map[string]*item{}, nil
	s.reload = true
	s.mu.Unlock()
	s.changed()
}
