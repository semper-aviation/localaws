package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

func newNylas(local *config.Local) (*nylas.Store, error) {
	grants := make([]nylas.Grant, 0, len(local.Nylas.Grants))
	for _, g := range local.Nylas.Grants {
		grants = append(grants, nylas.Grant{ID: g.GrantID, Email: g.Email, Name: g.Name, Provider: g.Provider, Scope: g.Scope, GrantStatus: g.GrantStatus, ApplicationID: g.ApplicationID})
	}
	store, err := nylas.New(filepath.Join(local.DataDir, "nylas", "attachments"), grants)
	if err != nil {
		return nil, err
	}
	if local.Nylas.ApplicationID != "" {
		store.ApplicationID = local.Nylas.ApplicationID
	}
	store.TrackingApplications = map[string]bool{}
	for id, app := range local.Nylas.Applications {
		store.TrackingApplications[id] = app.Tracking
	}
	timing := nylas.DefaultTiming
	seconds := func(v *float64, d *time.Duration) {
		if v != nil {
			*d = time.Duration(*v * float64(time.Second))
		}
	}
	seconds(local.Nylas.Send.LatencySeconds, &timing.Latency)
	seconds(local.Nylas.Send.AttachmentLatencySeconds, &timing.AttachmentLatency)
	seconds(local.Nylas.Send.CopyDelaySeconds, &timing.CopyDelay)
	timing.CopyUpdated = local.Nylas.Send.CopyUpdated
	store.SetTiming(timing)
	return store, nil
}

// nylasSent announces the Sent copy of a message the code sent through the
// API: message.created after the configured delay (live, about 2 s after
// the send answered), then a message.updated when configured, as the copy
// moving from the Outbox to Sent produces. The payload carries the copy's
// folders and metadata, so the processor files it as outbound. A message to
// an address that cannot receive mail (nylas.Bounces) is then reported with
// message.bounce_detected, as Nylas does once the provider's non-delivery
// report reaches the mailbox.
func (s *Server) nylasSent(m nylas.Message) {
	t := s.Nylas.Timing()
	time.AfterFunc(t.CopyDelay, func() {
		s.deliverNylas(context.Background(), "message.created", m.ID, nil)
		if t.CopyUpdated {
			s.deliverNylas(context.Background(), "message.updated", m.ID, nil)
		}
		if address, bounces := nylas.Bounces(m); bounces {
			s.deliverNylas(context.Background(), "message.bounce_detected", m.ID, map[string]string{"address": address})
		}
	})
}

// nylasReplied sends thread.replied once a reply is stored in the thread of
// a message sent with thread_replies tracking.
func (s *Server) nylasReplied(sent, reply nylas.Message) {
	go s.deliverNylas(context.Background(), "thread.replied", sent.ID, map[string]string{"reply": reply.ID})
}

// nylasUpdated sends message.updated after the code changed a message
// through the API (marked it read, moved it), as Nylas does once the
// provider syncs the change.
func (s *Server) nylasUpdated(m nylas.Message) {
	if _, ok := s.Local.Webhooks["nylas"]; !ok {
		return
	}
	go s.deliverNylas(context.Background(), "message.updated", m.ID, nil)
}

// nylasDelivery is a notification's outcome as the internal API reports it.
type nylasDelivery struct {
	Event      string `json:"event"`
	Function   string `json:"function,omitempty"`
	Status     int    `json:"status,omitempty"`
	Response   string `json:"response,omitempty"`
	Invocation string `json:"invocation,omitempty"`
	Error      string `json:"error,omitempty"`
}

// deliverNylas signs and sends a notification about a stored message (or,
// for a grant.* event, a grant), with fields as the event's own options
// (nylas.NotifyEvent). A failure to send (no webhook function configured,
// say) is kept on the message too, so the UIs can say why nothing arrived.
func (s *Server) deliverNylas(ctx context.Context, event, messageID string, fields map[string]string) nylasDelivery {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	res, err := s.Webhooks.Send(ctx, webhooks.Request{Provider: "nylas", Event: event, Ref: messageID, Fields: fields})
	if err != nil {
		s.Nylas.AddDelivery(messageID, nylas.Delivery{Event: event, Error: err.Error()})
		logx.Warnf("nylas", "%s for %s: %v", event, messageID, err)
		return nylasDelivery{Event: event, Error: err.Error()}
	}
	logx.Printf("nylas", "%s for %s → %s answered %d", event, messageID, res.Function, res.Status)
	return nylasDelivery{Event: res.Event, Function: res.Function, Status: res.Status, Response: res.Response, Invocation: res.Invocation}
}

// nylasCompose is a message to put in a mailbox and how to announce it.
type nylasCompose struct {
	nylas.Compose
	// DelaySeconds holds the notification back, as Nylas's can lag the
	// message; the message is in the mailbox at once.
	DelaySeconds float64 `json:"delaySeconds,omitempty"`
	// Truncated sends message.created.truncated, without the body.
	Truncated bool `json:"truncated,omitempty"`
	// ReadAfterSeconds marks the message read that long after it arrives
	// and sends message.updated.
	ReadAfterSeconds float64 `json:"readAfterSeconds,omitempty"`
	// NoWebhook only stores the message.
	NoWebhook bool `json:"noWebhook,omitempty"`
}

