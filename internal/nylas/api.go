package nylas

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Error types and default messages from
// https://developer.nylas.com/docs/api/errors/event-codes/.
const (
	errAuthentication = "api.authentication_error"
	errInvalidRequest = "api.invalid_request_error"
	errNotFoundType   = "api.not_found_error"
	errGrantNotFound  = "grant.not_found"
)

// ServeHTTP answers the Nylas v3 API under /v3/ (the /_nylas prefix the
// server mounts it at, if present, is ignored).
func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/_nylas")
	if !strings.HasPrefix(path, "/v3/") {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	// Nylas refuses a request without the application's API key; any key
	// does here.
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || strings.TrimSpace(token) == "" {
		writeError(w, http.StatusUnauthorized, errAuthentication, "Unauthorized")
		return
	}
	var parts []string
	for _, p := range strings.Split(strings.Trim(strings.TrimPrefix(path, "/v3/"), "/"), "/") {
		unescaped, err := url.PathUnescape(p)
		if err != nil {
			writeError(w, http.StatusBadRequest, errInvalidRequest, "Bad request")
			return
		}
		parts = append(parts, unescaped)
	}
	if parts[0] != "grants" {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
			return
		}
		grants := s.Grants()
		data := make([]any, len(grants))
		for i, g := range grants {
			data[i] = grantJSON(g)
		}
		writeJSON(w, http.StatusOK, map[string]any{"request_id": newUUID(), "data": data, "limit": len(data), "offset": 0})
		return
	}
	grant, ok := s.Grant(parts[1])
	if !ok {
		writeError(w, http.StatusNotFound, errGrantNotFound, "Grant not found.")
		return
	}
	rest := parts[2:]
	if len(rest) > 0 && grant.GrantStatus != "valid" {
		// The grant itself still reads (with its status); its mailbox does
		// not, as Nylas can no longer reach the provider for it.
		writeError(w, http.StatusUnauthorized, errAuthentication, "Unauthorized")
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		writeData(w, grantJSON(grant))
	case len(rest) >= 1 && rest[0] == "folders" && r.Method == http.MethodGet:
		s.serveFolders(w, r, grant, rest[1:])
	case len(rest) == 1 && rest[0] == "messages" && r.Method == http.MethodGet:
		s.listMessages(w, r, grant)
	case len(rest) == 2 && rest[0] == "messages" && rest[1] == "send":
		s.serveSend(w, r, grant)
	case len(rest) == 2 && rest[0] == "messages":
		s.serveMessage(w, r, grant, rest[1])
	case len(rest) >= 1 && rest[0] == "threads" && r.Method == http.MethodGet:
		s.serveThreads(w, r, grant, rest[1:])
	case len(rest) >= 2 && rest[0] == "attachments" && r.Method == http.MethodGet:
		s.serveAttachment(w, r, grant, rest[1:])
	default:
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
	}
}

func grantJSON(g Grant) map[string]any {
	scope := g.Scope
	if scope == nil {
		scope = []string{}
	}
	out := map[string]any{
		"id":           g.ID,
		"provider":     g.Provider,
		"grant_status": g.GrantStatus,
		"email":        g.Email,
		"scope":        scope,
		"settings":     map[string]any{},
		"created_at":   g.CreatedAt,
		"updated_at":   g.CreatedAt,
	}
	if g.Name != "" {
		out["name"] = g.Name
	}
	return out
}

