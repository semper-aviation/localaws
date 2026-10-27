package tui

import (
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// inboxTab lists the mail in the local Nylas, and composes inbound email:
// each message is stored there and announced to the Nylas webhook function
// with a signed message.created, as a real arrival would be.
type inboxTab struct{}

// inboxMessage is a message as /_localaws/api/nylas/messages lists it.
type inboxMessage struct {
	ID          string             `json:"id"`
	GrantID     string             `json:"grant_id"`
	ThreadID    string             `json:"thread_id"`
	Mailbox     string             `json:"mailbox"`
	Subject     string             `json:"subject"`
	From        []inboxParticipant `json:"from"`
	To          []inboxParticipant `json:"to"`
	Cc          []inboxParticipant `json:"cc"`
	Date        int64              `json:"date"`
	Folders     []string           `json:"folders"`
	Snippet     string             `json:"snippet"`
	Body        string             `json:"body"`
	Attachments []struct {
		ID          string `json:"id"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		Size        int    `json:"size"`
	} `json:"attachments"`
	Unread   bool              `json:"unread"`
	Starred  bool              `json:"starred"`
	Metadata map[string]string `json:"metadata"`
	Headers  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
	Deliveries []inboxDelivery `json:"deliveries"`
}

type inboxParticipant struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// inboxDelivery is a notification sent about a message.
type inboxDelivery struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Function   string    `json:"function"`
	Status     int       `json:"status"`
	Response   string    `json:"response"`
	Invocation string    `json:"invocation"`
	Error      string    `json:"error"`
}

// inboxCompose asks the server to put a message in a mailbox.
type inboxCompose struct {
	From             string            `json:"from,omitempty"`
	To               []string          `json:"to,omitempty"`
	Subject          string            `json:"subject,omitempty"`
	Body             string            `json:"body,omitempty"`
	HTML             bool              `json:"html,omitempty"`
	Folder           string            `json:"folder,omitempty"`
	InReplyTo        string            `json:"inReplyTo,omitempty"`
	Attachments      []inboxAttachment `json:"attachments,omitempty"`
	DelaySeconds     float64           `json:"delaySeconds,omitempty"`
	Truncated        bool              `json:"truncated,omitempty"`
	ReadAfterSeconds float64           `json:"readAfterSeconds,omitempty"`
	NoWebhook        bool              `json:"noWebhook,omitempty"`
}

type inboxAttachment struct {
	Filename string `json:"filename"`
	Content  []byte `json:"content"`
}

// inboxResult is what composing, updating or re-announcing answers.
type inboxResult struct {
	Message   inboxMessage   `json:"message"`
	Delivery  *inboxDelivery `json:"delivery"`
	Scheduled bool           `json:"scheduled"`
}

func (c *client) inboxMessages() ([]inboxMessage, error) {
	var out []inboxMessage
	err := c.call(http.MethodGet, "/nylas/messages?limit=200", nil, &out, pollTimeout)
	return out, err
}

func (c *client) inboxMessage(id string) (inboxMessage, error) {
	var out inboxMessage
	err := c.call(http.MethodGet, "/nylas/messages/"+url.PathEscape(id), nil, &out, pollTimeout)
	return out, err
}

func (c *client) composeMail(req inboxCompose) (inboxResult, error) {
	var out inboxResult
	err := c.call(http.MethodPost, "/nylas/messages", req, &out, actionTimeout)
	return out, err
}

func (c *client) updateMail(id string, unread bool) (inboxResult, error) {
	var out inboxResult
	err := c.call(http.MethodPost, "/nylas/messages/"+url.PathEscape(id)+"/update", map[string]bool{"unread": unread}, &out, actionTimeout)
	return out, err
}

func (c *client) announceMail(id, event string) (inboxResult, error) {
	var out inboxResult
	err := c.call(http.MethodPost, "/nylas/messages/"+url.PathEscape(id)+"/webhook", map[string]string{"event": event}, &out, actionTimeout)
	return out, err
}

func (inboxTab) name() string { return "Inbox" }
func (inboxTab) empty() string {
	return "No mail in the local Nylas yet. Press c to compose an inbound email."
}

func (inboxTab) columns() []column {
	return []column{
		{title: "Time", width: 12},
		{title: "Mailbox", width: 14, flex: 2},
		{title: "Folder", width: 7, tone: mutedTone},
		{title: "From", width: 14, flex: 2},
		{title: "Subject", width: 16, flex: 4},
		{title: "Att", width: 3, right: true},
		{title: "Webhook", width: 8, tone: httpTone},
	}
}

func (inboxTab) fetch(*serverStatus) func(*client) ([]row, error) {
	return func(c *client) ([]row, error) {
		messages, err := c.inboxMessages()
		if err != nil {
			return nil, err
		}
		rows := make([]row, len(messages))
		for i, m := range messages {
			subject := m.Subject
			if m.Unread {
				subject = "● " + subject
			}
			rows[i] = row{id: m.ID, item: m, cells: []string{
				clock(time.Unix(m.Date, 0)), m.Mailbox, strings.Join(m.Folders, ","), people(m.From), subject,
				orDash(attachmentCount(m)), lastDelivery(m),
			}}
		}
		return rows, nil
	}
}

func attachmentCount(m inboxMessage) string {
	if len(m.Attachments) == 0 {
		return ""
	}
	return strconv.Itoa(len(m.Attachments))
}

// lastDelivery is the newest notification's status: the code the function
// answered, "failed" when it could not be sent, "—" before any.
func lastDelivery(m inboxMessage) string {
	if len(m.Deliveries) == 0 {
		return "—"
	}
	d := m.Deliveries[len(m.Deliveries)-1]
	if d.Error != "" {
		return "failed"
	}
	return strconv.Itoa(d.Status)
}

func people(list []inboxParticipant) string {
	var out []string
	for _, p := range list {
		if p.Name != "" {
			out = append(out, p.Name+" <"+p.Email+">")
		} else {
			out = append(out, p.Email)
		}
	}
	return strings.Join(out, ", ")
}

func (inboxTab) open(r row) *detail {
	m := r.item.(inboxMessage)
	return &detail{title: "mail  " + m.ID, row: r, load: func(c *client) (string, error) {
		full, err := c.inboxMessage(m.ID)
		if err != nil {
			return "", err
		}
		return renderInbox(full), nil
	}}
}

func renderInbox(m inboxMessage) string {
	var d doc
	read := "read"
	if m.Unread {
		read = "unread"
	}
	d.fields("ID", m.ID, "Mailbox", m.Mailbox+"  "+styleMuted.Render(m.GrantID), "Thread", m.ThreadID, "Date", stamp(time.Unix(m.Date, 0)),
		"Folders", strings.Join(m.Folders, ", ")+"  "+styleMuted.Render(read), "From", people(m.From), "To", people(m.To), "Cc", people(m.Cc), "Subject", m.Subject)
	d.section("Body", bodyText(m.Body))
	var files []string
	for _, a := range m.Attachments {
		files = append(files, fmt.Sprintf("%s  %s  %d B  %s", a.Filename, a.ContentType, a.Size, styleMuted.Render(a.ID)))
	}
	d.section("Attachments", strings.Join(files, "\n"))
	var meta []string
	for _, k := range slices.Sorted(maps.Keys(m.Metadata)) {
		meta = append(meta, k+": "+m.Metadata[k])
	}
	d.section("Metadata", strings.Join(meta, "\n"))
	var headers []string
	for _, h := range m.Headers {
		headers = append(headers, h.Name+": "+h.Value)
	}
	d.section("Headers", strings.Join(headers, "\n"))
	var sends []string
	for _, x := range m.Deliveries {
		line := clock(x.At) + "  " + x.Event + "  "
		if x.Error != "" {
			line += styleErr.Render(x.Error)
		} else {
			line += x.Function + " → " + httpTone(strconv.Itoa(x.Status)).Render(strconv.Itoa(x.Status))
			if x.Invocation != "" {
				line += "  " + styleMuted.Render("invocation "+short(x.Invocation))
			}
		}
		sends = append(sends, line)
	}
	d.section("Webhooks", strings.Join(sends, "\n"))
	if n := len(m.Deliveries); n > 0 && m.Deliveries[n-1].Response != "" {
		d.section("Last answer", prettyJSON(m.Deliveries[n-1].Response))
	}
	return d.String()
}

var (
	blockEnd = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|tr|h[1-6])>`)
	anyTag   = regexp.MustCompile(`(?s)<[^>]*>`)
)

// bodyText is an HTML body as readable text.
func bodyText(body string) string {
	text := strings.ReplaceAll(body, "\n", "")
	text = blockEnd.ReplaceAllString(text, "\n")
	return strings.TrimSpace(html.UnescapeString(anyTag.ReplaceAllString(text, "")))
}

func (inboxTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "compose inbound")), run: composeInbound},
		{key: key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "follow-up in thread")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			return composeReply(m, r.item.(inboxMessage), "")
		}},
		{key: key.NewBinding(key.WithKeys("o"), key.WithHelp("o", "mailbox reply (SENT)")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			return composeReply(m, r.item.(inboxMessage), "SENT")
		}},
		{key: key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "toggle read")), onItem: true, run: toggleRead},
		{key: key.NewBinding(key.WithKeys("w"), key.WithHelp("w", "resend webhook")), onItem: true, run: resendMail},
		{key: key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "open invocation")), onItem: true, run: func(m *Model, r row) tea.Cmd {
			msg := r.item.(inboxMessage)
			for i := len(msg.Deliveries) - 1; i >= 0; i-- {
				if d := msg.Deliveries[i]; d.Invocation != "" {
					return m.jumpToInvocation(d.Invocation, d.Function)
				}
			}
			return m.say("no webhook of this message reached a function yet", true)
		}},
	}
}

