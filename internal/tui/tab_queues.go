package tui

import (
	"errors"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// queuesTab lists the SQS queues and their message counts.
type queuesTab struct{}

// queueRow is a queue and whether another queue dead-letters into it,
// which is what makes redrive possible.
type queueRow struct {
	queueInfo
	deadLetter bool
}

func (queuesTab) name() string  { return "Queues" }
func (queuesTab) empty() string { return "No queues." }

func (queuesTab) columns() []column {
	return []column{
		{title: "Queue", width: 24, flex: 3},
		{title: "Visible", width: 7, right: true},
		{title: "In flight", width: 9, right: true},
		{title: "Delayed", width: 7, right: true},
		{title: "Dead-letter queue", width: 18, flex: 2, tone: mutedTone},
	}
}

func (queuesTab) fromStatus(st *serverStatus) []row {
	deadLetter := map[string]bool{}
	for _, q := range st.Queues {
		if q.DeadLetterQueue != "" {
			deadLetter[q.DeadLetterQueue] = true
		}
	}
	rows := make([]row, len(st.Queues))
	for i, q := range st.Queues {
		dlq := ""
		switch {
		case q.DeadLetterQueue != "":
			dlq = fmt.Sprintf("%s after %d", q.DeadLetterQueue, q.MaxReceiveCount)
		case deadLetter[q.Name]:
			dlq = "(is a dead-letter queue)"
		}
		rows[i] = row{
			id:    q.Name,
			item:  queueRow{q, deadLetter[q.Name]},
			cells: []string{q.Name, fmt.Sprint(q.Visible), fmt.Sprint(q.InFlight), fmt.Sprint(q.Delayed), dlq},
		}
	}
	return rows
}

// open peeks at the queue's messages, refreshing while it is open.
func (queuesTab) open(r row) *detail {
	q := r.item.(queueRow)
	return &detail{title: q.Name, row: r, load: func(c *client) (string, error) {
		msgs, err := c.peek(q.Name)
		if err != nil {
			return "", err
		}
		return renderQueue(q.queueInfo, msgs), nil
	}}
}

func renderQueue(q queueInfo, msgs []queueMessage) string {
	var d doc
	kind := "standard"
	if q.FIFO {
		kind = "FIFO"
	}
	dlq := ""
	if q.DeadLetterQueue != "" {
		dlq = fmt.Sprintf("%s after %s", q.DeadLetterQueue, plural(q.MaxReceiveCount, "receive"))
	}
	d.fields(
		"URL", q.URL,
		"Type", kind,
		"Visibility timeout", fmt.Sprintf("%ds", q.VisibilityTimeoutSeconds),
		"Dead-letter queue", dlq,
		"Messages", fmt.Sprintf("%d visible · %d in flight · %d delayed", q.Visible, q.InFlight, q.Delayed),
	)
	var body strings.Builder
	for _, msg := range msgs {
		state := "visible"
		if !msg.Visible {
			state = "in flight or delayed"
		}
		meta := []string{msg.ID, fmt.Sprintf("received %d×", msg.ReceiveCount), state, "sent " + clock(msg.SentAt)}
		if msg.GroupID != "" {
			meta = append(meta, "group "+msg.GroupID)
		}
		body.WriteString(styleMuted.Render(strings.Join(meta, " · ")) + "\n" + prettyJSON(msg.Body) + "\n\n")
	}
	d.section(fmt.Sprintf("Messages (%d shown)", len(msgs)), body.String())
	return d.String()
}

func (t queuesTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "send")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			m.openModal(sendForm(r.item.(queueRow).queueInfo))
			return nil
		}},
		{key: key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "peek")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			return m.openDetail(t.open(r))
		}},
		{key: key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "purge")), onItem: true, run: purge},
		{key: key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "redrive DLQ")), onItem: true, run: redrive},
	}
}

func sendForm(q queueInfo) *form {
	f := newForm("Send a message to "+q.Name, "send", func(m *Model, f *form) (tea.Cmd, error) {
		msg := sendRequest{Queue: q.Name, Body: f.text()}
		if strings.TrimSpace(msg.Body) == "" {
			return nil, errors.New("the body is empty")
		}
		if q.FIFO {
			msg.GroupID, msg.DedupID = f.value(0), f.value(1)
		}
		return m.call("sending to "+q.Name+"…", func(c *client) resultMsg {
			id, err := c.send(msg)
			if err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: "sent " + id + " to " + q.Name}
		}), nil
	})
	if q.FIFO {
		f.field("Message group ID", "localaws", "")
		f.field("Deduplication ID", randomID(), "")
	}
	return f.editor("Body", "{}")
}

func purge(m *Model, r row) tea.Cmd {
	name := r.item.(queueRow).Name
	return m.ask("Purge every message in "+name+"?", func(m *Model) tea.Cmd {
		return m.call("purging "+name+"…", func(c *client) resultMsg {
			if err := c.purge(name); err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: "purged " + name}
		})
	})
}

func redrive(m *Model, r row) tea.Cmd {
	q := r.item.(queueRow)
	if !q.deadLetter {
		return m.say(q.Name+" is not a dead-letter queue", true)
	}
	return m.call("redriving "+q.Name+"…", func(c *client) resultMsg {
		moved, to, err := c.redrive(q.Name)
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: fmt.Sprintf("moved %s to %s", plural(moved, "message"), to)}
	})
}