func (s *Store) serveFolders(w http.ResponseWriter, r *http.Request, g Grant, rest []string) {
	messages := s.Messages(g.ID)
	view := func(f Folder) map[string]any {
		total, unread := 0, 0
		for _, m := range messages {
			if slices.Contains(m.Folders, f.ID) {
				total++
				if m.Unread {
					unread++
				}
			}
		}
		return map[string]any{
			"id": f.ID, "grant_id": g.ID, "object": "folder", "name": f.Name, "system_folder": true,
			"attributes": f.Attributes, "child_count": 0, "total_count": total, "unread_count": unread,
		}
	}
	folders := Folders(g)
	if len(rest) == 1 {
		for _, f := range folders {
			if f.ID == rest[0] {
				writeData(w, view(f))
				return
			}
		}
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	if len(rest) > 1 {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	start, end, next, ok := page(w, r.URL.Query(), len(folders))
	if !ok {
		return
	}
	data := []any{}
	for _, f := range folders[start:end] {
		data = append(data, view(f))
	}
	writePage(w, data, next)
}

// page reads limit (default 50, at most 200) and page_token, answering 400
// itself when either is wrong.
func page(w http.ResponseWriter, q url.Values, n int) (start, end int, next string, ok bool) {
	limit := 50
	if v := q.Get("limit"); v != "" {
		l, err := strconv.Atoi(v)
		if err != nil || l < 1 || l > 200 {
			writeError(w, http.StatusBadRequest, errInvalidRequest, "limit must be a number from 1 to 200")
			return 0, 0, "", false
		}
		limit = l
	}
	if token := q.Get("page_token"); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		offset, convErr := strconv.Atoi(strings.TrimPrefix(string(raw), "offset:"))
		if err != nil || convErr != nil || !strings.HasPrefix(string(raw), "offset:") || offset < 0 || offset > n {
			writeError(w, http.StatusBadRequest, errInvalidRequest, "Invalid page_token")
			return 0, 0, "", false
		}
		start = offset
	}
	end = min(start+limit, n)
	if end < n {
		next = base64.RawURLEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))
	}
	return start, end, next, true
}

func (s *Store) listMessages(w http.ResponseWriter, r *http.Request, g Grant) {
	q := r.URL.Query()
	keep, ok := messageFilter(w, q, g)
	if !ok {
		return
	}
	var matched []Message
	for _, m := range s.Messages(g.ID) {
		if keep(m) {
			matched = append(matched, m)
		}
	}
	start, end, next, ok := page(w, q, len(matched))
	if !ok {
		return
	}
	data := []any{}
	for _, m := range matched[start:end] {
		data = append(data, m.view(q.Get("fields")))
	}
	writePage(w, data, next)
}

// messageFilter builds the list query's filters
// (https://developer.nylas.com/docs/reference/api/messages/get-messages/).
// The subject filter answers nothing on a Microsoft grant, as it did live
// even for an exact subject.
func messageFilter(w http.ResponseWriter, q url.Values, g Grant) (func(Message) bool, bool) {
	var tests []func(Message) bool
	has := func(list []Participant, emails string) bool {
		for _, e := range strings.Split(emails, ",") {
			for _, p := range list {
				if strings.EqualFold(p.Email, strings.TrimSpace(e)) {
					return true
				}
			}
		}
		return false
	}
	for _, field := range []string{"from", "to", "cc", "bcc", "any_email"} {
		v := q.Get(field)
		if v == "" {
			continue
		}
		tests = append(tests, func(m Message) bool {
			switch field {
			case "from":
				return has(m.From, v)
			case "to":
				return has(m.To, v)
			case "cc":
				return has(m.Cc, v)
			case "bcc":
				return has(m.Bcc, v)
			}
			return has(slices.Concat(m.From, m.To, m.Cc, m.Bcc), v)
		})
	}
	if v := q.Get("subject"); v != "" {
		tests = append(tests, func(m Message) bool { return g.Provider != "microsoft" && m.Subject == v })
	}
	if v := q.Get("thread_id"); v != "" {
		tests = append(tests, func(m Message) bool { return m.ThreadID == v })
	}
	if v := q.Get("in"); v != "" {
		tests = append(tests, func(m Message) bool { return slices.Contains(m.Folders, v) })
	}
	for _, field := range []string{"unread", "starred", "has_attachment"} {
		v := q.Get(field)
		if v == "" {
			continue
		}
		want, err := strconv.ParseBool(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, errInvalidRequest, field+" must be true or false")
			return nil, false
		}
		tests = append(tests, func(m Message) bool {
			switch field {
			case "unread":
				return m.Unread == want
			case "starred":
				return m.Starred == want
			}
			return (len(m.Attachments) > 0) == want
		})
	}
	for _, field := range []string{"received_before", "received_after"} {
		v := q.Get(field)
		if v == "" {
			continue
		}
		at, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, errInvalidRequest, field+" must be a Unix timestamp")
			return nil, false
		}
		before := field == "received_before"
		tests = append(tests, func(m Message) bool { return (before && m.Date < at) || (!before && m.Date > at) })
	}
	return func(m Message) bool {
		for _, t := range tests {
			if !t(m) {
				return false
			}
		}
		return true
	}, true
}