// nylasMessageView is a message with the notifications sent about it.
type nylasMessageView struct {
	nylas.Message
	Mailbox    string           `json:"mailbox"`
	Deliveries []nylas.Delivery `json:"deliveries"`
}

func (s *Server) messageView(m nylas.Message) nylasMessageView {
	v := nylasMessageView{Message: m, Deliveries: s.Nylas.Deliveries(m.ID)}
	if g, ok := s.Nylas.Grant(m.GrantID); ok {
		v.Mailbox = g.Email
	}
	return v
}

// nylasInternal serves /_localaws/api/nylas/…: the mailboxes, their mail,
// and composing (receiving) a message.
func (s *Server) nylasInternal(w http.ResponseWriter, r *http.Request, path string) {
	query := r.URL.Query()
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/grants" && r.Method == http.MethodGet:
		type grantView struct {
			nylas.Grant
			Messages int `json:"messages"`
			Unread   int `json:"unread"`
		}
		out := []grantView{}
		for _, g := range s.Nylas.Grants() {
			v := grantView{Grant: g}
			for _, m := range s.Nylas.Messages(g.ID) {
				v.Messages++
				if m.Unread {
					v.Unread++
				}
			}
			out = append(out, v)
		}
		writeJSON(w, http.StatusOK, out)

	case len(parts) == 3 && parts[0] == "grants" && parts[2] == "update" && r.Method == http.MethodPost:
		var req struct {
			GrantStatus string `json:"grantStatus"`
			NoWebhook   bool   `json:"noWebhook,omitempty"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		g, err := s.Nylas.SetGrantStatus(parts[1], req.GrantStatus)
		if err != nil {
			status := http.StatusBadRequest
			if strings.HasPrefix(err.Error(), "no grant") {
				status = http.StatusNotFound
			}
			writeErr(w, status, err)
			return
		}
		out := map[string]any{"grant": g}
		if !req.NoWebhook {
			// Nylas announces a grant going invalid with grant.expired, and a
			// re-authentication with grant.updated.
			event := "grant.updated"
			if g.GrantStatus == "invalid" {
				event = "grant.expired"
			}
			out["delivery"] = s.deliverNylas(r.Context(), event, g.ID, nil)
		}
		writeJSON(w, http.StatusOK, out)

	case len(parts) == 2 && parts[0] == "grants" && r.Method == http.MethodDelete:
		g, err := s.Nylas.DeleteGrant(parts[1])
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		out := map[string]any{"grant": g}
		if noWebhook, _ := strconv.ParseBool(query.Get("noWebhook")); !noWebhook {
			out["delivery"] = s.deliverNylas(r.Context(), "grant.deleted", g.ID, nil)
		}
		writeJSON(w, http.StatusOK, out)

	case path == "/sending" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.Nylas.Sending())

	case path == "/sending" && r.Method == http.MethodPost:
		var req nylasSendingPatch
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := req.apply(s.Nylas); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Nylas.Sending())

	case path == "/messages" && r.Method == http.MethodGet:
		grantID := ""
		if ref := query.Get("grant"); ref != "" {
			g, ok := s.Nylas.Grant(ref)
			if !ok {
				writeErr(w, http.StatusNotFound, fmt.Errorf("no grant %s", ref))
				return
			}
			grantID = g.ID
		}
		limit, _ := strconv.Atoi(query.Get("limit"))
		out := []nylasMessageView{}
		for _, m := range s.Nylas.Messages(grantID) {
			if limit > 0 && len(out) >= limit {
				break
			}
			m.Body = "" // lists show the snippet; the message has the body
			out = append(out, s.messageView(m))
		}
		writeJSON(w, http.StatusOK, out)

	case path == "/messages" && r.Method == http.MethodPost:
		var req nylasCompose
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.DelaySeconds < 0 || req.ReadAfterSeconds < 0 {
			writeErr(w, http.StatusBadRequest, errors.New("delaySeconds and readAfterSeconds cannot be negative"))
			return
		}
		m, err := s.Nylas.Compose(req.Compose)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		s.composed(w, r, req, m)

	case len(parts) == 2 && parts[0] == "messages" && r.Method == http.MethodGet:
		m, ok := s.Nylas.Message(parts[1])
		if !ok {
			writeErr(w, http.StatusNotFound, errNotFound)
			return
		}
		writeJSON(w, http.StatusOK, s.messageView(m))

	case len(parts) == 3 && parts[0] == "messages" && parts[2] == "update" && r.Method == http.MethodPost:
		var req struct {
			nylas.Patch
			NoWebhook bool `json:"noWebhook,omitempty"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		m, err := s.Nylas.Update(parts[1], req.Patch)
		if err != nil {
			status := http.StatusBadRequest
			if _, ok := s.Nylas.Message(parts[1]); !ok {
				status = http.StatusNotFound
			}
			writeErr(w, status, err)
			return
		}
		out := map[string]any{"message": s.messageView(m)}
		if !req.NoWebhook {
			out["delivery"] = s.deliverNylas(r.Context(), "message.updated", m.ID, nil)
			out["message"] = s.messageView(m)
		}
		writeJSON(w, http.StatusOK, out)

	case len(parts) == 3 && parts[0] == "messages" && parts[2] == "webhook" && r.Method == http.MethodPost:
		var req struct {
			Event string `json:"event"`
			// Fields are the event's own options: a bounce's reason, the
			// reply a thread.replied is about (nylas.NotifyEvent).
			Fields map[string]string `json:"fields,omitempty"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		m, ok := s.Nylas.Message(parts[1])
		if !ok {
			writeErr(w, http.StatusNotFound, errNotFound)
			return
		}
		if req.Event == "" {
			req.Event = "message.created"
		}
		if !strings.HasPrefix(req.Event, "message.") && req.Event != "thread.replied" {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("event %q is not a notification about a message", req.Event))
			return
		}
		d := s.deliverNylas(r.Context(), req.Event, m.ID, req.Fields)
		writeJSON(w, http.StatusOK, map[string]any{"message": s.messageView(m), "delivery": d})

	default:
		writeErr(w, http.StatusNotFound, errNotFound)
	}
}

// composed announces a new message: now, answering with what the webhook
// function said, or later when delayed.
func (s *Server) composed(w http.ResponseWriter, r *http.Request, req nylasCompose, m nylas.Message) {
	out := map[string]any{}
	id := m.ID
	event := "message.created"
	if req.Truncated {
		event += ".truncated"
	}
	delay := time.Duration(req.DelaySeconds * float64(time.Second))
	readAfter := time.Duration(req.ReadAfterSeconds * float64(time.Second))
	markRead := func() {
		unread := false
		if _, err := s.Nylas.Update(id, nylas.Patch{Unread: &unread}); err == nil {
			s.deliverNylas(context.Background(), "message.updated", id, nil)
		}
	}
	switch {
	case req.NoWebhook:
	case delay > 0:
		out["scheduled"] = true
		time.AfterFunc(delay, func() {
			s.deliverNylas(context.Background(), event, id, nil)
			if readAfter > 0 {
				time.AfterFunc(readAfter, markRead)
			}
		})
	default:
		out["delivery"] = s.deliverNylas(r.Context(), event, id, nil)
		if readAfter > 0 {
			time.AfterFunc(readAfter, markRead)
		}
	}
	if latest, ok := s.Nylas.Message(id); ok {
		m = latest
	}
	out["message"] = s.messageView(m)
	writeJSON(w, http.StatusOK, out)
}

// nylasSendingPatch changes some of the send knobs: the timing, and the
// fault the next sends meet (a fault without a count hits one send).
type nylasSendingPatch struct {
	LatencySeconds           *float64 `json:"latencySeconds"`
	AttachmentLatencySeconds *float64 `json:"attachmentLatencySeconds"`
	CopyDelaySeconds         *float64 `json:"copyDelaySeconds"`
	CopyUpdated              *bool    `json:"copyUpdated"`
	Fault                    *string  `json:"fault"`
	FaultCount               *int     `json:"faultCount"`
	RetryAfterSeconds        *float64 `json:"retryAfterSeconds"`
	HangSeconds              *float64 `json:"hangSeconds"`
}

func (p nylasSendingPatch) apply(store *nylas.Store) error {
	timing := store.Timing()
	for name, v := range map[string]struct {
		in  *float64
		out *time.Duration
	}{"latencySeconds": {p.LatencySeconds, &timing.Latency}, "attachmentLatencySeconds": {p.AttachmentLatencySeconds, &timing.AttachmentLatency}, "copyDelaySeconds": {p.CopyDelaySeconds, &timing.CopyDelay}} {
		if v.in == nil {
			continue
		}
		if *v.in < 0 {
			return fmt.Errorf("%s cannot be negative", name)
		}
		*v.out = time.Duration(*v.in * float64(time.Second))
	}
	if p.CopyUpdated != nil {
		timing.CopyUpdated = *p.CopyUpdated
	}
	store.SetTiming(timing)
	if p.Fault == nil && p.FaultCount == nil && p.RetryAfterSeconds == nil && p.HangSeconds == nil {
		return nil
	}
	f := store.Fault()
	if p.Fault != nil {
		f.Kind = *p.Fault
		if f.Kind == "none" || f.Kind == "off" {
			f.Kind = ""
		}
		f.Remaining = 1
	}
	if p.FaultCount != nil {
		f.Remaining = *p.FaultCount
	}
	if p.RetryAfterSeconds != nil {
		f.RetryAfter = time.Duration(*p.RetryAfterSeconds * float64(time.Second))
	}
	if p.HangSeconds != nil {
		f.Hang = time.Duration(*p.HangSeconds * float64(time.Second))
	}
	return store.SetFault(f)
}
