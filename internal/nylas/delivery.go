package nylas

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What happens to a message after it is sent or stored, as Nylas reports it
// (https://developer.nylas.com/docs/reference/notifications/, read
// 2026-11-25): a recipient opens a tracked message (message.opened) or
// replies in its thread (thread.replied), the provider returns a
// non-delivery report (message.bounce_detected), a send fails after it was
// accepted (message.send_failed), or a message is deleted (message.deleted).
// The tracking and send notifications carry the grant on data, next to the
// application; a deletion carries only ids.

// DeliveryEvents are the notification types NotifyEvent builds besides
// message.created and message.updated.
var DeliveryEvents = []string{"message.opened", "thread.replied", "message.bounce_detected", "message.send_failed", "message.deleted"}

// TrackingOptions is a send's tracking_options: what Nylas reports about the
// message afterwards, and the label its notifications carry.
type TrackingOptions struct {
	Opens         bool   `json:"opens"`
	Links         bool   `json:"links"`
	ThreadReplies bool   `json:"thread_replies"`
	Label         string `json:"label,omitempty"`
}

// Open is one time a message was opened, as message.opened lists it.
type Open struct {
	IP        string `json:"ip"`
	OpenedID  int    `json:"opened_id"`
	Timestamp int64  `json:"timestamp"`
	UserAgent string `json:"user_agent"`
}

// tracked is what the store keeps about a message's tracking: the options
// its send carried and each open reported since.
type tracked struct {
	Options TrackingOptions `json:"options"`
	Opens   []Open          `json:"opens,omitempty"`
}

// recentOpens is how many opens a message.opened lists.
const recentOpens = 10

// ApplicationOf is the Nylas application a grant belongs to: its own when
// localaws.json gives it one, else the store's. A deleted grant still
// answers, for the grant.deleted notification about it.
func (s *Store) ApplicationOf(grantID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applicationOfLocked(grantID)
}

func (s *Store) applicationOfLocked(grantID string) string {
	for _, list := range [][]Grant{s.grants, s.deleted} {
		for _, g := range list {
			if g.ID == grantID && g.ApplicationID != "" {
				return g.ApplicationID
			}
		}
	}
	return s.ApplicationID
}

// Tracking is the tracking options a message was sent with; ok is false for
// a message sent without any.
func (s *Store) Tracking(messageID string) (TrackingOptions, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tracking[messageID]
	if t == nil {
		return TrackingOptions{}, false
	}
	return t.Options, t.Options != TrackingOptions{}
}

// Bounces reports whether a sent message cannot be delivered, and the
// address that refuses it: a recipient at a domain under .invalid, which
// RFC 2606 reserves so that no mail to it ever arrives.
func Bounces(m Message) (address string, ok bool) {
	for _, list := range [][]Participant{m.To, m.Cc, m.Bcc} {
		for _, p := range list {
			if d := strings.ToLower(domainOf(p.Email)); d == "invalid" || strings.HasSuffix(d, ".invalid") {
				return p.Email, true
			}
		}
	}
	return "", false
}

// NotifyEvent builds the notification of type event about m. fields are the
// event's own options, all optional:
//
//	message.opened           ip, userAgent
//	thread.replied           reply (the reply's message id; else the newest
//	                         later message of the thread)
//	message.bounce_detected  address, reason, code, type
//	message.send_failed      reason, statusCode
//
// message.opened records the open, so each one has the next opened_id. Any
// other type is built as message.created is, with the message as its object.
func (s *Store) NotifyEvent(event string, m Message, fields map[string]string, at time.Time) (Notification, error) {
	switch event {
	case "message.opened":
		return s.notifyOpened(m, fields, at), nil
	case "thread.replied":
		return s.notifyReplied(m, fields["reply"], at)
	case "message.bounce_detected":
		return s.notifyBounced(m, fields, at), nil
	case "message.send_failed":
		return s.notifySendFailed(m, fields, at)
	case "message.deleted":
		object := map[string]any{"grant_id": m.GrantID, "id": m.ID, "object": "message"}
		if len(m.Metadata) > 0 {
			object["metadata"] = m.Metadata
		}
		n := s.Notify(event, m, at)
		n.Data.Object = object
		return n, nil
	}
	return s.Notify(event, m, at), nil
}

// envelope is a notification about m from one of Nylas's own sources, with
// the grant on data as the tracking and send notifications carry it.
func (s *Store) envelope(event, source string, m Message, object map[string]any, at time.Time) Notification {
	return Notification{
		SpecVersion:            "1.0",
		Type:                   event,
		Source:                 source,
		ID:                     newID(10),
		Time:                   at.Unix(),
		WebhookDeliveryAttempt: 1,
		Data:                   NotificationData{ApplicationID: s.ApplicationOf(m.GrantID), GrantID: m.GrantID, Object: object},
	}
}

func (s *Store) notifyOpened(m Message, fields map[string]string, at time.Time) Notification {
	s.mu.Lock()
	t := s.tracking[m.ID]
	if t == nil {
		t = &tracked{}
		s.tracking[m.ID] = t
	}
	t.Opens = append(t.Opens, Open{
		IP:        orDefault(fields["ip"], "203.0.113.9"),
		OpenedID:  len(t.Opens),
		Timestamp: at.Unix(),
		UserAgent: orDefault(fields["userAgent"], "Mozilla/5.0"),
	})
	count, label := len(t.Opens), t.Options.Label
	recents := slices.Clone(t.Opens[max(0, count-recentOpens):])
	app := s.applicationOfLocked(m.GrantID)
	s.mu.Unlock()
	s.changed()
	return s.envelope("message.opened", "/com/nylas/tracking", m, map[string]any{
		"object":        "message",
		"grant_id":      m.GrantID,
		"message_data":  map[string]any{"count": count, "timestamp": at.Unix()},
		"message_id":    m.ID,
		"label":         label,
		"recents":       recents,
		"sender_app_id": app,
		"timestamp":     at.Unix(),
	}, at)
}

