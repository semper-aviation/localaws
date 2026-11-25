package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// nylasEvent is the notification to send: the body given, else one about
// the local Nylas's message req.Ref names (the newest for "" or "latest",
// with req.Fields as the event's options: see nylas.NotifyEvent), or, for
// grant.expired, grant.deleted and grant.updated, about the grant req.Ref
// names (by id or email; a deleted one is still known). The third result is
// the stored message the notification is about, if any.
func (s *Sender) nylasEvent(req Request) ([]byte, string, string, error) {
	event := orDefault(req.Event, "message.created")
	if len(req.Body) > 0 {
		return req.Body, event, "", nil
	}
	if s.Nylas == nil {
		return nil, "", "", errors.New("no local Nylas to report on; pass --body with the notification")
	}
	if strings.HasPrefix(event, "grant.") {
		if !slices.Contains([]string{"grant.expired", "grant.deleted", "grant.updated"}, event) {
			return nil, "", "", fmt.Errorf("the local Nylas builds grant.expired, grant.deleted and grant.updated, not %s; pass --body", event)
		}
		if req.Ref == "" {
			return nil, "", "", fmt.Errorf("%s needs the grant's id or email", event)
		}
		g, ok := s.Nylas.Grant(req.Ref)
		if !ok {
			g, ok = s.Nylas.DeletedGrant(req.Ref)
		}
		if !ok {
			return nil, "", "", fmt.Errorf("no grant %s in the local Nylas", req.Ref)
		}
		raw, err := json.Marshal(s.Nylas.NotifyGrant(event, g, time.Now()))
		return raw, event, "", err
	}
	m, ok := s.Nylas.Find(req.Ref)
	if !ok {
		if req.Ref == "" || req.Ref == "latest" {
			return nil, "", "", errors.New("the local Nylas has no message yet; compose one with `localaws email send` or pass --body")
		}
		return nil, "", "", fmt.Errorf("no message %s in the local Nylas", req.Ref)
	}
	n, err := s.Nylas.NotifyEvent(event, m, req.Fields, time.Now())
	if err != nil {
		return nil, "", "", err
	}
	raw, err := json.Marshal(n)
	return raw, event, m.ID, err
}

