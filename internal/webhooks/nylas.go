package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// nylasEvent is the notification to send: the body given, else one about
// the local Nylas's message req.Ref names (the newest for "" or "latest").
func (s *Sender) nylasEvent(req Request) ([]byte, string, error) {
	event := orDefault(req.Event, "message.created")
	if len(req.Body) > 0 {
		return req.Body, event, nil
	}
	if s.Nylas == nil {
		return nil, "", errors.New("no local Nylas to report on; pass --body with the notification")
	}
	m, ok := s.Nylas.Find(req.Ref)
	if !ok {
		if req.Ref == "" || req.Ref == "latest" {
			return nil, "", errors.New("the local Nylas has no message yet; compose one with `localaws email send` or pass --body")
		}
		return nil, "", fmt.Errorf("no message %s in the local Nylas", req.Ref)
	}
	raw, err := json.Marshal(s.Nylas.Notify(event, m, time.Now()))
	return raw, event, err
}

// recordNylas keeps a Nylas notification in the outbox and on the message
// it is about, with the function's answer.
func (s *Sender) recordNylas(body []byte, res Result) {
	var n struct {
		ID   string `json:"id"`
		Data struct {
			Object struct {
				ID      string `json:"id"`
				GrantID string `json:"grant_id"`
				Subject string `json:"subject"`
			} `json:"object"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &n)
	object := n.Data.Object
	item := s.Outbox.Add(outbox.Item{
		Kind:    outbox.Webhook,
		From:    "nylas",
		To:      []string{res.Function},
		Subject: strings.TrimSpace(res.Event + " " + object.Subject),
		Meta: map[string]string{
			"provider":   "nylas",
			"event":      res.Event,
			"function":   res.Function,
			"status":     strconv.Itoa(res.Status),
			"invocation": res.Invocation,
			"webhookId":  n.ID,
			"messageId":  object.ID,
			"grantId":    object.GrantID,
		},
		Payload: body,
	})
	if s.Nylas != nil && object.ID != "" {
		s.Nylas.AddDelivery(object.ID, nylas.Delivery{
			Event: res.Event, WebhookID: n.ID, Function: res.Function, Status: res.Status,
			Response: res.Response, Invocation: res.Invocation, OutboxID: item.ID,
		})
	}
}

// nylasActions are the Events tab's Nylas actions: an email arriving, as
// the Inbox tab composes it, and a notification about a stored message.
func (s *Sender) nylasActions() []Action {
	if s.Nylas == nil {
		return nil
	}
	mailbox := Field{Name: "to", Label: "To (the inbox)", Help: "Comma-separated; the first with a grant is the mailbox (one is made for a new address). Empty in a follow-up."}
	for _, g := range s.Nylas.Grants() {
		mailbox.Options = append(mailbox.Options, Option{Value: g.Email, Label: g.Name})
	}
	if len(mailbox.Options) > 0 {
		mailbox.Value = mailbox.Options[0].Value
	}
	recent := s.Nylas.Messages("")
	if len(recent) > 20 {
		recent = recent[:20]
	}
	thread := Field{Name: "inReplyTo", Label: "In reply to", Help: "A message id: the new mail joins its thread, with its subject and the other side's address."}
	message := Field{Name: "message", Label: "Message", Strict: true}
	for _, m := range recent {
		label := strings.TrimSpace(m.Subject + " · " + participants(m.From))
		thread.Options = append(thread.Options, Option{Value: m.ID, Label: label})
		message.Options = append(message.Options, Option{Value: m.ID, Label: label})
	}
	if len(message.Options) > 0 {
		message.Value = message.Options[0].Value
	} else {
		message.Help = "No mail yet: receive an email first."
	}
	return []Action{
		{Name: "receive", Label: "Receive an email", Help: "Stores the mail in the local Nylas, then sends the signed message.created a real arrival would (the Inbox tab has attachments and delays).",
			Fields: []Field{mailbox,
				{Name: "from", Label: "From", Value: "Jane Flyer <jane@example.com>"},
				{Name: "subject", Label: "Subject"},
				{Name: "body", Label: "Body", Help: "Plain text, sent as simple HTML."},
				{Name: "folder", Label: "Folder", Value: "INBOX", Options: options("INBOX", "SENT", "DRAFT", "SPAM")},
				thread}},
		{Name: "notify", Label: "Notify about a stored message", Help: "Sends a notification about mail already in the local Nylas.",
			Fields: []Field{message, {Name: "event", Label: "Event type", Value: "message.created", Options: options("message.created", "message.updated", "message.created.truncated"), Strict: true}}},
	}
}

func participants(ps []nylas.Participant) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Email
	}
	return strings.Join(out, ", ")
}

// actNylas runs a Nylas action. A notification that cannot be sent is kept
// on the message, as the Inbox tab keeps it, and the mail stays stored.
func (s *Sender) actNylas(ctx context.Context, action string, f map[string]string) (ActResult, error) {
	if s.Nylas == nil {
		return ActResult{}, errors.New("no local Nylas")
	}
	id, event := f["message"], orDefault(f["event"], "message.created")
	var out ActResult
	if action == "receive" {
		var to []string
		for _, a := range strings.Split(f["to"], ",") {
			if a = strings.TrimSpace(a); a != "" {
				to = append(to, a)
			}
		}
		m, err := s.Nylas.Compose(nylas.Compose{To: to, From: f["from"], Subject: f["subject"], Body: f["body"], Folder: f["folder"], InReplyTo: f["inReplyTo"]})
		if err != nil {
			return ActResult{}, err
		}
		id, event = m.ID, "message.created"
	}
	res, err := s.Send(ctx, Request{Provider: "nylas", Event: event, Ref: id})
	if m, ok := s.Nylas.Message(id); ok {
		m.Body = ""
		out.Object = m
	}
	if err != nil {
		s.Nylas.AddDelivery(id, nylas.Delivery{Event: event, Error: err.Error()})
		out.Summary = fmt.Sprintf("stored %s, but no notification went out: %v", id, err)
		return out, nil
	}
	out.Results = []Result{res}
	return out, nil
}