func (s *Store) serveMessage(w http.ResponseWriter, r *http.Request, g Grant, id string) {
	m, ok := s.Message(id)
	if !ok || m.GrantID != g.ID {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeData(w, m.view(r.URL.Query().Get("fields")))
	case http.MethodPut:
		var p Patch
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(raw, &p); err != nil {
			writeError(w, http.StatusBadRequest, "api.invalid_request_payload", "Invalid JSON payload format.")
			return
		}
		updated, err := s.Update(id, p)
		if err != nil {
			writeError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		if s.OnUpdate != nil {
			s.OnUpdate(updated)
		}
		writeData(w, updated)
	case http.MethodDelete:
		// Deleting moves the message to the trash.
		trash, _ := FindFolder(g, `\Trash`)
		updated, err := s.Update(id, Patch{Folders: &[]string{trash.ID}})
		if err != nil {
			writeError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
			return
		}
		if s.OnUpdate != nil {
			s.OnUpdate(updated)
		}
		writeJSON(w, http.StatusOK, map[string]any{"request_id": newUUID()})
	default:
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
	}
}

// thread is a conversation, built from its messages.
func thread(g Grant, messages []Message) map[string]any {
	// messages are newest first.
	latest, earliest := messages[0], messages[len(messages)-1]
	sent, _ := FindFolder(g, `\Sent`)
	var ids, folders []string
	var participants []Participant
	seen := map[string]bool{}
	unread, starred, attachments := false, false, false
	var lastReceived, lastSent int64
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		ids = append(ids, m.ID)
		for _, f := range m.Folders {
			if !slices.Contains(folders, f) {
				folders = append(folders, f)
			}
		}
		for _, p := range slices.Concat(m.From, m.To, m.Cc, m.Bcc) {
			if key := strings.ToLower(p.Email); !seen[key] {
				seen[key] = true
				participants = append(participants, p)
			}
		}
		unread = unread || m.Unread
		starred = starred || m.Starred
		attachments = attachments || len(m.Attachments) > 0
		if slices.Contains(m.Folders, sent.ID) {
			lastSent = max(lastSent, m.Date)
		} else {
			lastReceived = max(lastReceived, m.Date)
		}
	}
	out := map[string]any{
		"id": latest.ThreadID, "grant_id": g.ID, "object": "thread", "subject": earliest.Subject,
		"participants": participants, "message_ids": ids, "draft_ids": []string{}, "folders": folders,
		"snippet": latest.Snippet, "unread": unread, "starred": starred, "has_attachments": attachments,
		"has_drafts": false, "earliest_message_date": earliest.Date, "latest_draft_or_message": latest.view(""),
	}
	if lastReceived > 0 {
		out["latest_message_received_date"] = lastReceived
	}
	if lastSent > 0 {
		out["latest_message_sent_date"] = lastSent
	}
	return out
}

func (s *Store) serveThreads(w http.ResponseWriter, r *http.Request, g Grant, rest []string) {
	byThread := map[string][]Message{}
	var order []string
	for _, m := range s.Messages(g.ID) {
		if _, ok := byThread[m.ThreadID]; !ok {
			order = append(order, m.ThreadID)
		}
		byThread[m.ThreadID] = append(byThread[m.ThreadID], m)
	}
	switch len(rest) {
	case 0:
		start, end, next, ok := page(w, r.URL.Query(), len(order))
		if !ok {
			return
		}
		data := []any{}
		for _, id := range order[start:end] {
			data = append(data, thread(g, byThread[id]))
		}
		writePage(w, data, next)
	case 1:
		messages, ok := byThread[rest[0]]
		if !ok {
			writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
			return
		}
		writeData(w, thread(g, messages))
	default:
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
	}
}

