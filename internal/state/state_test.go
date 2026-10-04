package state

import (
	"encoding/json"
	"os"
	"testing"
)

type counter struct{ N int }

func (c *counter) Snapshot() any            { return c }
func (c *counter) Restore(raw []byte) error { return json.Unmarshal(raw, c) }
func (c *counter) Reset()                   { c.N = 0 }

func TestManager(t *testing.T) {
	dir := t.TempDir()
	m, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &counter{}
	m.Register("counter", c)
	c.N = 7
	m.Changed("counter")
	m.Close()

	t.Run("restores what was saved", func(t *testing.T) {
		again, _ := New(dir)
		restored := &counter{}
		again.Register("counter", restored)
		again.Close()
		if restored.N != 7 {
			t.Fatalf("restored %d", restored.N)
		}
	})

	t.Run("reset empties the component and forgets the file", func(t *testing.T) {
		again, _ := New(dir)
		restored := &counter{}
		again.Register("counter", restored)
		if err := again.Reset("counter"); err != nil {
			t.Fatal(err)
		}
		again.Close()
		fresh, _ := New(dir)
		after := &counter{}
		fresh.Register("counter", after)
		fresh.Close()
		if restored.N != 0 || after.N != 0 {
			t.Fatalf("after reset %d / %d", restored.N, after.N)
		}
	})

	t.Run("an unreadable snapshot is set aside", func(t *testing.T) {
		bad := t.TempDir()
		m, _ := New(bad)
		c := &counter{}
		m.Register("counter", c)
		c.N = 1
		m.Changed("counter")
		m.Close()
		// Corrupt it, then start again.
		if err := os.WriteFile(bad+"/counter.json", []byte("{not json"), 0o644); err != nil {
			t.Fatal(err)
		}
		again, _ := New(bad)
		restored := &counter{}
		again.Register("counter", restored)
		again.Close()
		if _, err := os.Stat(bad + "/counter.json.unreadable"); restored.N != 0 || err != nil {
			t.Fatal("corrupt snapshot was not set aside")
		}
	})
}
