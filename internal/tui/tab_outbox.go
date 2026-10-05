package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// outboxKinds are the kinds k steps through; "" is every kind.
var outboxKinds = []string{"", "mail", "slack", "sms", "push", "webhook"}

// outboxTab lists what the code tried to send: mail, Slack messages, SMS,
// push notifications and webhook posts.
type outboxTab struct{ kind string }

func (t *outboxTab) name() string  { return "Outbox" }
func (t *outboxTab) empty() string { return "Nothing captured yet." }

func (t *outboxTab) columns() []column {
	return []column{
		{title: "Time", width: 12},
		{title: "Kind", width: 7, tone: mutedTone},
		{title: "From", width: 14, flex: 2},
		{title: "To", width: 14, flex: 2},
		{title: "Subject", width: 16, flex: 4},
	}
}

func (t *outboxTab) caption(st *serverStatus) string {
	if t.kind == "" {
		return "all kinds"
	}
	if st == nil {
		return t.kind
	}
	return fmt.Sprintf("%s (%d)", t.kind, st.Outbox[t.kind])
}

func (t *outboxTab) fetch(*serverStatus) func(*client) ([]row, error) {
	kind := t.kind
	return func(c *client) ([]row, error) {
		items, err := c.outbox(kind, 200)
		if err != nil {
			return nil, err
		}
		rows := make([]row, len(items))
		for i, it := range items {
			rows[i] = row{id: it.ID, item: it, cells: []string{clock(it.At), it.Kind, it.From, strings.Join(it.To, ", "), it.Subject}}
		}
		return rows, nil
	}
}

func (t *outboxTab) open(r row) *detail {
	it := r.item.(outboxItem)
	return &detail{title: it.Kind + "  " + it.ID, row: r, load: func(c *client) (string, error) {
		full, err := c.outboxItem(it.ID)
		if err != nil {
			return "", err
		}
		return renderOutbox(full, c.base), nil
	}}
}

func renderOutbox(it outboxItem, base string) string {
	var d doc
	d.fields("ID", it.ID, "Kind", it.Kind, "At", stamp(it.At), "From", it.From, "To", strings.Join(it.To, ", "), "Subject", it.Subject)
	switch it.Kind {
	case "mail":
		renderMail(&d, it, base)
	case "slack":
		renderSlack(&d, it)
	}
	if len(it.Meta) > 0 {
		names := make([]string, 0, len(it.Meta))
		for name := range it.Meta {
			names = append(names, name)
		}
		slices.Sort(names)
		var pairs []string
		for _, name := range names {
			pairs = append(pairs, name, it.Meta[name])
		}
		d.section("Meta", fieldLines(pairs...))
	}
	d.section("Payload", prettyJSON(string(it.Payload)))
	return d.String()
}

type mailAddress struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

func (a mailAddress) String() string {
	if a.Name == "" {
		return a.Email
	}
	return a.Name + " <" + a.Email + ">"
}

