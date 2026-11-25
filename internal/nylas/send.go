package nylas

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// POST /v3/grants/{grant}/messages/send, as Nylas answered it on
// 2026-10-26 against a Gmail and an outlook.com grant (the table in
// github.com/semper-aviation/localaws/issues/4): the message is stored in
// the grant's Sent folder and answered as the stored copy, the
// Idempotency-Key is honoured for an hour per grant, and the knobs below
// make it slow or fail the way the live service can.

// Timing is how long a send takes to answer and when the Sent copy is
// announced: live, a send took 1.3–1.8 s (6 s with a PDF on Microsoft) and
// the copy's message.created came about 2 s after it.
type Timing struct {
	Latency           time.Duration
	AttachmentLatency time.Duration
	CopyDelay         time.Duration
	// CopyUpdated follows the copy's message.created with a message.updated,
	// as the copy moving from the Outbox to Sent sometimes produces.
	CopyUpdated bool
}

// DefaultTiming is what the live service measured.
var DefaultTiming = Timing{Latency: 1500 * time.Millisecond, AttachmentLatency: 6 * time.Second, CopyDelay: 2 * time.Second}

// Fault is what the next Remaining sends do instead of, or besides,
// sending. Kind is one of FaultKinds: "429" answers Rate limit error with
// Retry-After and sends nothing; "500", "502" and "504" answer that status
// and send nothing (Nylas caches a settled 5xx against the key, so a retry
// under the same key replays it); "hang" sends the mail, announces its copy,
// and holds the answer for Hang, past the client's timeout, so a retry under
// the same key meets the request still in flight; "drop" sends the mail and
// then closes the connection without answering, so a retry under the same
// key replays the answer the client never saw.
type Fault struct {
	Kind       string
	Remaining  int
	RetryAfter time.Duration
	Hang       time.Duration
}

// FaultKinds are the faults a send can be made to meet.
var FaultKinds = []string{"429", "500", "502", "504", "hang", "drop"}

// Sending is the send knobs as the internal API reports them.
type Sending struct {
	LatencySeconds           float64 `json:"latencySeconds"`
	AttachmentLatencySeconds float64 `json:"attachmentLatencySeconds"`
	CopyDelaySeconds         float64 `json:"copyDelaySeconds"`
	CopyUpdated              bool    `json:"copyUpdated"`
	Fault                    string  `json:"fault"`
	FaultRemaining           int     `json:"faultRemaining"`
	RetryAfterSeconds        float64 `json:"retryAfterSeconds"`
	HangSeconds              float64 `json:"hangSeconds"`
}

// Describe says what the next sends meet and how long they take.
func (x Sending) Describe() string {
	timing := fmt.Sprintf("a send takes %gs (%gs with an attachment); the Sent copy's message.created follows %gs later", x.LatencySeconds, x.AttachmentLatencySeconds, x.CopyDelaySeconds)
	if x.CopyUpdated {
		timing += ", then a message.updated"
	}
	sends := "sends"
	if x.FaultRemaining == 1 {
		sends = "send"
	}
	switch x.Fault {
	case "":
		return "sends answer normally; " + timing
	case "429":
		return fmt.Sprintf("the next %d %s answer 429 with Retry-After %gs, nothing sent; %s", x.FaultRemaining, sends, x.RetryAfterSeconds, timing)
	case "hang":
		return fmt.Sprintf("the next %d %s go out but answer only after %gs; %s", x.FaultRemaining, sends, x.HangSeconds, timing)
	case "drop":
		return fmt.Sprintf("the next %d %s go out, then the connection drops without an answer; %s", x.FaultRemaining, sends, timing)
	}
	return fmt.Sprintf("the next %d %s answer %s, nothing sent; %s", x.FaultRemaining, sends, x.Fault, timing)
}

// Timing returns the send timing.
func (s *Store) Timing() Timing {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timing
}