// notifyReplied reports a reply in the thread of m, a message the mailbox
// sent: the reply named, else the newest message stored in the thread after
// m.
func (s *Store) notifyReplied(m Message, replyID string, at time.Time) (Notification, error) {
	s.mu.Lock()
	var reply *Message
	replies, after := 0, false
	for _, other := range s.messages {
		if other.ID == m.ID {
			after = true
			continue
		}
		if other.GrantID != m.GrantID || other.ThreadID != m.ThreadID {
			continue
		}
		if after {
			replies++
		}
		if other.ID == replyID || (replyID == "" && after) {
			reply = other
		}
	}
	if reply == nil {
		s.mu.Unlock()
		if replyID != "" {
			return Notification{}, fmt.Errorf("no message %s in the thread of %s", replyID, m.ID)
		}
		return Notification{}, fmt.Errorf("nothing replied to %s yet: `localaws email send --reply-to %s` stores a reply", m.ID, m.ID)
	}
	// The message the reply answers: the one its In-Reply-To names, when the
	// mailbox holds it, else the tracked message.
	repliedTo := m.ID
	if parent := reply.HeaderValue("In-Reply-To"); parent != "" {
		for _, other := range s.messages {
			if other.GrantID == m.GrantID && other.HeaderValue("Message-ID") == parent {
				repliedTo = other.ID
				break
			}
		}
	}
	fromSelf := false
	if g := s.grantLocked(m.GrantID); g != nil && len(reply.From) > 0 {
		fromSelf = strings.EqualFold(reply.From[0].Email, g.Email)
	}
	label := ""
	if t := s.tracking[m.ID]; t != nil {
		label = t.Options.Label
	}
	object := map[string]any{
		"object":              "thread",
		"grant_id":            m.GrantID,
		"message_id":          reply.ID,
		"root_message_id":     m.ID,
		"label":               label,
		"reply_data":          map[string]any{"count": max(replies, 1)},
		"reply_to_message_id": repliedTo,
		"from_self":           fromSelf,
		"sender_app_id":       s.applicationOfLocked(m.GrantID),
		"thread_id":           m.ThreadID,
		"timestamp":           reply.Date,
	}
	s.mu.Unlock()
	return s.envelope("thread.replied", "/com/nylas/tracking", m, object, at), nil
}

// mailDate is a time as the bounce notification writes its dates.
const mailDate = "Mon, 02 Jan 2006 15:04:05 -0700"

func (s *Store) notifyBounced(m Message, fields map[string]string, at time.Time) Notification {
	emails := func(list []Participant) []string {
		out := make([]string, len(list))
		for i, p := range list {
			out[i] = p.Email
		}
		return out
	}
	address := fields["address"]
	if address == "" {
		address, _ = Bounces(m)
	}
	if address == "" {
		for _, list := range [][]Participant{m.To, m.Cc, m.Bcc} {
			if len(list) > 0 {
				address = list[0].Email
				break
			}
		}
	}
	from := ""
	if len(m.From) > 0 {
		from = m.From[0].Email
	}
	mimeID := m.HeaderValue("Message-ID")
	return s.envelope("message.bounce_detected", "/nylas/send", m, map[string]any{
		"bounce_reason":     orDefault(fields["reason"], "The email account that you tried to reach does not exist."),
		"bounce_date":       at.UTC().Format(mailDate),
		"bounced_addresses": address,
		"type":              orDefault(fields["type"], "mailbox_unavailable"),
		"code":              orDefault(fields["code"], "550"),
		"grant_id":          m.GrantID,
		"origin": map[string]any{
			"to":      emails(m.To),
			"from":    from,
			"cc":      emails(m.Cc),
			"bcc":     emails(m.Bcc),
			"subject": m.Subject,
			// Nylas documents mime_id; its mock payload of 2026-11-05, which
			// Goodwin's handler was written against, spells it mimeId. Both
			// hold the Message-ID the send answered.
			"mime_id":          mimeID,
			"mimeId":           mimeID,
			"id":               m.ID,
			"original_send_at": time.Unix(m.Date, 0).UTC().Format(mailDate),
		},
	}, at)
}

func (s *Store) notifySendFailed(m Message, fields map[string]string, at time.Time) (Notification, error) {
	reason := orDefault(fields["reason"], "Could not authenticate")
	status := 401
	if v := strings.TrimSpace(fields["statusCode"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 400 || n > 599 {
			return Notification{}, fmt.Errorf("statusCode is the provider's HTTP status (400-599), not %q", v)
		}
		status = n
	}
	// The message as the API returns it, body and all.
	raw, _ := json.Marshal(m.view(""))
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return Notification{}, errors.New("the message cannot be encoded")
	}
	n := s.envelope("message.send_failed", "/nylas/send", m, object, at)
	n.Data.Reason = reason
	n.Data.Error = map[string]any{"type": "api.provider_error", "message": reason, "status_code": status}
	return n, nil
}

func orDefault(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