// renderMail shows a SendGrid v3 mail the way a person reads it. Dynamic
// templates are rendered by SendGrid, so only their data is here.
func renderMail(d *doc, it outboxItem, base string) {
	var mail struct {
		TemplateID       string `json:"template_id"`
		Personalizations []struct {
			To                  []mailAddress   `json:"to"`
			Cc                  []mailAddress   `json:"cc"`
			Bcc                 []mailAddress   `json:"bcc"`
			DynamicTemplateData json.RawMessage `json:"dynamic_template_data"`
		} `json:"personalizations"`
		Content []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"content"`
	}
	if json.Unmarshal(it.Payload, &mail) != nil {
		return
	}
	var recipients, data []string
	for _, p := range mail.Personalizations {
		for _, list := range []struct {
			label string
			addrs []mailAddress
		}{{"to ", p.To}, {"cc ", p.Cc}, {"bcc", p.Bcc}} {
			for _, a := range list.addrs {
				recipients = append(recipients, styleMuted.Render(list.label)+" "+a.String())
			}
		}
		if len(p.DynamicTemplateData) > 0 {
			data = append(data, prettyJSON(string(p.DynamicTemplateData)))
		}
	}
	d.section("Recipients", strings.Join(recipients, "\n"))
	if mail.TemplateID != "" {
		d.section("Template", mail.TemplateID+styleMuted.Render("  (SendGrid renders it; only its data is here)"))
		d.section("Template data", strings.Join(data, "\n\n"))
	}
	for _, c := range mail.Content {
		switch c.Type {
		case "text/plain":
			d.section("Text", c.Value)
		case "text/html":
			d.section("HTML", fmt.Sprintf("%d bytes; open %s/_localaws/outbox/%s/html in a browser", len(c.Value), base, it.ID))
		}
	}
}

// renderSlack shows a chat.postMessage: its channel, text and the text of
// its header and section blocks.
func renderSlack(d *doc, it outboxItem) {
	var msg struct {
		Text   string            `json:"text"`
		Blocks []json.RawMessage `json:"blocks"`
	}
	if json.Unmarshal(it.Payload, &msg) != nil {
		return
	}
	d.fields("Channel", "#"+it.Meta["channel"])
	d.section("Text", msg.Text)
	var texts []string
	for _, raw := range msg.Blocks {
		// Decoded one at a time: block shapes vary, and one odd block
		// should not hide the rest.
		var block struct {
			Type string `json:"type"`
			Text struct {
				Text string `json:"text"`
			} `json:"text"`
			Fields []struct {
				Text string `json:"text"`
			} `json:"fields"`
		}
		if json.Unmarshal(raw, &block) != nil || (block.Type != "section" && block.Type != "header") {
			continue
		}
		if block.Text.Text != "" {
			texts = append(texts, block.Text.Text)
		}
		for _, f := range block.Fields {
			texts = append(texts, f.Text)
		}
	}
	if len(texts) > 0 {
		d.section("Blocks", strings.Join(texts, "\n\n"))
	}
}

func (t *outboxTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("k"), key.WithHelp("k", "next kind")), run: t.nextKind},
		{key: key.NewBinding(key.WithKeys("D"), key.WithHelp("D", "clear kind")), run: t.clear},
		{key: key.NewBinding(key.WithKeys("t"), key.WithHelp("t", "SMS status callback")), onItem: true, run: twilioStatus},
		{key: key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "mail event")), onItem: true, run: sendgridEvent},
	}
}

func (t *outboxTab) nextKind(m *Model, _ row) tea.Cmd {
	t.kind = outboxKinds[(slices.Index(outboxKinds, t.kind)+1)%len(outboxKinds)]
	return m.filtersChanged()
}

func (t *outboxTab) clear(m *Model, _ row) tea.Cmd {
	kind, what := t.kind, t.kind+" items"
	if kind == "" {
		what = "items of every kind"
	}
	return m.ask("Clear all captured "+what+"?", func(m *Model) tea.Cmd {
		return m.call("clearing…", func(c *client) resultMsg {
			if err := c.clearOutbox(kind); err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: "cleared " + what}
		})
	})
}

// twilioStatus sends the status callback Twilio would for a captured SMS.
func twilioStatus(m *Model, r row) tea.Cmd {
	it := r.item.(outboxItem)
	if it.Kind != "sms" {
		return m.say("t reports on an SMS; this is "+it.Kind, true)
	}
	m.openModal(newForm("Twilio status callback for "+it.Meta["sid"], "send", func(m *Model, f *form) (tea.Cmd, error) {
		return sendWebhook(m, webhookRequest{Provider: "twilio", Event: f.value(0), Ref: it.Meta["sid"]}), nil
	}).field("Status", "delivered", "queued, sent, delivered, undelivered, failed"))
	return nil
}

// sendgridEvent sends the event webhook SendGrid would for a captured mail.
func sendgridEvent(m *Model, r row) tea.Cmd {
	it := r.item.(outboxItem)
	if it.Kind != "mail" {
		return m.say("e reports on a mail; this is "+it.Kind, true)
	}
	m.openModal(newForm("SendGrid event for "+it.Subject, "send", func(m *Model, f *form) (tea.Cmd, error) {
		return sendWebhook(m, webhookRequest{Provider: "sendgrid", Event: f.value(0), Ref: it.ID}), nil
	}).field("Event", "delivered", "processed, delivered, deferred, bounce, dropped, open, click, spamreport, unsubscribe, group_unsubscribe"))
	return nil
}
