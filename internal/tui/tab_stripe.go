package tui

import (
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// stripeTab lists the local Stripe's PaymentIntents.
type stripeTab struct{}

func (stripeTab) name() string  { return "Stripe" }
func (stripeTab) empty() string { return "No PaymentIntents yet." }

func (stripeTab) columns() []column {
	return []column{
		{title: "PaymentIntent", width: 20, flex: 2},
		{title: "Amount", width: 12, right: true},
		{title: "Currency", width: 8},
		{title: "Status", width: 16, flex: 1, tone: stripeTone},
		{title: "Capture", width: 9, tone: mutedTone},
		{title: "Created", width: 12},
	}
}

func (stripeTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		intents, err := c.stripeIntents()
		if err != nil {
			return nil, err
		}
		rows := make([]row, len(intents))
		for i, pi := range intents {
			rows[i] = row{id: pi.ID, item: pi, cells: []string{
				pi.ID, money(pi.Amount, pi.Currency), strings.ToUpper(pi.Currency), pi.Status, pi.CaptureMethod, clock(time.Unix(pi.Created, 0)),
			}}
		}
		return rows, nil
	}
}

func (stripeTab) open(r row) *detail {
	pi := r.item.(stripeIntent)
	var d doc
	d.fields("ID", pi.ID, "Amount", money(pi.Amount, pi.Currency)+" "+strings.ToUpper(pi.Currency), "Status", stripeTone(pi.Status).Render(pi.Status),
		"Capture", pi.CaptureMethod, "Created", stamp(time.Unix(pi.Created, 0)))
	d.section("PaymentIntent", prettyJSON(string(pi.Raw)))
	return &detail{title: pi.ID, row: r, body: d.String()}
}

func (stripeTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "send webhook")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			pi := r.item.(stripeIntent)
			m.openModal(newForm("Stripe webhook for "+pi.ID, "send", func(m *Model, f *form) (tea.Cmd, error) {
				return sendWebhook(m, webhookRequest{Provider: "stripe", Event: f.value(0), Ref: pi.ID}), nil
			}).field("Event type", stripeEvent(pi.Status), ""))
			return nil
		}},
	}
}

// stripeEvent is the event Stripe sends on reaching an intent's status.
func stripeEvent(status string) string {
	switch status {
	case "requires_capture":
		return "payment_intent.amount_capturable_updated"
	case "succeeded":
		return "payment_intent.succeeded"
	case "canceled":
		return "payment_intent.canceled"
	}
	return "payment_intent.created"
}