// SetTiming changes the send timing.
func (s *Store) SetTiming(t Timing) {
	s.mu.Lock()
	s.timing = t
	s.mu.Unlock()
}

// Fault returns the fault the next sends meet, if any.
func (s *Store) Fault() Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fault
}

// SetFault makes the next f.Remaining sends meet f; an empty Kind or a
// Remaining of 0 clears it. A 429 without a RetryAfter waits 30 s; a hang
// without a Hang lasts 160 s, past the 150 s Nylas asks clients to allow.
func (s *Store) SetFault(f Fault) error {
	if f.Kind != "" && !slices.Contains(FaultKinds, f.Kind) {
		return fmt.Errorf("a send fault is one of %s, not %q", strings.Join(FaultKinds, ", "), f.Kind)
	}
	if f.Remaining < 0 || f.RetryAfter < 0 || f.Hang < 0 {
		return errors.New("a fault's count, retry-after and hang cannot be negative")
	}
	if f.Kind == "" || f.Remaining == 0 {
		f = Fault{}
	}
	if f.Kind == "429" && f.RetryAfter == 0 {
		f.RetryAfter = 30 * time.Second
	}
	if f.Kind == "hang" && f.Hang == 0 {
		f.Hang = 160 * time.Second
	}
	s.mu.Lock()
	s.fault = f
	s.mu.Unlock()
	return nil
}

// Sending reports the send knobs.
func (s *Store) Sending() Sending {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, f := s.timing, s.fault
	return Sending{
		LatencySeconds: t.Latency.Seconds(), AttachmentLatencySeconds: t.AttachmentLatency.Seconds(), CopyDelaySeconds: t.CopyDelay.Seconds(), CopyUpdated: t.CopyUpdated,
		Fault: f.Kind, FaultRemaining: f.Remaining, RetryAfterSeconds: f.RetryAfter.Seconds(), HangSeconds: f.Hang.Seconds(),
	}
}

// takeFault returns the fault the send now starting meets, counting it down.
func (s *Store) takeFault() Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fault
	if f.Kind == "" {
		return Fault{}
	}
	s.fault.Remaining--
	if s.fault.Remaining <= 0 {
		s.fault = Fault{}
	}
	return f
}

// Error is an answer Nylas gives instead of data: the status, and the
// error.type and error.message of the body.
type Error struct {
	Status  int
	Type    string
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Type, e.Message) }