const optionsHint = "delay=2 read-after=30 truncated html no-webhook"

// composeInbound asks for a new inbound email.
func composeInbound(m *Model, _ row) tea.Cmd {
	f := newForm("Compose an inbound email", "send", func(m *Model, f *form) (tea.Cmd, error) {
		req := inboxCompose{To: []string{f.value(0)}, From: f.value(1), Subject: f.value(2), Folder: f.value(4), Body: f.text()}
		if req.To[0] == "" || req.From == "" {
			return nil, errors.New("to (the inbox) and from are required")
		}
		if err := applyMailOptions(&req, f.value(3), f.value(5)); err != nil {
			return nil, err
		}
		return sendMail(m, req), nil
	}).field("To (the inbox)", "", "ops@yourcompany.test").
		field("From", "", "Jane Flyer <jane@example.com>").
		field("Subject", "", "").
		field("Attach (file paths, comma-separated)", "", "~/Downloads/itinerary.pdf").
		field("Folder", "INBOX", "").
		field("Options", "", optionsHint).
		editor("Body (plain text, or HTML with the html option)", "")
	f.focusOn(0)
	m.openModal(f)
	return nil
}

// composeReply asks for a message in the thread of msg: from the other side,
// or the mailbox's own reply filed in folder (SENT).
func composeReply(m *Model, msg inboxMessage, folder string) tea.Cmd {
	title, fromHint := "Follow-up in "+msg.Subject, "the other side of the thread"
	if folder != "" {
		title, fromHint = "Mailbox reply to "+msg.Subject+" (filed in "+folder+")", msg.Mailbox
	}
	f := newForm(title, "send", func(m *Model, f *form) (tea.Cmd, error) {
		req := inboxCompose{InReplyTo: msg.ID, From: f.value(0), Folder: folder, Body: f.text()}
		if err := applyMailOptions(&req, f.value(1), f.value(2)); err != nil {
			return nil, err
		}
		return sendMail(m, req), nil
	}).field("From", "", fromHint).
		field("Attach (file paths, comma-separated)", "", "").
		field("Options", "", optionsHint).
		editor("Body", "")
	m.openModal(f)
	return nil
}

