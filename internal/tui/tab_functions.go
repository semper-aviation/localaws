package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// functionsTab lists every function and what triggers it.
type functionsTab struct{}

func (functionsTab) name() string  { return "Functions" }
func (functionsTab) empty() string { return "The manifest has no functions." }

func (functionsTab) columns() []column {
	return []column{
		{title: "Function", width: 24, flex: 2},
		{title: "Triggers", width: 20, flex: 3, tone: mutedTone},
		{title: "Timeout", width: 7, right: true},
	}
}

func (functionsTab) fromStatus(st *serverStatus) []row {
	rows := make([]row, len(st.Functions))
	for i, f := range st.Functions {
		name := f.Name
		if f.Disabled {
			name += " (disabled)"
		}
		rows[i] = row{id: f.Name, item: f, cells: []string{name, orDash(strings.Join(f.Triggers, ", ")), fmt.Sprintf("%ds", f.TimeoutSeconds)}}
	}
	return rows
}

func (functionsTab) open(r row) *detail {
	f := r.item.(functionInfo)
	var d doc
	disabled := ""
	if f.Disabled {
		disabled = "yes"
	}
	d.fields(
		"Name", f.Name,
		"Stack", f.Stack,
		"Handler", f.Handler,
		"Timeout", fmt.Sprintf("%ds", f.TimeoutSeconds),
		"Concurrency", fmt.Sprint(f.Concurrency),
		"Disabled", disabled,
		"Function URL", f.FunctionURL,
	)
	d.section("Triggers", strings.Join(f.Triggers, "\n"))
	return &detail{title: f.Name, row: r, body: d.String()}
}

func (functionsTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "invoke")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			m.openModal(invokeForm(r.item.(functionInfo).Name, false))
			return nil
		}},
		{key: key.NewBinding(key.WithKeys("I"), key.WithHelp("I", "invoke async")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			m.openModal(invokeForm(r.item.(functionInfo).Name, true))
			return nil
		}},
		{key: key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "send webhook")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			name := r.item.(functionInfo).Name
			provider, ok := webhookProvider(m.status, name)
			if !ok {
				return m.say(name+" does not receive any provider's webhooks (localaws.json webhooks)", true)
			}
			if !knownProvider(provider) {
				return m.say("the TUI cannot send "+provider+" webhooks, only "+providerNames(), true)
			}
			m.openModal(webhookForm(provider))
			return nil
		}},
	}
}

func invokeForm(function string, async bool) *form {
	title := "Invoke " + function
	if async {
		title += " (async: Event invocation, retried on failure)"
	}
	return newForm(title, "invoke", func(m *Model, f *form) (tea.Cmd, error) {
		payload := strings.TrimSpace(f.text())
		if payload == "" {
			payload = "{}"
		}
		if !json.Valid([]byte(payload)) {
			return nil, errors.New("the event is not valid JSON")
		}
		return invoke(m, function, json.RawMessage(payload), async), nil
	}).editor("Event (JSON)", "{}")
}

func invoke(m *Model, function string, payload json.RawMessage, async bool) tea.Cmd {
	if async {
		return m.call("queueing an event for "+function+"…", func(c *client) resultMsg {
			since := time.Now()
			if _, err := c.invoke(function, payload, true); err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: "queued an event for " + function, jump: newestInvocation(c, function, since), jumpFunction: function}
		})
	}
	return m.call("invoking "+function+"…", func(c *client) resultMsg {
		res, err := c.invoke(function, payload, false)
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: "invoked " + function + outcome(res.Failed), failed: res.Failed, jump: res.RequestID, jumpFunction: function}
	})
}

// newestInvocation finds the invocation an async invoke started. The server
// answers before its goroutine records the invocation, so this looks a few
// times; "" if it never shows up.
func newestInvocation(c *client, function string, since time.Time) string {
	for range 10 {
		list, err := c.invocations(function, 1)
		if err == nil && len(list) > 0 && !list[0].Enqueued.Before(since) {
			return list[0].ID
		}
		time.Sleep(100 * time.Millisecond)
	}
	return ""
}

// webhookProviders are the providers /api/webhooks/send signs for, with the
// event each sends when none is given.
var webhookProviders = []struct{ name, event, ref string }{
	{"stripe", "payment_intent.succeeded", "PaymentIntent ID (empty: the newest)"},
	{"twilio", "delivered", "SMS SID (empty: the newest SMS)"},
	{"sendgrid", "delivered", "mail ID (empty: the newest mail)"},
	{"persona", "inquiry.completed", ""},
	{"cko", "payment_approved", ""},
	{"nylas", "message.created", ""},
}

// webhookProvider is the provider whose webhooks a function receives, as
// localaws.json's webhooks section configures it.
func webhookProvider(st *serverStatus, function string) (string, bool) {
	if st == nil {
		return "", false
	}
	for provider, name := range st.Webhooks {
		if name == function {
			return provider, true
		}
	}
	return "", false
}

func providerNames() string {
	names := make([]string, 0, len(webhookProviders))
	for _, p := range webhookProviders {
		names = append(names, p.name)
	}
	return strings.Join(names, ", ")
}

// knownProvider reports whether the TUI can send provider's webhooks.
func knownProvider(provider string) bool {
	for _, p := range webhookProviders {
		if p.name == provider {
			return true
		}
	}
	return false
}

// webhookForm asks for the event type and, for providers that report on a
// captured object, which one.
func webhookForm(provider string) *form {
	f := newForm("Send a signed "+provider+" webhook", "send", func(m *Model, f *form) (tea.Cmd, error) {
		req := webhookRequest{Provider: provider, Event: f.value(0)}
		if len(f.inputs) > 1 {
			req.Ref = f.value(1)
		}
		return sendWebhook(m, req), nil
	})
	for _, p := range webhookProviders {
		if p.name == provider {
			f.field("Event type", p.event, "")
			if p.ref != "" {
				f.field("Ref", "", p.ref)
			}
		}
	}
	return f
}

// sendWebhook posts a signed provider webhook and shows the function's
// answer.
func sendWebhook(m *Model, req webhookRequest) tea.Cmd {
	return m.call("sending a "+req.Provider+" webhook…", func(c *client) resultMsg {
		res, err := c.sendWebhook(req)
		if err != nil {
			return resultMsg{err: err}
		}
		code := fmt.Sprint(res.Status)
		summary := fmt.Sprintf("%s %s → %s", req.Provider, res.Event, code)
		var d doc
		d.fields("Function", res.Function, "Event", res.Event, "Ref", req.Ref, "Status", httpTone(code).Render(code))
		d.section("Response", prettyJSON(res.Response))
		return resultMsg{text: summary, failed: res.Status >= 400, showTitle: "webhook " + summary, showBody: d.String()}
	})
}