// SendRequest is the message a send posts, as JSON or as the message part
// of a multipart/form-data body (whose file parts become Attachments).
type SendRequest struct {
	To               participants      `json:"to"`
	Cc               participants      `json:"cc,omitempty"`
	Bcc              participants      `json:"bcc,omitempty"`
	ReplyTo          participants      `json:"reply_to,omitempty"`
	From             participants      `json:"from,omitempty"`
	Subject          string            `json:"subject"`
	Body             string            `json:"body"`
	ReplyToMessageID string            `json:"reply_to_message_id,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	CustomHeaders    []Header          `json:"custom_headers,omitempty"`
	Attachments      []SendAttachment  `json:"attachments,omitempty"`
	TrackingOptions  json.RawMessage   `json:"tracking_options,omitempty"`
	SendAt           int64             `json:"send_at,omitempty"`
	UseDraft         bool              `json:"use_draft,omitempty"`
	IsPlaintext      bool              `json:"is_plaintext,omitempty"`
}

// SendAttachment is a file to send: base64 content in JSON, or a file part.
type SendAttachment struct {
	Content            []byte `json:"content"`
	ContentType        string `json:"content_type"`
	Filename           string `json:"filename"`
	ContentID          string `json:"content_id,omitempty"`
	ContentDisposition string `json:"content_disposition,omitempty"`
}

// participants is a list of {name, email}; a single object is accepted
// too, as Nylas accepts one for from.
type participants []Participant

func (p *participants) UnmarshalJSON(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '{' {
		var one Participant
		if err := json.Unmarshal(raw, &one); err != nil {
			return err
		}
		*p = participants{one}
		return nil
	}
	var list []Participant
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	*p = list
	return nil
}

const (
	// Nylas limits a JSON send to 3 MB and a multipart one to 25 MB, the
	// whole request counted.
	jsonSendLimit      = 3 << 20
	multipartSendLimit = 25 << 20
	idempotencyKeyMax  = 256
)

// parseSend reads a send's body: JSON, or multipart/form-data with the
// message JSON in the part named message and each file in a part named by
// its content id (the client's name for it).
func parseSend(r *http.Request) (SendRequest, *Error) {
	var req SendRequest
	tooLarge := &Error{http.StatusRequestEntityTooLarge, errInvalidRequest, "Request too large: a JSON send is limited to 3 MB and a multipart send to 25 MB."}
	ct, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var message []byte
	var files []SendAttachment
	if ct == "multipart/form-data" {
		if r.ContentLength > multipartSendLimit {
			return req, tooLarge
		}
		reader := multipart.NewReader(io.LimitReader(r.Body, multipartSendLimit+1), params["boundary"])
		total := 0
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return req, &Error{http.StatusBadRequest, errInvalidRequest, "Malformed multipart body: " + err.Error()}
			}
			data, err := io.ReadAll(io.LimitReader(part, multipartSendLimit+1))
			if err != nil {
				return req, &Error{http.StatusBadRequest, errInvalidRequest, "Malformed multipart body: " + err.Error()}
			}
			if total += len(data); total > multipartSendLimit {
				return req, tooLarge
			}
			if part.FileName() == "" {
				if part.FormName() == "message" {
					message = data
				}
				continue
			}
			files = append(files, SendAttachment{Content: data, ContentType: part.Header.Get("Content-Type"), Filename: part.FileName(), ContentID: part.FormName()})
		}
		if message == nil {
			return req, &Error{http.StatusBadRequest, errInvalidRequest, "A multipart send needs a message part holding the message as JSON."}
		}
	} else {
		if r.ContentLength > jsonSendLimit {
			return req, tooLarge
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, jsonSendLimit+1))
		if err != nil || len(raw) > jsonSendLimit {
			return req, tooLarge
		}
		message = raw
	}
	if err := json.Unmarshal(message, &req); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return req, &Error{http.StatusBadRequest, errInvalidRequest, fmt.Sprintf("%s must be %s", typeErr.Field, expectedJSON(typeErr))}
		}
		return req, &Error{http.StatusBadRequest, "api.invalid_request_payload", "Invalid JSON payload format."}
	}
	req.Attachments = append(req.Attachments, files...)
	return req, nil
}

func expectedJSON(e *json.UnmarshalTypeError) string {
	switch {
	case e.Field == "metadata" || strings.HasPrefix(e.Field, "metadata."):
		return "an object of string values"
	case strings.HasSuffix(e.Type.String(), "participants"):
		return "a list of {name, email}"
	}
	return "a " + e.Type.String()
}

// fingerprint identifies what a send asks for, whatever bytes carried it:
// a re-encoded multipart body with the same message and files has the same
// fingerprint, as Nylas compares idempotent requests.
func fingerprint(req SendRequest) string {
	type file struct {
		Filename, ContentType, ContentID, ContentDisposition, Sum string
	}
	files := []file{}
	for _, a := range req.Attachments {
		sum := sha256.Sum256(a.Content)
		files = append(files, file{a.Filename, a.ContentType, a.ContentID, a.ContentDisposition, hex.EncodeToString(sum[:])})
	}
	raw, _ := json.Marshal(struct {
		SendRequest
		Attachments []file `json:"attachments"`
	}{req, files})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// idempotent is what a grant's Idempotency-Key answered, kept for an hour
// from the first request; inflight while that request is still running.
type idempotent struct {
	fingerprint string
	inflight    bool
	status      int
	header      http.Header
	body        []byte
	expires     time.Time
}

type claim int

const (
	claimed claim = iota
	claimReplay
	claimConcurrent
	claimMismatch
)

// claim takes an Idempotency-Key for a request, or says why it cannot.
func (s *Store) claim(grantID, key, fp string) (*idempotent, claim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, e := range s.idem {
		if now.After(e.expires) {
			delete(s.idem, k)
		}
	}
	k := grantID + "\x00" + key
	if e, ok := s.idem[k]; ok {
		switch {
		case e.inflight:
			return e, claimConcurrent
		case e.fingerprint != fp:
			return e, claimMismatch
		}
		return e, claimReplay
	}
	e := &idempotent{fingerprint: fp, inflight: true, expires: now.Add(time.Hour)}
	s.idem[k] = e
	return e, claimed
}

// answer is what a send is told.
type answer struct {
	status int
	header http.Header
	body   []byte
	// drop closes the connection instead of writing the answer.
	drop bool
}

func jsonAnswer(status int, v any) answer {
	body, _ := json.Marshal(v)
	return answer{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: append(body, '\n')}
}

func errorAnswer(e *Error) answer {
	return jsonAnswer(e.Status, map[string]any{"request_id": newUUID(), "error": map[string]string{"type": e.Type, "message": e.Message}})
}

func (a answer) write(w http.ResponseWriter) {
	for k, v := range a.header {
		w.Header()[k] = v
	}
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// serveSend answers POST /v3/grants/{grant}/messages/send.
func (s *Store) serveSend(w http.ResponseWriter, r *http.Request, g Grant) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusNotFound, errNotFoundType, "Resource not found.")
		return
	}
	if !g.MaySend() {
		// The wording Nylas used for a Microsoft grant without Mail.ReadWrite.
		writeError(w, http.StatusForbidden, "api.insufficient_scopes", "missing scope required to send email")
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) > idempotencyKeyMax {
		writeError(w, http.StatusBadRequest, "api.invalid_idempotency_key", "Idempotency-Key must be 256 characters or fewer.")
		return
	}
	req, apiErr := parseSend(r)
	if apiErr != nil {
		errorAnswer(apiErr).write(w)
		return
	}
	var entry *idempotent
	if key != "" {
		var c claim
		entry, c = s.claim(g.ID, key, fingerprint(req))
		switch c {
		case claimConcurrent:
			writeError(w, http.StatusConflict, "api.concurrent_idempotent_request", "A request with this Idempotency-Key is still in progress.")
			return
		case claimMismatch:
			writeError(w, http.StatusConflict, "api.invalid_idempotent_request", "This Idempotency-Key was already used with a different request.")
			return
		case claimReplay:
			s.mu.Lock()
			cached := answer{status: entry.status, header: entry.header.Clone(), body: entry.body}
			s.mu.Unlock()
			cached.header.Set("Idempotent-Response", "true")
			cached.write(w)
			return
		}
	}
	ans := s.performSend(g, req, r.URL.Query().Get("fields"))
	if entry != nil {
		s.mu.Lock()
		entry.inflight, entry.status, entry.header, entry.body = false, ans.status, ans.header.Clone(), ans.body
		s.mu.Unlock()
	}
	if ans.drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		// Without a connection to close (a recorder), nothing is written.
		return
	}
	ans.write(w)
}

// performSend is the send once its key is claimed: the fault it meets, the
// time it takes, the message stored and announced, and the answer.
func (s *Store) performSend(g Grant, req SendRequest, fields string) answer {
	fault := s.takeFault()
	switch fault.Kind {
	case "429":
		ans := errorAnswer(&Error{http.StatusTooManyRequests, "api.rate_limit_error", "Rate limit error."})
		ans.header.Set("Retry-After", strconv.Itoa(int(fault.RetryAfter.Seconds())))
		return ans
	case "500":
		return errorAnswer(&Error{http.StatusInternalServerError, "api.internal_error", "Internal error, contact administrator."})
	case "502":
		// A gateway's own answer, not Nylas's: no JSON to read.
		return answer{status: http.StatusBadGateway, header: http.Header{"Content-Type": {"text/html"}}, body: []byte("<html><body><h1>502 Bad Gateway</h1></body></html>\n")}
	case "504":
		return errorAnswer(&Error{http.StatusGatewayTimeout, "api.provider_error", "The provider did not answer in time."})
	}
	timing := s.Timing()
	wait := timing.Latency
	if len(req.Attachments) > 0 {
		wait = timing.AttachmentLatency
	}
	time.Sleep(wait)
	m, apiErr := s.Send(g.ID, req)
	if apiErr != nil {
		return errorAnswer(apiErr)
	}
	if s.OnSent != nil {
		s.OnSent(m)
	}
	if fault.Kind == "hang" {
		time.Sleep(fault.Hang)
	}
	ans := jsonAnswer(http.StatusOK, map[string]any{"request_id": newUUID(), "data": m.view(fields)})
	ans.drop = fault.Kind == "drop"
	return ans
}

// fakeIDPattern is the shape of this store's message ids; one that cannot
// be an id is malformed to the provider.
var fakeIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Send stores a message the grant sends in its Sent folder, as Nylas
// does, and returns the stored copy. It refuses as Nylas refuses: the
// provider's own wording for a malformed reply_to_message_id, 404 for a
// well-formed one the grant does not hold, 400 for tracking_options (a trial
// application's answer) unless the grant's application is one of
// TrackingApplications, whose sends keep them for the notifications that
// follow (delivery.go).
func (s *Store) Send(grantID string, req SendRequest) (Message, *Error) {
	bad := func(msg string) (Message, *Error) {
		return Message{}, &Error{http.StatusBadRequest, errInvalidRequest, msg}
	}
	var tracking TrackingOptions
	asksTracking := false
	if raw := bytes.TrimSpace(req.TrackingOptions); len(raw) > 0 && string(raw) != "null" {
		asksTracking = true
		if err := json.Unmarshal(raw, &tracking); err != nil {
			return bad("tracking_options must be an object of opens, links, thread_replies and label")
		}
	}
	if req.SendAt != 0 || req.UseDraft {
		return bad("send_at and use_draft are not supported by the local Nylas, which only sends now.")
	}
	if len(req.To) == 0 {
		return bad("to is required")
	}
	for field, list := range map[string]participants{"to": req.To, "cc": req.Cc, "bcc": req.Bcc, "reply_to": req.ReplyTo, "from": req.From} {
		for _, p := range list {
			if !strings.Contains(p.Email, "@") {
				return bad(fmt.Sprintf("%s: %q is not an email address", field, p.Email))
			}
		}
	}
	for _, a := range req.Attachments {
		if a.Filename == "" {
			return bad("attachments: each attachment needs a filename")
		}
	}
	for _, h := range req.CustomHeaders {
		if strings.TrimSpace(h.Name) == "" {
			return bad("custom_headers: each header needs a name")
		}
	}

	s.mu.Lock()
	g := s.grantLocked(grantID)
	if g == nil {
		s.mu.Unlock()
		return Message{}, &Error{http.StatusNotFound, errGrantNotFound, "Grant not found."}
	}
	if asksTracking && !s.TrackingApplications[s.applicationOfLocked(g.ID)] {
		s.mu.Unlock()
		return bad("Tracking options are not allowed for trial accounts. Please upgrade your account to enable this feature")
	}
	var parent *Message
	if id := req.ReplyToMessageID; id != "" {
		if !fakeIDPattern.MatchString(id) && g.Provider != "imap" {
			s.mu.Unlock()
			wording := "Invalid id value"
			if g.Provider == "microsoft" {
				wording = "Id is malformed."
			}
			return Message{}, &Error{http.StatusBadRequest, "api.provider_error", wording}
		}
		for _, m := range s.messages {
			if m.GrantID == g.ID && (m.ID == id || (g.Provider == "imap" && m.HeaderValue("Message-ID") == id)) {
				parent = m
				break
			}
		}
		if parent == nil {
			s.mu.Unlock()
			return Message{}, &Error{http.StatusNotFound, errNotFoundType, "Resource not found."}
		}
	}
	sent, _ := FindFolder(*g, `\Sent`)
	from := Participant{Name: g.Name, Email: g.Email}
	if len(req.From) == 1 && strings.EqualFold(req.From[0].Email, g.Email) && req.From[0].Name != "" {
		from.Name = req.From[0].Name
	}
	m := &Message{
		Object:      "message",
		ID:          newID(8),
		GrantID:     g.ID,
		ThreadID:    newID(8),
		Subject:     req.Subject,
		From:        []Participant{from},
		To:          []Participant(req.To),
		Cc:          []Participant(req.Cc),
		Bcc:         []Participant(req.Bcc),
		ReplyTo:     []Participant(req.ReplyTo),
		Date:        s.now().Unix(),
		Folders:     []string{sent.ID},
		Body:        req.Body,
		Attachments: []Attachment{},
		Headers:     []Header{{Name: "Message-ID", Value: messageID(*g)}},
	}
	if req.IsPlaintext {
		m.Snippet = snippet(req.Body)
	} else {
		m.Snippet = snippet(htmlText(req.Body))
	}
	if len(req.Metadata) > 0 {
		m.Metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			m.Metadata[k] = v
		}
	}
	if parent != nil {
		// Outlook files a reply whose subject changed in a new conversation;
		// Gmail keeps it in the thread. Both get the threading headers.
		m.ThreadID = parent.ThreadID
		if g.Provider == "microsoft" && baseSubject(req.Subject) != baseSubject(parent.Subject) {
			m.ThreadID = newID(8)
		}
		m.Headers = append(m.Headers, replyHeaders(*parent)...)
	}
	for _, h := range req.CustomHeaders {
		m.Headers = append(m.Headers, Header{Name: h.Name, Value: h.Value})
	}
	for _, a := range req.Attachments {
		inline := a.ContentID != "" && strings.Contains(req.Body, "cid:"+a.ContentID)
		att := Attachment{
			ID:          newID(12),
			GrantID:     g.ID,
			Filename:    a.Filename,
			ContentType: contentType(NewAttachment{Filename: a.Filename, ContentType: a.ContentType, Content: a.Content}),
			Size:        len(a.Content),
			IsInline:    inline,
		}
		if inline {
			att.ContentID = a.ContentID
		}
		att.ContentDisposition = a.ContentDisposition
		if att.ContentDisposition == "" {
			disposition := "attachment"
			if inline {
				disposition = "inline"
			}
			att.ContentDisposition = mime.FormatMediaType(disposition, map[string]string{"filename": a.Filename})
		}
		if err := os.WriteFile(filepath.Join(s.dir, att.ID), a.Content, 0o600); err != nil {
			s.mu.Unlock()
			return Message{}, &Error{http.StatusInternalServerError, "api.internal_error", err.Error()}
		}
		m.Attachments = append(m.Attachments, att)
	}
	s.messages = append(s.messages, m)
	if tracking != (TrackingOptions{}) {
		s.tracking[m.ID] = &tracked{Options: tracking}
	}
	out := m.clone()
	s.mu.Unlock()
	s.changed()
	return out, nil
}

var replyPrefix = regexp.MustCompile(`(?i)^\s*(re|fw|fwd)\s*:\s*`)

// baseSubject is a subject without its Re:/Fwd: prefixes, spacing and case,
// as a mail client compares subjects when threading.
func baseSubject(subject string) string {
	for {
		trimmed := replyPrefix.ReplaceAllString(subject, "")
		if trimmed == subject {
			break
		}
		subject = trimmed
	}
	return strings.ToLower(strings.Join(strings.Fields(subject), " "))
}
