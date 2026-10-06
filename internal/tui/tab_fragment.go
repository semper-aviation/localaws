package tui

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// fragmentSummary is GET /_localaws/api/fragment.
type fragmentSummary struct {
	Invoices []struct {
		ID              string            `json:"id"`
		Version         int64             `json:"version"`
		Created         string            `json:"created"`
		Modified        string            `json:"modified"`
		Tags            map[string]string `json:"tags"`
		LineItems       int               `json:"lineItems"`
		Payments        int               `json:"payments"`
		PayinsExpected  string            `json:"payinsExpected"`
		PayinsActual    string            `json:"payinsActual"`
		PayoutsExpected string            `json:"payoutsExpected"`
		PayoutsActual   string            `json:"payoutsActual"`
		NetActual       string            `json:"netActual"`
		Parties         []struct {
			ExternalID   string `json:"externalId"`
			NetRemaining string `json:"netRemaining"`
		} `json:"parties"`
	} `json:"invoices"`
	Transactions []struct {
		ID          string            `json:"id"`
		ExternalID  string            `json:"externalId"`
		Account     string            `json:"account"`
		Amount      string            `json:"amount"`
		Unallocated string            `json:"unallocated"`
		Posted      string            `json:"posted"`
		Version     int64             `json:"version"`
		Invoices    []string          `json:"invoices"`
		Tags        map[string]string `json:"tags"`
	} `json:"transactions"`
	Accounts []struct {
		ExternalID string `json:"external_id"`
	} `json:"accounts"`
}

func (c *client) fragment() (fragmentSummary, error) {
	var out fragmentSummary
	err := c.call(http.MethodGet, "/fragment", nil, &out, pollTimeout)
	return out, err
}

type fragmentPayin struct {
	Account      string            `json:"account"`
	Amount       int64             `json:"amount"`
	Method       string            `json:"method"`
	ReceivedFrom string            `json:"receivedFrom,omitempty"`
	Tags         map[string]string `json:"tags,omitempty"`
	InvoiceID    string            `json:"invoiceId,omitempty"`
	User         string            `json:"user,omitempty"`
}

func (c *client) fragmentPayin(p fragmentPayin) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(http.MethodPost, "/fragment/payins", p, &out, actionTimeout)
	return out, err
}

// fragmentTab lists the Fragment fake's invoices, then its transactions.
type fragmentTab struct{}

func (fragmentTab) name() string { return "Fragment" }
func (fragmentTab) empty() string {
	return "No Fragment invoices or transactions. Press p when a payment should arrive."
}

func (fragmentTab) columns() []column {
	return []column{
		{title: "Kind", width: 8, tone: mutedTone},
		{title: "ID", width: 22, flex: 2},
		{title: "Amount", width: 12, right: true},
		{title: "Open", width: 12, right: true},
		{title: "Parties / account", width: 24, flex: 3},
		{title: "Tags", width: 20, flex: 2, tone: mutedTone},
	}
}

// usd shows minor units as dollars.
func usd(s string) string {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return s
	}
	return money(n, "usd")
}

func tagLine(tags map[string]string) string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + tags[k]
	}
	return strings.Join(parts, " ")
}

func (fragmentTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		f, err := c.fragment()
		if err != nil {
			return nil, err
		}
		var rows []row
		for _, inv := range f.Invoices {
			var parties []string
			for _, p := range inv.Parties {
				parties = append(parties, p.ExternalID+" "+usd(p.NetRemaining))
			}
			rows = append(rows, row{id: "invoice:" + inv.ID, item: f, cells: []string{
				"invoice", inv.ID, usd(inv.PayinsExpected), usd(inv.NetActual), strings.Join(parties, ", "), tagLine(inv.Tags),
			}})
		}
		for _, tx := range f.Transactions {
			open := ""
			if tx.Unallocated != "0" {
				open = usd(tx.Unallocated)
			}
			rows = append(rows, row{id: "transaction:" + tx.ID, item: f, cells: []string{
				"payment", tx.ExternalID, usd(tx.Amount), open, tx.Account, tagLine(tx.Tags),
			}})
		}
		return rows, nil
	}
}

func (fragmentTab) open(r row) *detail {
	f := r.item.(fragmentSummary)
	kind, id, _ := strings.Cut(r.id, ":")
	var d doc
	if kind == "invoice" {
		for _, inv := range f.Invoices {
			if inv.ID != id {
				continue
			}
			d.fields("Invoice", inv.ID, "Version", fmt.Sprint(inv.Version), "Created", inv.Created, "Modified", inv.Modified,
				"Payins", usd(inv.PayinsExpected)+" expected, "+usd(inv.PayinsActual)+" paid",
				"Payouts", usd(inv.PayoutsExpected)+" expected, "+usd(inv.PayoutsActual)+" paid",
				"Held", usd(inv.NetActual), "Line items", fmt.Sprint(inv.LineItems), "Payments", fmt.Sprint(inv.Payments))
			var parties strings.Builder
			for _, p := range inv.Parties {
				fmt.Fprintf(&parties, "%-28s %s\n", p.ExternalID, usd(p.NetRemaining))
			}
			d.section("What each party still owes (negative: is owed)", parties.String())
			d.section("Tags", tagLine(inv.Tags))
		}
	} else {
		for _, tx := range f.Transactions {
			if tx.ID != id {
				continue
			}
			d.fields("External id", tx.ExternalID, "Fragment id", tx.ID, "Account", tx.Account, "Amount", usd(tx.Amount),
				"Unallocated", usd(tx.Unallocated), "Posted", tx.Posted, "Version", fmt.Sprint(tx.Version), "Invoices", strings.Join(tx.Invoices, ", "))
			d.section("Tags", tagLine(tx.Tags))
		}
	}
	return &detail{title: id, row: r, body: d.String()}
}

func (fragmentTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "payment arrives")), run: func(m *Model, _ row) tea.Cmd {
			m.openModal(newForm("A payment arrives", "record", func(m *Model, f *form) (tea.Cmd, error) {
				dollars, err := strconv.ParseFloat(f.value(1), 64)
				if err != nil || dollars <= 0 {
					return nil, fmt.Errorf("amount must be a positive number of dollars")
				}
				p := fragmentPayin{Account: f.value(0), Amount: int64(math.Round(dollars * 100)), Method: f.value(2),
					ReceivedFrom: f.value(3), InvoiceID: f.value(5), User: f.value(6)}
				if b := f.value(4); b != "" {
					p.Tags = map[string]string{"brokerage_id": b}
				}
				return m.call("recording the payment…", func(c *client) resultMsg {
					raw, err := c.fragmentPayin(p)
					if err != nil {
						return resultMsg{err: err}
					}
					var tx struct {
						ExternalID string `json:"external_id"`
					}
					_ = json.Unmarshal(raw, &tx)
					return resultMsg{text: "recorded " + tx.ExternalID, showTitle: tx.ExternalID, showBody: prettyJSON(string(raw))}
				}), nil
			}).
				field("Account", "", "flyer_sweep_<client>, shared_flyer_sweep_<n>, operator_refunds_<company>").
				field("Amount (USD)", "1000.00", "").
				field("Method", "Wire", "Wire, ACH or RTP").
				field("Received from", "", "the sender's name, if the bank gave one").
				field("brokerage_id tag", "", "lists it among the brokerage's unrecognized payments").
				field("Allocate to invoice", "", "empty: it arrives unrecognized").
				field("Paid by", "", "the invoice party paying, e.g. the client"))
			return nil
		}},
	}
}
