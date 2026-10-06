package tui

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// increaseSummary is GET /_localaws/api/increase.
type increaseSummary struct {
	Accounts []struct {
		ID             string   `json:"id"`
		Name           string   `json:"name"`
		Current        int64    `json:"currentBalance"`
		Available      int64    `json:"availableBalance"`
		AccountNumbers []string `json:"accountNumbers"`
	} `json:"accounts"`
	Transfers []struct {
		ID           string `json:"id"`
		Type         string `json:"type"`
		Status       string `json:"status"`
		Amount       int64  `json:"amount"`
		AccountID    string `json:"accountId"`
		Created      string `json:"createdAt"`
		Counterparty string `json:"counterparty"`
	} `json:"transfers"`
}

func (c *client) increase() (increaseSummary, error) {
	var out increaseSummary
	err := c.call(http.MethodGet, "/increase", nil, &out, pollTimeout)
	return out, err
}

// increaseTab lists the Increase fake's accounts, then its transfers.
type increaseTab struct{}

func (increaseTab) name() string { return "Increase" }
func (increaseTab) empty() string {
	return "No Increase accounts or transfers. Seed accounts under increase in localaws.json."
}

func (increaseTab) columns() []column {
	return []column{
		{title: "Kind", width: 10, tone: mutedTone},
		{title: "ID", width: 24, flex: 3},
		{title: "Status / name", width: 18, flex: 2},
		{title: "Amount / current", width: 14, right: true},
		{title: "Available", width: 12, right: true},
		{title: "To / from", width: 20, flex: 2, tone: mutedTone},
	}
}

func (increaseTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		inc, err := c.increase()
		if err != nil {
			return nil, err
		}
		var rows []row
		for _, a := range inc.Accounts {
			rows = append(rows, row{id: "account:" + a.ID, item: inc, cells: []string{"account", a.ID, a.Name, money(a.Current, "usd"), money(a.Available, "usd"), strings.Join(a.AccountNumbers, ", ")}})
		}
		for _, t := range inc.Transfers {
			kind := strings.TrimSuffix(strings.ReplaceAll(strings.ReplaceAll(t.Type, "real_time_payments", "rtp"), "inbound_", "in "), "_transfer")
			rows = append(rows, row{id: "transfer:" + t.ID, item: inc, cells: []string{kind, t.ID, t.Status, money(t.Amount, "usd"), "", t.Counterparty}})
		}
		return rows, nil
	}
}

func (increaseTab) open(r row) *detail {
	inc := r.item.(increaseSummary)
	_, id, _ := strings.Cut(r.id, ":")
	var d doc
	for _, a := range inc.Accounts {
		if a.ID == id {
			d.fields("Account", a.ID, "Name", a.Name, "Current balance", money(a.Current, "usd"), "Available balance", money(a.Available, "usd"), "Account numbers", strings.Join(a.AccountNumbers, ", "))
		}
	}
	for _, t := range inc.Transfers {
		if t.ID == id {
			d.fields("Transfer", t.ID, "Type", t.Type, "Status", t.Status, "Amount", money(t.Amount, "usd"), "Account", t.AccountID, "To / from", t.Counterparty, "Created", t.Created)
		}
	}
	return &detail{title: id, row: r, body: d.String()}
}

func (increaseTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "money arrives")), run: func(m *Model, r row) tea.Cmd {
			account := ""
			if kind, id, _ := strings.Cut(r.id, ":"); kind == "account" {
				account = id
			}
			m.openModal(newForm("Money arrives at Increase", "send", func(m *Model, f *form) (tea.Cmd, error) {
				dollars, err := strconv.ParseFloat(f.value(1), 64)
				if err != nil || dollars <= 0 {
					return nil, fmt.Errorf("amount must be a positive number of dollars")
				}
				body := map[string]any{"accountId": f.value(0), "amount": int64(math.Round(dollars * 100)), "method": f.value(2), "sender": f.value(3)}
				return m.call("sending the payment…", func(c *client) resultMsg {
					var out json.RawMessage
					if err := c.call(http.MethodPost, "/increase/inbound", body, &out, actionTimeout); err != nil {
						return resultMsg{err: err}
					}
					return resultMsg{text: "money arrived at " + f.value(0), showTitle: "inbound transfer", showBody: prettyJSON(string(out))}
				}), nil
			}).
				field("Account", account, "the account id (select an account row first to fill it)").
				field("Amount (USD)", "1000.00", "").
				field("Rail", "wire", "wire, ach or rtp").
				field("Sender", "ACME HOLDINGS LLC", "the originator the bank reports"))
			return nil
		}},
	}
}