func (s *Store) serveAttachment(w http.ResponseWriter, r *http.Request, g Grant, rest []string) {
	if len(rest) > 2 || (len(rest) == 2 && rest[1] != "download") {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	messageID := r.URL.Query().Get("message_id")
	if messageID == "" {
		// The wording of Nylas's own example error.
		writeError(w, http.StatusBadRequest, errInvalidRequest, "The message_id parameter is required.")
		return
	}
	att, raw, err := s.AttachmentContent(messageID, rest[0])
	if err != nil || att.GrantID != g.ID {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	if len(rest) == 1 {
		writeData(w, att)
		return
	}
	w.Header().Set("Content-Type", att.ContentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": att.Filename}))
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{"request_id": newUUID(), "data": data})
}

func writePage(w http.ResponseWriter, data []any, next string) {
	out := map[string]any{"request_id": newUUID(), "data": data}
	if next != "" {
		out["next_cursor"] = next
	}
	writeJSON(w, http.StatusOK, out)
}

func writeError(w http.ResponseWriter, status int, typ, message string) {
	writeJSON(w, status, map[string]any{"request_id": newUUID(), "error": map[string]string{"type": typ, "message": message}})
}

// Notification is the webhook Nylas sends about a message: the CloudEvents
// envelope of https://developer.nylas.com/docs/reference/notifications/messages/message-created/
// with the message as data.object. A ".truncated" type leaves out the body,
// as Nylas does for a payload over 1 MB.
type Notification struct {
	SpecVersion            string           `json:"specversion"`
	Type                   string           `json:"type"`
	Source                 string           `json:"source"`
	ID                     string           `json:"id"`
	Time                   int64            `json:"time"`
	WebhookDeliveryAttempt int              `json:"webhook_delivery_attempt"`
	Data                   NotificationData `json:"data"`
}

// NotificationData is a notification's data. GrantID is set on the tracking
// and send notifications, which carry the grant here as well as on the
// object; Reason and Error on message.send_failed.
type NotificationData struct {
	ApplicationID string         `json:"application_id"`
	GrantID       string         `json:"grant_id,omitempty"`
	Object        map[string]any `json:"object"`
	Reason        string         `json:"reason,omitempty"`
	Error         map[string]any `json:"error,omitempty"`
}

// Notify builds the notification of type event about m. Its object is the
// message as the API returns it by default: with its metadata, without
// headers.
func (s *Store) Notify(event string, m Message, at time.Time) Notification {
	raw, _ := json.Marshal(m.view(""))
	var object map[string]any
	_ = json.Unmarshal(raw, &object)
	if strings.HasSuffix(event, ".truncated") {
		delete(object, "body")
	}
	return Notification{
		SpecVersion:            "1.0",
		Type:                   event,
		Source:                 s.Source(m.GrantID),
		ID:                     newID(10),
		Time:                   at.Unix(),
		WebhookDeliveryAttempt: 1,
		Data:                   NotificationData{ApplicationID: s.ApplicationOf(m.GrantID), Object: object},
	}
}

// grantNotificationCodes are the codes of Nylas's grant notifications.
var grantNotificationCodes = map[string]int{"grant.expired": 25009, "grant.deleted": 25013, "grant.updated": 25014}

// NotifyGrant builds the notification of type event (grant.expired,
// grant.deleted or grant.updated) about g, from Nylas's system source.
func (s *Store) NotifyGrant(event string, g Grant, at time.Time) Notification {
	object := map[string]any{
		"code":           grantNotificationCodes[event],
		"grant_id":       g.ID,
		"integration_id": "localaws-" + g.Provider,
		"provider":       g.Provider,
		"email":          g.Email,
	}
	if event == "grant.expired" {
		object["grant_updated_at"] = g.CreatedAt
	}
	return Notification{
		SpecVersion:            "1.0",
		Type:                   event,
		Source:                 "/nylas/system",
		ID:                     newID(10),
		Time:                   at.Unix(),
		WebhookDeliveryAttempt: 1,
		Data:                   NotificationData{ApplicationID: s.ApplicationOf(g.ID), Object: object},
	}
}
