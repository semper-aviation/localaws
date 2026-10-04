// Package state persists emulator state across restarts: each component is
// snapshotted to <dataDir>/state/<name>.json shortly after it changes, and
// restored when localaws starts.
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// Component is something whose state survives a restart.
type Component interface {
	Snapshot() any
	Restore(raw []byte) error
	Reset()
}

// Manager writes snapshots of changed components, debounced.
type Manager struct {
	dir   string
	mu    sync.Mutex
	comps map[string]Component
	dirty map[string]bool
	wake  chan struct{}
	stop  chan struct{}
	done  chan struct{}
}

const debounce = 300 * time.Millisecond

// New starts a manager writing under dir.
func New(dir string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	m := &Manager{
		dir:   dir,
		comps: map[string]Component{},
		dirty: map[string]bool{},
		wake:  make(chan struct{}, 1),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go m.loop()
	return m, nil
}

func (m *Manager) path(name string) string { return filepath.Join(m.dir, name+".json") }

// Register adds a component and restores its last snapshot, if any. A
// snapshot that no longer parses is set aside rather than blocking startup.
func (m *Manager) Register(name string, c Component) {
	m.mu.Lock()
	m.comps[name] = c
	m.mu.Unlock()
	raw, err := os.ReadFile(m.path(name))
	if err != nil {
		return
	}
	if err := c.Restore(raw); err != nil {
		aside := m.path(name) + ".unreadable"
		_ = os.Rename(m.path(name), aside)
		logx.Warnf("state", "could not restore %s (%v); moved the file to %s and started empty", name, err, aside)
	}
}

// Notifier returns the callback a component calls after it changes.
func (m *Manager) Notifier(name string) func() {
	return func() { m.Changed(name) }
}

// Changed marks a component for the next write.
func (m *Manager) Changed(name string) {
	m.mu.Lock()
	m.dirty[name] = true
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) loop() {
	defer close(m.done)
	for {
		select {
		case <-m.stop:
			m.flush()
			return
		case <-m.wake:
			select {
			case <-time.After(debounce):
			case <-m.stop:
			}
			m.flush()
		}
	}
}

func (m *Manager) flush() {
	m.mu.Lock()
	names := make([]string, 0, len(m.dirty))
	for name := range m.dirty {
		names = append(names, name)
	}
	m.dirty = map[string]bool{}
	comps := map[string]Component{}
	for _, name := range names {
		comps[name] = m.comps[name]
	}
	m.mu.Unlock()
	for _, name := range names {
		if err := m.write(name, comps[name]); err != nil {
			logx.Warnf("state", "saving %s: %v", name, err)
		}
	}
}

func (m *Manager) write(name string, c Component) error {
	if c == nil {
		return nil
	}
	raw, err := json.Marshal(c.Snapshot())
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.dir, "."+name+"-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), m.path(name))
}

// Close writes anything pending.
func (m *Manager) Close() {
	select {
	case <-m.stop:
	default:
		close(m.stop)
	}
	<-m.done
}

// Names lists registered components.
func (m *Manager) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.comps))
	for name := range m.comps {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Reset empties one component ("all" for every one) and its file.
func (m *Manager) Reset(name string) error {
	m.mu.Lock()
	targets := map[string]Component{}
	if name == "all" {
		for n, c := range m.comps {
			targets[n] = c
		}
	} else if c, ok := m.comps[name]; ok {
		targets[name] = c
	}
	m.mu.Unlock()
	if len(targets) == 0 {
		return fmt.Errorf("no component %q (have %v)", name, m.Names())
	}
	for n, c := range targets {
		c.Reset()
		_ = os.Remove(m.path(n))
	}
	return nil
}