// nylasApplication is the Nylas application a notification is from: the one
// a given body names, else that of the grant, or of the message's grant,
// req.Ref names.
func (s *Sender) nylasApplication(req Request) string {
	if len(req.Body) > 0 {
		var n struct {
			Data struct {
				ApplicationID string `json:"application_id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(req.Body, &n)
		return n.Data.ApplicationID
	}
	if s.Nylas == nil {
		return ""
	}
	if strings.HasPrefix(req.Event, "grant.") {
		g, ok := s.Nylas.Grant(req.Ref)
		if !ok {
			g, _ = s.Nylas.DeletedGrant(req.Ref)
		}
		return s.Nylas.ApplicationOf(g.ID)
	}
	m, _ := s.Nylas.Find(req.Ref)
	return s.Nylas.ApplicationOf(m.GrantID)
}

// applicationSecret is the secret that signs a Nylas application's
// notifications: value itself, or, when value is JSON keyed by application
// id ({"<id>": {"webhookSecret": "…"}}, as a callback that serves several
// applications keeps its secrets), that application's webhookSecret.
func applicationSecret(value, application string) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(value), "{") {
		return value, nil
	}
	var apps map[string]struct {
		WebhookSecret string `json:"webhookSecret"`
	}
	if err := json.Unmarshal([]byte(value), &apps); err != nil {
		return value, nil
	}
	if secret := apps[application].WebhookSecret; secret != "" {
		return secret, nil
	}
	return "", fmt.Errorf("holds no webhookSecret for the Nylas application %q", application)
}

// recordNylas keeps a Nylas notification in the outbox and on the message
// it is about (messageID, else the object's id), with the function's answer.
func (s *Sender) recordNylas(body []byte, messageID string, res Result) {
	var n struct {
		ID   string `json:"id"`
		Data struct {
			GrantID string `json:"grant_id"`
			Object  struct {
				ID      string `json:"id"`
				GrantID string `json:"grant_id"`
				Subject string `json:"subject"`
			} `json:"object"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &n)
	object := n.Data.Object
	if messageID != "" {
		object.ID = messageID
	}
	if object.GrantID == "" {
		object.GrantID = n.Data.GrantID
	}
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
// the Inbox tab composes it, a notification about a stored message, a grant
// expiring or being deleted, and what the code's own sends meet.
func (s *Sender) nylasActions() []Action {
	if s.Nylas == nil {
		return nil
	}
	mailbox := Field{Name: "to", Label: "To (the inbox)", Help: "Comma-separated; the first with a grant is the mailbox (one is made for a new address). Empty in a follow-up."}
	grant := Field{Name: "grant", Label: "Grant (the mailbox)", Strict: true}
	for _, g := range s.Nylas.Grants() {
		mailbox.Options = append(mailbox.Options, Option{Value: g.Email, Label: g.Name})
		grant.Options = append(grant.Options, Option{Value: g.ID, Label: g.Email + " · " + g.Provider + " · " + g.GrantStatus})
	}
	if len(mailbox.Options) > 0 {
		mailbox.Value = mailbox.Options[0].Value
		grant.Value = grant.Options[0].Value
	} else {
		grant.Help = "No grant yet: list one in localaws.json nylas.grants, or receive an email."
	}
	sending := s.Nylas.Sending()
	num := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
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
		{Name: "report", Label: "A sent message is opened, replied to, bounced, failed or deleted", Help: "Sends what Nylas reports about a message afterwards: message.opened (each one is the next open), thread.replied (about a reply stored in its thread), message.bounce_detected, message.send_failed or message.deleted. It goes to the function of the grant's application (nylas.applications), else to webhooks.nylas. The message stays in the mailbox.",
			Fields: []Field{message,
				{Name: "event", Label: "Event type", Value: "message.opened", Options: options(nylas.DeliveryEvents...), Strict: true},
				{Name: "reply", Label: "The reply (thread.replied)", Help: "A message id; empty takes the newest later message of the thread."},
				{Name: "address", Label: "Bounced address (message.bounce_detected)", Help: "Empty takes the first recipient."},
				{Name: "reason", Label: "Reason (a bounce or a failed send)"},
				{Name: "code", Label: "SMTP code (message.bounce_detected)", Value: "550"},
				{Name: "type", Label: "Bounce type", Value: "mailbox_unavailable", Options: options("mailbox_unavailable", "domain_not_found")},
				{Name: "statusCode", Label: "Provider status (message.send_failed)", Value: "401"}}},
		{Name: "expire-grant", Label: "A grant expires", Help: "Marks the grant invalid, as a changed password or a revoked consent does, and sends grant.expired. GET /v3/grants/{id} still answers, with grant_status invalid; the mailbox's routes answer 401 until `localaws email grant <id> valid`.",
			Fields: []Field{grant}},
		{Name: "delete-grant", Label: "A grant is deleted", Help: "Removes the grant and its mail, as deleting it in Nylas does, and sends grant.deleted; the API then answers grant.not_found. `localaws email grant <id> valid` (or `localaws reset nylas`) brings a configured one back.",
			Fields: []Field{grant}},
		{Name: "send-fault", Label: "Fail the next sends", Help: "What POST …/messages/send meets instead of sending: 429 with Retry-After (Microsoft allows 30 sends a minute and 4 at once per mailbox), a 500, 502 or 504 that sends nothing and is cached against the Idempotency-Key, as Nylas caches a settled 5xx, a hang past the client's 150 s timeout that still sends the mail, or a connection dropped after the mail went out. Sends no webhook.",
			Fields: []Field{
				{Name: "fault", Label: "Fault", Value: "429", Options: options(append([]string{"none"}, nylas.FaultKinds...)...), Strict: true},
				{Name: "count", Label: "How many sends", Value: "1"},
				{Name: "retryAfter", Label: "Retry-After (seconds, with 429)", Value: "30"},
				{Name: "hang", Label: "Hang (seconds)", Value: "160"}}},
		{Name: "send-timing", Label: "Send timing", Help: "How long a send takes to answer (live: 1.5 s, 6 s with an attachment), how long after it the Sent copy's message.created follows (live: about 2 s), and whether a message.updated follows that, as the copy moving from the Outbox to Sent produces. Sends no webhook.",
			Fields: []Field{
				{Name: "latency", Label: "Latency (seconds)", Value: num(sending.LatencySeconds)},
				{Name: "attachmentLatency", Label: "Latency with an attachment (seconds)", Value: num(sending.AttachmentLatencySeconds)},
				{Name: "copyDelay", Label: "Sent copy's webhook after (seconds)", Value: num(sending.CopyDelaySeconds)},
				{Name: "copyUpdated", Label: "message.updated after the copy", Value: strconv.FormatBool(sending.CopyUpdated), Options: options("false", "true"), Strict: true}}},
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
	switch action {
	case "expire-grant", "delete-grant":
		return s.actNylasGrant(ctx, action, f["grant"])
	case "send-fault", "send-timing":
		return s.actNylasSending(action, f)
	case "receive", "notify", "report":
	default:
		return ActResult{}, unknownAction("nylas", action)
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
	if action == "report" {
		event = orDefault(f["event"], "message.opened")
		if !slices.Contains(nylas.DeliveryEvents, event) {
			return ActResult{}, fmt.Errorf("event is one of %s, not %q", strings.Join(nylas.DeliveryEvents, ", "), event)
		}
	}
	res, err := s.Send(ctx, Request{Provider: "nylas", Event: event, Ref: id, Fields: f})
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

// actNylasGrant expires or deletes a grant and sends the notification Nylas
// sends about it; the grant's change stands even when that fails.
func (s *Sender) actNylasGrant(ctx context.Context, action, ref string) (ActResult, error) {
	if ref == "" {
		return ActResult{}, errors.New("pick a grant")
	}
	var (
		g     nylas.Grant
		err   error
		event string
		state string
	)
	if action == "expire-grant" {
		g, err = s.Nylas.SetGrantStatus(ref, "invalid")
		event, state = "grant.expired", "invalid"
	} else {
		g, err = s.Nylas.DeleteGrant(ref)
		event, state = "grant.deleted", "deleted"
	}
	if err != nil {
		return ActResult{}, err
	}
	out := ActResult{Object: g}
	res, err := s.Send(ctx, Request{Provider: "nylas", Event: event, Ref: g.ID})
	if err != nil {
		out.Summary = fmt.Sprintf("grant %s (%s) is %s, but no notification went out: %v", g.ID, g.Email, state, err)
		return out, nil
	}
	out.Results = []Result{res}
	return out, nil
}

// actNylasSending sets the send knobs.
func (s *Sender) actNylasSending(action string, f map[string]string) (ActResult, error) {
	seconds := func(name string) (time.Duration, error) {
		v := strings.TrimSpace(f[name])
		if v == "" {
			return 0, nil
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s takes a number of seconds, not %q", name, v)
		}
		return time.Duration(n * float64(time.Second)), nil
	}
	if action == "send-fault" {
		fault := nylas.Fault{Kind: f["fault"], Remaining: 1}
		if fault.Kind == "none" {
			fault.Kind = ""
		}
		if v := strings.TrimSpace(f["count"]); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return ActResult{}, fmt.Errorf("count takes a whole number of sends, not %q", v)
			}
			fault.Remaining = n
		}
		var err error
		if fault.RetryAfter, err = seconds("retryAfter"); err != nil {
			return ActResult{}, err
		}
		if fault.Hang, err = seconds("hang"); err != nil {
			return ActResult{}, err
		}
		if err := s.Nylas.SetFault(fault); err != nil {
			return ActResult{}, err
		}
	} else {
		t := s.Nylas.Timing()
		var err error
		for name, d := range map[string]*time.Duration{"latency": &t.Latency, "attachmentLatency": &t.AttachmentLatency, "copyDelay": &t.CopyDelay} {
			if strings.TrimSpace(f[name]) == "" {
				continue
			}
			if *d, err = seconds(name); err != nil {
				return ActResult{}, err
			}
		}
		if v := strings.TrimSpace(f["copyUpdated"]); v != "" {
			if t.CopyUpdated, err = strconv.ParseBool(v); err != nil {
				return ActResult{}, fmt.Errorf("copyUpdated is true or false, not %q", v)
			}
		}
		s.Nylas.SetTiming(t)
	}
	sending := s.Nylas.Sending()
	return ActResult{Summary: sending.Describe(), Object: sending}, nil
}