// applyMailOptions reads the attachment paths and the options field.
func applyMailOptions(req *inboxCompose, attach, options string) error {
	for _, path := range strings.Split(attach, ",") {
		if path = strings.TrimSpace(path); path == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			if home, err := os.UserHomeDir(); err == nil {
				path = filepath.Join(home, rest)
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("attach: %w", err)
		}
		req.Attachments = append(req.Attachments, inboxAttachment{Filename: filepath.Base(path), Content: raw})
	}
	for _, opt := range strings.Fields(options) {
		name, value, _ := strings.Cut(opt, "=")
		seconds := func() (float64, error) {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("%s needs a number of seconds", name)
			}
			return n, nil
		}
		var err error
		switch name {
		case "delay":
			req.DelaySeconds, err = seconds()
		case "read-after":
			req.ReadAfterSeconds, err = seconds()
		case "truncated":
			req.Truncated = true
		case "html":
			req.HTML = true
		case "no-webhook":
			req.NoWebhook = true
		default:
			err = fmt.Errorf("unknown option %q (have %s)", name, optionsHint)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// sendMail stores the message and shows what the webhook function answered.
func sendMail(m *Model, req inboxCompose) tea.Cmd {
	return m.call("delivering the email…", func(c *client) resultMsg {
		res, err := c.composeMail(req)
		if err != nil {
			return resultMsg{err: err}
		}
		return mailResult("stored "+res.Message.ID, res)
	})
}

// mailResult reports a notification's outcome in the status line and, when
// one was sent, opens the function's answer.
func mailResult(what string, res inboxResult) resultMsg {
	switch {
	case res.Scheduled:
		return resultMsg{text: what + "; the webhook follows after the delay"}
	case res.Delivery == nil:
		return resultMsg{text: what + " (no webhook)"}
	case res.Delivery.Error != "":
		return resultMsg{text: what + ", but the webhook was not sent: " + res.Delivery.Error, failed: true}
	}
	d := res.Delivery
	code := strconv.Itoa(d.Status)
	summary := fmt.Sprintf("%s → %s %s", d.Event, d.Function, code)
	var b doc
	b.fields("Message", res.Message.ID, "Mailbox", res.Message.Mailbox, "Thread", res.Message.ThreadID, "Event", d.Event,
		"Function", d.Function, "Status", httpTone(code).Render(code), "Invocation", d.Invocation)
	b.section("Response", prettyJSON(d.Response))
	return resultMsg{text: what + "; " + summary, failed: d.Status >= 400, showTitle: "mail " + summary, showBody: b.String()}
}

func toggleRead(m *Model, r row) tea.Cmd {
	msg := r.item.(inboxMessage)
	return m.call("updating "+msg.ID+"…", func(c *client) resultMsg {
		res, err := c.updateMail(msg.ID, !msg.Unread)
		if err != nil {
			return resultMsg{err: err}
		}
		state := "read"
		if res.Message.Unread {
			state = "unread"
		}
		return mailResult("marked "+state, res)
	})
}

func resendMail(m *Model, r row) tea.Cmd {
	msg := r.item.(inboxMessage)
	m.openModal(newForm("Resend a webhook for "+msg.ID, "send", func(m *Model, f *form) (tea.Cmd, error) {
		event := f.value(0)
		return m.call("sending "+event+"…", func(c *client) resultMsg {
			res, err := c.announceMail(msg.ID, event)
			if err != nil {
				return resultMsg{err: err}
			}
			return mailResult("sent", res)
		}), nil
	}).field("Event", "message.created", "message.created, message.updated, message.created.truncated"))
	return nil
}
