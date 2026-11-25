// Package nylas is a local Nylas v3 Email API: grants, their folders,
// messages, threads and attachments, answered with Nylas's response
// envelopes and error shapes. Messages arrive through Compose (the inbound
// email simulator) rather than from a mailbox; the server then sends the
// message.created notification a real arrival would. The code's own sends
// (send.go) are stored in the grant's Sent folder and answered as Nylas
// answers them, idempotency and all.
package nylas

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Grant is a connected mailbox. Scope is what it consented to, as Nylas
// lists it (Google's scopes as https://www.googleapis.com/auth/… URLs,
// Microsoft's prefixed https://graph.microsoft.com/); GrantStatus is valid,
// or invalid once its credentials expired. ApplicationID is the Nylas
// application it belongs to, when that is not the store's: its notifications
// name that application (the API's grant object has no such field).
type Grant struct {
	ID            string   `json:"id"`
	Email         string   `json:"email"`
	Name          string   `json:"name,omitempty"`
	Provider      string   `json:"provider"`
	GrantStatus   string   `json:"grant_status"`
	Scope         []string `json:"scope"`
	CreatedAt     int64    `json:"created_at"`
	ApplicationID string   `json:"application_id,omitempty"`
}

const (
	googleScopePrefix = "https://www.googleapis.com/auth/"
	graphScopePrefix  = "https://graph.microsoft.com/"
)

// DefaultScopes are the scopes an operator sign-in asks for: Gmail's
// readonly, modify, send, compose and labels; Microsoft's Mail.Read,
// Mail.ReadWrite and Mail.Send. IMAP grants have none.
func DefaultScopes(provider string) []string {
	switch provider {
	case "google":
		return NormalizeScopes(provider, []string{"gmail.readonly", "gmail.modify", "gmail.send", "gmail.compose", "gmail.labels"})
	case "microsoft":
		return NormalizeScopes(provider, []string{"Mail.Read", "Mail.ReadWrite", "Mail.Send"})
	}
	return []string{}
}

// NormalizeScopes writes scopes as Nylas returns them for the provider: a
// bare Gmail scope gets its https://www.googleapis.com/auth/ prefix and a
// bare Graph permission https://graph.microsoft.com/, while URLs and the
// OpenID scopes (openid, email, profile, offline_access) stay as they are.
func NormalizeScopes(provider string, scopes []string) []string {
	out := []string{}
	for _, sc := range scopes {
		sc = strings.TrimSpace(sc)
		if sc == "" {
			continue
		}
		switch {
		case strings.Contains(sc, "://"), slices.Contains([]string{"openid", "email", "profile", "offline_access"}, strings.ToLower(sc)):
		case provider == "google":
			sc = googleScopePrefix + sc
		case provider == "microsoft":
			sc = graphScopePrefix + sc
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}

// scopeKey is a scope without its provider prefix, lower-cased, for
// comparing what a grant holds against Nylas's scope table.
func scopeKey(scope string) string {
	k := strings.ToLower(strings.TrimSpace(scope))
	k = strings.TrimPrefix(k, strings.ToLower(googleScopePrefix))
	return strings.TrimPrefix(k, strings.ToLower(graphScopePrefix))
}

func (g Grant) holds(scopes ...string) bool {
	held := map[string]bool{}
	for _, sc := range g.Scope {
		held[scopeKey(sc)] = true
	}
	for _, sc := range scopes {
		if !held[scopeKey(sc)] {
			return false
		}
	}
	return true
}

// MaySend reports whether the grant's scopes let it send, by Nylas's scope
// table: Google with gmail.send, gmail.compose or gmail.modify (or the full
// mail.google.com scope), Microsoft with Mail.Send and Mail.ReadWrite (or
// Mail.ReadWrite.Shared). IMAP grants have no scopes to check.
func (g Grant) MaySend() bool {
	switch g.Provider {
	case "google":
		return g.holds("gmail.send") || g.holds("gmail.compose") || g.holds("gmail.modify") || g.holds("https://mail.google.com/")
	case "microsoft":
		return g.holds("Mail.Send", "Mail.ReadWrite") || g.holds("Mail.Send", "Mail.ReadWrite.Shared")
	}
	return true
}

// Header is one RFC 822 header of a message.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Participant is a sender or recipient.
type Participant struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Attachment is a file's metadata, as messages and the attachments endpoint
// report it.
type Attachment struct {
	ID                 string `json:"id"`
	GrantID            string `json:"grant_id"`
	Filename           string `json:"filename"`
	ContentType        string `json:"content_type"`
	Size               int    `json:"size"`
	IsInline           bool   `json:"is_inline"`
	ContentID          string `json:"content_id,omitempty"`
	ContentDisposition string `json:"content_disposition,omitempty"`
}

// Message is an email as GET /v3/grants/{grant}/messages/{id} returns it.
// Metadata is what a send attached; Headers are the message's Message-ID,
// In-Reply-To and References and any custom headers a send set, which the
// API returns only when asked with ?fields= (see view) and a notification
// leaves out, as Nylas's do.
type Message struct {
	Object      string            `json:"object"`
	ID          string            `json:"id"`
	GrantID     string            `json:"grant_id"`
	ThreadID    string            `json:"thread_id"`
	Subject     string            `json:"subject"`
	From        []Participant     `json:"from"`
	To          []Participant     `json:"to"`
	Cc          []Participant     `json:"cc"`
	Bcc         []Participant     `json:"bcc"`
	ReplyTo     []Participant     `json:"reply_to"`
	Date        int64             `json:"date"`
	Folders     []string          `json:"folders"`
	Snippet     string            `json:"snippet"`
	Body        string            `json:"body"`
	Attachments []Attachment      `json:"attachments"`
	Unread      bool              `json:"unread"`
	Starred     bool              `json:"starred"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Headers     []Header          `json:"headers,omitempty"`
}

// HeaderValue is a header's value, by name ignoring case; "" when unset.
func (m Message) HeaderValue(name string) string {
	for _, h := range m.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

// view is the message as the API returns it for a fields parameter: without
// headers (standard, the default), with Message-ID, In-Reply-To and
// References (include_basic_headers), or with every header (include_headers).
func (m Message) view(fields string) Message {
	out := m.clone()
	switch fields {
	case "include_headers":
	case "include_basic_headers":
		var basic []Header
		for _, h := range out.Headers {
			if slices.Contains([]string{"message-id", "in-reply-to", "references"}, strings.ToLower(h.Name)) {
				basic = append(basic, h)
			}
		}
		out.Headers = basic
	default:
		out.Headers = nil
	}
	return out
}

// Folder is a system folder of a grant.
type Folder struct {
	ID         string
	Name       string
	Attributes []string
}

// Delivery is one notification sent about a message, and what the webhook
// function answered.
type Delivery struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	WebhookID  string    `json:"webhookId,omitempty"`
	Function   string    `json:"function,omitempty"`
	Status     int       `json:"status,omitempty"`
	Response   string    `json:"response,omitempty"`
	Invocation string    `json:"invocation,omitempty"`
	OutboxID   string    `json:"outboxId,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// Compose describes a message to put in a mailbox. Addresses are "Name
// <email>" or a bare address; one entry may list several, comma-separated.
type Compose struct {
	// Grant is the mailbox's grant id or email. Without it the mailbox is
	// the replied-to message's, the sender's for SENT and DRAFT, else the
	// first recipient that has a grant (or the first recipient, which then
	// gets one).
	Grant   string   `json:"grant,omitempty"`
	From    string   `json:"from,omitempty"`
	To      []string `json:"to,omitempty"`
	Cc      []string `json:"cc,omitempty"`
	Bcc     []string `json:"bcc,omitempty"`
	ReplyTo []string `json:"replyTo,omitempty"`
	Subject string   `json:"subject,omitempty"`
	// Body is plain text, turned into simple HTML, unless HTML is set.
	Body string `json:"body,omitempty"`
	HTML bool   `json:"html,omitempty"`
	// Folder is a folder id, name or attribute (INBOX, SENT, Drafts…);
	// INBOX when empty.
	Folder string `json:"folder,omitempty"`
	// InReplyTo is a message id: the new one joins its thread.
	InReplyTo   string          `json:"inReplyTo,omitempty"`
	Unread      *bool           `json:"unread,omitempty"`
	Starred     bool            `json:"starred,omitempty"`
	Attachments []NewAttachment `json:"attachments,omitempty"`
}

// NewAttachment is a file to attach; Content is base64 in JSON.
type NewAttachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"contentType,omitempty"`
	Content     []byte `json:"content"`
	Inline      bool   `json:"inline,omitempty"`
	ContentID   string `json:"contentId,omitempty"`
}

// Patch changes a message's flags or folders; nil fields stay as they are.
type Patch struct {
	Unread  *bool     `json:"unread,omitempty"`
	Starred *bool     `json:"starred,omitempty"`
	Folders *[]string `json:"folders,omitempty"`
}

// Store holds the grants and their mail.
type Store struct {
	// ApplicationID is the data.application_id of notifications about a
	// grant that names no application of its own.
	ApplicationID string
	// TrackingApplications are the applications, by id, whose sends may
	// carry tracking_options. The others refuse them, as a trial application
	// does.
	TrackingApplications map[string]bool
	// OnChange is called after anything changes, for persistence.
	OnChange func()
	// OnUpdate is called (unlocked) after the API changes a message, so the
	// message.updated notification Nylas would send can go out.
	OnUpdate func(Message)
	// OnSent is called (unlocked) once the send endpoint stored a message in
	// the grant's Sent folder, so the copy's message.created can follow.
	OnSent func(Message)
	// OnReplied is called (unlocked) once Compose stored a reply in the
	// thread of a message sent with thread_replies tracking, so the
	// thread.replied notification Nylas would send can go out.
	OnReplied func(sent, reply Message)

	mu         sync.Mutex
	dir        string
	configured []Grant
	grants     []Grant
	// deleted holds grants deleted since the last reset: a configured one
	// stays gone across restarts until it is made valid again.
	deleted    []Grant
	messages   []*Message
	deliveries map[string][]Delivery
	// tracking is, by message id, what each tracked or opened message holds.
	tracking map[string]*tracked
	now      func() time.Time

	timing Timing
	fault  Fault
	idem   map[string]*idempotent
}

// New keeps attachment bytes under dir and starts with the configured
// grants (a provider defaults to google, a status to valid, and nil scopes
// to the provider's defaults).
func New(dir string, grants []Grant) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{ApplicationID: "localaws", dir: dir, deliveries: map[string][]Delivery{}, tracking: map[string]*tracked{}, now: time.Now, timing: DefaultTiming, idem: map[string]*idempotent{}}
	for _, g := range grants {
		if g.ID == "" || g.Email == "" {
			return nil, fmt.Errorf("a Nylas grant needs a grantId and an email (got %+v)", g)
		}
		if g.Provider == "" {
			g.Provider = "google"
		}
		if g.GrantStatus == "" {
			g.GrantStatus = "valid"
		}
		if g.GrantStatus != "valid" && g.GrantStatus != "invalid" {
			return nil, fmt.Errorf("a Nylas grant's status is valid or invalid (got %q for %s)", g.GrantStatus, g.ID)
		}
		if g.Scope == nil {
			g.Scope = DefaultScopes(g.Provider)
		} else {
			g.Scope = NormalizeScopes(g.Provider, g.Scope)
		}
		g.Email = strings.ToLower(g.Email)
		if g.CreatedAt == 0 {
			g.CreatedAt = s.now().Unix()
		}
		s.configured = append(s.configured, g)
	}
	s.grants = cloneGrants(s.configured)
	return s, nil
}

func cloneGrants(in []Grant) []Grant {
	out := make([]Grant, len(in))
	for i, g := range in {
		g.Scope = slices.Clone(g.Scope)
		out[i] = g
	}
	return out
}

func (s *Store) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// Grants lists every grant, configured ones first.
func (s *Store) Grants() []Grant {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneGrants(s.grants)
}

// DeletedGrant finds a grant deleted since the last reset, for the
// grant.deleted notification about it.
func (s *Store) DeletedGrant(ref string) (Grant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.deleted {
		if g.ID == ref || strings.EqualFold(g.Email, ref) {
			return g, true
		}
	}
	return Grant{}, false
}

// SetGrantStatus marks a grant valid or invalid (its credentials expired).
// Making a deleted configured grant valid again brings it back.
func (s *Store) SetGrantStatus(ref, status string) (Grant, error) {
	if status != "valid" && status != "invalid" {
		return Grant{}, fmt.Errorf("a grant's status is valid or invalid, not %q", status)
	}
	s.mu.Lock()
	g := s.grantLocked(ref)
	if g == nil && status == "valid" {
		for i, c := range s.configured {
			if c.ID == ref || strings.EqualFold(c.Email, ref) {
				s.deleted = slices.DeleteFunc(s.deleted, func(d Grant) bool { return d.ID == c.ID })
				s.grants = append(s.grants, cloneGrants(s.configured[i : i+1])[0])
				g = &s.grants[len(s.grants)-1]
				break
			}
		}
	}
	if g == nil {
		s.mu.Unlock()
		return Grant{}, fmt.Errorf("no grant %s", ref)
	}
	g.GrantStatus = status
	out := *g
	s.mu.Unlock()
	s.changed()
	return out, nil
}

// DeleteGrant forgets a grant and its mail, as deleting it in Nylas does;
// the API then answers grant.not_found for it.
func (s *Store) DeleteGrant(ref string) (Grant, error) {
	s.mu.Lock()
	g := s.grantLocked(ref)
	if g == nil {
		s.mu.Unlock()
		return Grant{}, fmt.Errorf("no grant %s", ref)
	}
	gone := *g
	s.grants = slices.DeleteFunc(s.grants, func(x Grant) bool { return x.ID == gone.ID })
	s.deleted = append(s.deleted, gone)
	kept := s.messages[:0]
	for _, m := range s.messages {
		if m.GrantID != gone.ID {
			kept = append(kept, m)
			continue
		}
		delete(s.deliveries, m.ID)
		delete(s.tracking, m.ID)
		for _, a := range m.Attachments {
			_ = os.Remove(filepath.Join(s.dir, a.ID))
		}
	}
	s.messages = kept
	s.mu.Unlock()
	s.changed()
	return gone, nil
}

// Grant finds a grant by id or email.
func (s *Store) Grant(ref string) (Grant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.grantLocked(ref)
	if g == nil {
		return Grant{}, false
	}
	return *g, true
}

func (s *Store) grantLocked(ref string) *Grant {
	for i := range s.grants {
		if s.grants[i].ID == ref || strings.EqualFold(s.grants[i].Email, ref) {
			return &s.grants[i]
		}
	}
	return nil
}

// ensureGrantLocked returns the grant for an address, creating one (a
// Google mailbox) on first use.
func (s *Store) ensureGrantLocked(p Participant) *Grant {
	if g := s.grantLocked(p.Email); g != nil {
		return g
	}
	s.grants = append(s.grants, Grant{ID: newUUID(), Email: strings.ToLower(p.Email), Name: p.Name, Provider: "google", GrantStatus: "valid", Scope: DefaultScopes("google"), CreatedAt: s.now().Unix()})
	return &s.grants[len(s.grants)-1]
}

// Folders are a grant's system folders: Gmail's label ids for Google,
// opaque ids (as Microsoft and IMAP have) otherwise, so code that finds
// the Sent folder by its attribute is exercised.
func Folders(g Grant) []Folder {
	type spec struct{ id, name, attr string }
	var specs []spec
	switch g.Provider {
	case "google":
		specs = []spec{{"INBOX", "INBOX", `\Inbox`}, {"SENT", "SENT", `\Sent`}, {"DRAFT", "DRAFT", `\Drafts`}, {"TRASH", "TRASH", `\Trash`}, {"SPAM", "SPAM", `\Junk`}}
	case "microsoft":
		specs = []spec{{"", "Inbox", `\Inbox`}, {"", "Sent Items", `\Sent`}, {"", "Drafts", `\Drafts`}, {"", "Deleted Items", `\Trash`}, {"", "Junk Email", `\Junk`}}
	default:
		specs = []spec{{"", "INBOX", `\Inbox`}, {"", "Sent", `\Sent`}, {"", "Drafts", `\Drafts`}, {"", "Trash", `\Trash`}, {"", "Junk", `\Junk`}}
	}
	out := make([]Folder, len(specs))
	for i, f := range specs {
		id := f.id
		if id == "" {
			sum := sha256.Sum256([]byte(g.ID + "/" + f.name))
			id = hex.EncodeToString(sum[:12])
		}
		out[i] = Folder{ID: id, Name: f.name, Attributes: []string{f.attr}}
	}
	return out
}

// FindFolder resolves a folder id, name or attribute ("SENT", "Sent Items",
// "drafts" for \Drafts), ignoring case.
func FindFolder(g Grant, ref string) (Folder, bool) {
	for _, f := range Folders(g) {
		if strings.EqualFold(f.ID, ref) || strings.EqualFold(f.Name, ref) {
			return f, true
		}
	}
	for _, f := range Folders(g) {
		for _, a := range f.Attributes {
			if strings.EqualFold(strings.TrimPrefix(a, `\`), strings.TrimPrefix(ref, `\`)) {
				return f, true
			}
		}
	}
	return Folder{}, false
}

// outgoing reports whether a folder holds the mailbox's own mail.
func outgoing(f Folder) bool {
	return slices.Contains(f.Attributes, `\Sent`) || slices.Contains(f.Attributes, `\Drafts`)
}

// Compose stores a message in a mailbox and returns it.
func (s *Store) Compose(c Compose) (Message, error) {
	from, err := addresses(c.From)
	if err != nil {
		return Message{}, fmt.Errorf("from: %w", err)
	}
	if len(from) > 1 {
		return Message{}, errors.New("from: one address")
	}
	to, err := addresses(c.To...)
	if err != nil {
		return Message{}, fmt.Errorf("to: %w", err)
	}
	cc, err := addresses(c.Cc...)
	if err != nil {
		return Message{}, fmt.Errorf("cc: %w", err)
	}
	bcc, err := addresses(c.Bcc...)
	if err != nil {
		return Message{}, fmt.Errorf("bcc: %w", err)
	}
	replyTo, err := addresses(c.ReplyTo...)
	if err != nil {
		return Message{}, fmt.Errorf("replyTo: %w", err)
	}
	for _, a := range c.Attachments {
		if a.Filename == "" {
			return Message{}, errors.New("an attachment needs a filename")
		}
	}

	s.mu.Lock()
	var parent *Message
	if c.InReplyTo != "" {
		if parent = s.messageLocked(c.InReplyTo); parent == nil {
			s.mu.Unlock()
			return Message{}, fmt.Errorf("inReplyTo: no message %s", c.InReplyTo)
		}
	}
	grant, err := s.composeGrantLocked(c, parent, from, to, cc, bcc)
	if err != nil {
		s.mu.Unlock()
		return Message{}, err
	}
	folderRef := c.Folder
	if folderRef == "" {
		folderRef = "INBOX"
	}
	folder, ok := FindFolder(*grant, folderRef)
	if !ok {
		s.mu.Unlock()
		return Message{}, fmt.Errorf("folder: %s has no folder %q", grant.Email, folderRef)
	}
	own := Participant{Name: grant.Name, Email: grant.Email}
	if parent != nil {
		// A reply goes back to the other side of the parent message.
		other := parent.From
		if len(parent.From) > 0 && strings.EqualFold(parent.From[0].Email, grant.Email) {
			other = parent.To
		} else if len(parent.ReplyTo) > 0 {
			other = parent.ReplyTo
		}
		if outgoing(folder) {
			if len(from) == 0 {
				from = []Participant{own}
			}
			if len(to) == 0 {
				to = slices.Clone(other)
			}
		} else {
			if len(from) == 0 && len(other) > 0 {
				from = other[:1]
			}
			if len(to) == 0 {
				to = []Participant{own}
			}
		}
		if c.Subject == "" {
			c.Subject = parent.Subject
			if !strings.HasPrefix(strings.ToLower(c.Subject), "re:") {
				c.Subject = "Re: " + c.Subject
			}
		}
	}
	if len(from) == 0 && outgoing(folder) {
		from = []Participant{own}
	}
	if len(from) == 0 {
		s.mu.Unlock()
		return Message{}, errors.New("from is required for an inbound message")
	}
	if len(to)+len(cc)+len(bcc) == 0 {
		s.mu.Unlock()
		return Message{}, errors.New("to is required")
	}
	m := &Message{
		Object:      "message",
		ID:          newID(8),
		GrantID:     grant.ID,
		ThreadID:    newID(8),
		Subject:     c.Subject,
		From:        from,
		To:          to,
		Cc:          cc,
		Bcc:         bcc,
		ReplyTo:     replyTo,
		Date:        s.now().Unix(),
		Folders:     []string{folder.ID},
		Attachments: []Attachment{},
		Unread:      !outgoing(folder),
		Starred:     c.Starred,
	}
	if parent != nil {
		m.ThreadID = parent.ThreadID
	}
	if outgoing(folder) {
		m.Headers = []Header{{Name: "Message-ID", Value: messageID(*grant)}}
	} else {
		m.Headers = []Header{{Name: "Message-ID", Value: "<" + newID(16) + "@" + domainOf(from[0].Email) + ">"}}
	}
	if parent != nil {
		m.Headers = append(m.Headers, replyHeaders(*parent)...)
	}
	if c.Unread != nil {
		m.Unread = *c.Unread
	}
	if c.HTML {
		m.Body = c.Body
		m.Snippet = snippet(htmlText(c.Body))
	} else {
		m.Body = textHTML(c.Body)
		m.Snippet = snippet(c.Body)
	}
	for _, a := range c.Attachments {
		att := Attachment{
			ID:          newID(12),
			GrantID:     grant.ID,
			Filename:    a.Filename,
			ContentType: contentType(a),
			Size:        len(a.Content),
			IsInline:    a.Inline,
			ContentID:   a.ContentID,
		}
		disposition := "attachment"
		if a.Inline {
			disposition = "inline"
		}
		att.ContentDisposition = mime.FormatMediaType(disposition, map[string]string{"filename": a.Filename})
		if err := os.WriteFile(filepath.Join(s.dir, att.ID), a.Content, 0o600); err != nil {
			s.mu.Unlock()
			return Message{}, err
		}
		m.Attachments = append(m.Attachments, att)
	}
	s.messages = append(s.messages, m)
	out := m.clone()
	// A reply in the thread of a message sent with thread_replies tracking
	// is reported: the oldest such message of the thread is the tracked one.
	var replied *Message
	if parent != nil {
		for _, other := range s.messages {
			if t := s.tracking[other.ID]; t != nil && t.Options.ThreadReplies && other.GrantID == m.GrantID && other.ThreadID == m.ThreadID {
				sent := other.clone()
				replied = &sent
				break
			}
		}
	}
	s.mu.Unlock()
	s.changed()
	if replied != nil && s.OnReplied != nil {
		s.OnReplied(*replied, out)
	}
	return out, nil
}

func (s *Store) composeGrantLocked(c Compose, parent *Message, from, to, cc, bcc []Participant) (*Grant, error) {
	switch {
	case c.Grant != "":
		if g := s.grantLocked(c.Grant); g != nil {
			return g, nil
		}
		if !strings.Contains(c.Grant, "@") {
			return nil, fmt.Errorf("grant: no grant %s", c.Grant)
		}
		return s.ensureGrantLocked(Participant{Email: c.Grant}), nil
	case parent != nil:
		return s.grantLocked(parent.GrantID), nil
	}
	// The mailbox's own mail is filed under the sender's grant.
	if ref := c.Folder; ref != "" && len(from) == 1 {
		probe := Grant{ID: "probe", Provider: "google"}
		if g := s.grantLocked(from[0].Email); g != nil {
			probe = *g
		}
		if f, ok := FindFolder(probe, ref); ok && outgoing(f) {
			return s.ensureGrantLocked(from[0]), nil
		}
	}
	recipients := slices.Concat(to, cc, bcc)
	for _, p := range recipients {
		if g := s.grantLocked(p.Email); g != nil {
			return g, nil
		}
	}
	if len(recipients) == 0 {
		return nil, errors.New("to is required")
	}
	return s.ensureGrantLocked(recipients[0]), nil
}

func contentType(a NewAttachment) string {
	if a.ContentType != "" {
		return a.ContentType
	}
	if t := mime.TypeByExtension(filepath.Ext(a.Filename)); t != "" {
		return t
	}
	return http.DetectContentType(a.Content)
}

// Message returns one message.
func (s *Store) Message(id string) (Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.messageLocked(id)
	if m == nil {
		return Message{}, false
	}
	return m.clone(), true
}

// Find returns the message ref names: an id, or the newest for "" or
// "latest".
func (s *Store) Find(ref string) (Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref == "" || ref == "latest" {
		if len(s.messages) == 0 {
			return Message{}, false
		}
		return s.messages[len(s.messages)-1].clone(), true
	}
	m := s.messageLocked(ref)
	if m == nil {
		return Message{}, false
	}
	return m.clone(), true
}

func (s *Store) messageLocked(id string) *Message {
	for _, m := range s.messages {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// Messages lists a grant's messages ("" for every grant), newest first.
func (s *Store) Messages(grantID string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Message{}
	for i := len(s.messages) - 1; i >= 0; i-- {
		if grantID == "" || s.messages[i].GrantID == grantID {
			out = append(out, s.messages[i].clone())
		}
	}
	return out
}

// Update applies a patch. Folders must be the grant's folder ids.
func (s *Store) Update(id string, p Patch) (Message, error) {
	s.mu.Lock()
	m := s.messageLocked(id)
	if m == nil {
		s.mu.Unlock()
		return Message{}, errNotFound
	}
	if p.Folders != nil {
		g := s.grantLocked(m.GrantID)
		var folders []string
		for _, ref := range *p.Folders {
			f, ok := FindFolder(*g, ref)
			if !ok {
				s.mu.Unlock()
				return Message{}, fmt.Errorf("no folder %q", ref)
			}
			folders = append(folders, f.ID)
		}
		m.Folders = folders
	}
	if p.Unread != nil {
		m.Unread = *p.Unread
	}
	if p.Starred != nil {
		m.Starred = *p.Starred
	}
	out := m.clone()
	s.mu.Unlock()
	s.changed()
	return out, nil
}

// AttachmentContent returns an attachment of a message and its bytes.
func (s *Store) AttachmentContent(messageID, attachmentID string) (Attachment, []byte, error) {
	att, ok := s.attachment(messageID, attachmentID)
	if !ok {
		return Attachment{}, nil, errNotFound
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, att.ID))
	return att, raw, err
}

func (s *Store) attachment(messageID, attachmentID string) (Attachment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.messageLocked(messageID)
	if m == nil {
		return Attachment{}, false
	}
	for _, a := range m.Attachments {
		if a.ID == attachmentID {
			return a, true
		}
	}
	return Attachment{}, false
}

// AddDelivery records a notification sent about a message.
func (s *Store) AddDelivery(messageID string, d Delivery) {
	if d.At.IsZero() {
		d.At = s.now()
	}
	s.mu.Lock()
	if s.messageLocked(messageID) == nil {
		s.mu.Unlock()
		return
	}
	s.deliveries[messageID] = append(s.deliveries[messageID], d)
	s.mu.Unlock()
	s.changed()
}

// Deliveries lists the notifications sent about a message, oldest first.
func (s *Store) Deliveries(messageID string) []Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Delivery{}, s.deliveries[messageID]...)
}

// Source is a notification's source for a grant's provider, as Nylas
// documents it for Google ("/google/emails/realtime").
func (s *Store) Source(grantID string) string {
	provider := "google"
	if g, ok := s.Grant(grantID); ok {
		provider = g.Provider
	}
	return "/" + provider + "/emails/realtime"
}

func (m *Message) clone() Message {
	out := *m
	out.From = slices.Clone(m.From)
	out.To = slices.Clone(m.To)
	out.Cc = slices.Clone(m.Cc)
	out.Bcc = slices.Clone(m.Bcc)
	out.ReplyTo = slices.Clone(m.ReplyTo)
	out.Folders = slices.Clone(m.Folders)
	out.Attachments = slices.Clone(m.Attachments)
	out.Headers = slices.Clone(m.Headers)
	if m.Metadata != nil {
		out.Metadata = make(map[string]string, len(m.Metadata))
		for k, v := range m.Metadata {
			out.Metadata[k] = v
		}
	}
	for _, p := range []*[]Participant{&out.From, &out.To, &out.Cc, &out.Bcc, &out.ReplyTo} {
		if *p == nil {
			*p = []Participant{}
		}
	}
	if out.Folders == nil {
		out.Folders = []string{}
	}
	if out.Attachments == nil {
		out.Attachments = []Attachment{}
	}
	return out
}

type snapshot struct {
	Grants     []Grant               `json:"grants"`
	Deleted    []Grant               `json:"deleted,omitempty"`
	Messages   []*Message            `json:"messages"`
	Deliveries map[string][]Delivery `json:"deliveries"`
	Tracking   map[string]*tracked   `json:"tracking,omitempty"`
}

// Snapshot is what survives a restart (attachment bytes are files already).
func (s *Store) Snapshot() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	messages := make([]*Message, len(s.messages))
	for i, m := range s.messages {
		c := m.clone()
		messages[i] = &c
	}
	deliveries := make(map[string][]Delivery, len(s.deliveries))
	for k, v := range s.deliveries {
		deliveries[k] = slices.Clone(v)
	}
	tracking := make(map[string]*tracked, len(s.tracking))
	for k, v := range s.tracking {
		tracking[k] = &tracked{Options: v.Options, Opens: slices.Clone(v.Opens)}
	}
	return snapshot{Grants: cloneGrants(s.grants), Deleted: cloneGrants(s.deleted), Messages: messages, Deliveries: deliveries, Tracking: tracking}
}

// Restore loads a snapshot. The configured grants keep what localaws.json
// says, apart from a status changed or a deletion made since; grants made
// on first use come back.
func (s *Store) Restore(raw []byte) error {
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range snap.Grants {
		if have := s.grantLocked(g.ID); have != nil {
			if g.GrantStatus == "invalid" {
				have.GrantStatus = g.GrantStatus
			}
			continue
		}
		if s.grantLocked(g.Email) == nil {
			if g.GrantStatus == "" {
				g.GrantStatus = "valid"
			}
			if g.Scope == nil {
				g.Scope = DefaultScopes(g.Provider)
			}
			s.grants = append(s.grants, g)
		}
	}
	for _, g := range snap.Deleted {
		s.grants = slices.DeleteFunc(s.grants, func(x Grant) bool { return x.ID == g.ID })
		s.deleted = append(s.deleted, g)
	}
	s.messages = append(snap.Messages, s.messages...)
	for k, v := range snap.Deliveries {
		s.deliveries[k] = append(v, s.deliveries[k]...)
	}
	for k, v := range snap.Tracking {
		if v != nil && s.tracking[k] == nil {
			s.tracking[k] = v
		}
	}
	return nil
}

// Reset forgets the mail, the grants made on first use, what happened to
// the configured ones, and the send knobs.
func (s *Store) Reset() {
	s.mu.Lock()
	s.grants = cloneGrants(s.configured)
	s.deleted = nil
	s.messages = nil
	s.deliveries = map[string][]Delivery{}
	s.tracking = map[string]*tracked{}
	s.fault = Fault{}
	s.idem = map[string]*idempotent{}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(s.dir, e.Name()))
	}
	s.mu.Unlock()
	s.changed()
}

var errNotFound = errors.New("not found")

// addresses parses entries of "Name <email>" or bare addresses, each of
// which may hold several separated by commas.
func addresses(entries ...string) ([]Participant, error) {
	out := []Participant{}
	for _, e := range entries {
		if strings.TrimSpace(e) == "" {
			continue
		}
		list, err := mail.ParseAddressList(e)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address list: %w", e, err)
		}
		for _, a := range list {
			out = append(out, Participant{Name: a.Name, Email: a.Address})
		}
	}
	return out, nil
}

// domainOf is the domain of an address, for a Message-ID.
func domainOf(email string) string {
	if _, domain, ok := strings.Cut(email, "@"); ok && domain != "" {
		return strings.ToLower(domain)
	}
	return "localaws"
}

// messageID makes the Message-ID a provider gives a message it sends:
// Gmail's <…@mail.gmail.com>, Exchange Online's
// <…@….namprd00.prod.outlook.com>, else one on the mailbox's domain.
func messageID(g Grant) string {
	switch g.Provider {
	case "google":
		return "<CA+" + base64.RawURLEncoding.EncodeToString(randBytes(36)) + "@mail.gmail.com>"
	case "microsoft":
		server := "SJ0PR00MB0000"
		return "<" + server + strings.ToUpper(newID(16)) + "@" + server + ".namprd00.prod.outlook.com>"
	}
	return "<" + newID(16) + "@" + domainOf(g.Email) + ">"
}

// replyHeaders are the threading headers of a reply to parent: In-Reply-To
// names its Message-ID, References its References followed by it.
func replyHeaders(parent Message) []Header {
	id := parent.HeaderValue("Message-ID")
	if id == "" {
		return nil
	}
	refs := id
	if r := parent.HeaderValue("References"); r != "" {
		refs = r + " " + id
	}
	return []Header{{Name: "In-Reply-To", Value: id}, {Name: "References", Value: refs}}
}

// textHTML is the simple HTML a mail client makes of plain text.
func textHTML(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = html.EscapeString(l)
	}
	return `<div dir="ltr">` + strings.Join(lines, "<br>\n") + "</div>\n"
}

// htmlText is the visible text of an HTML body, for its snippet.
func htmlText(body string) string {
	var b strings.Builder
	lower := strings.ToLower(body)
	for i := 0; i < len(body); {
		switch {
		case strings.HasPrefix(lower[i:], "<style") || strings.HasPrefix(lower[i:], "<script"):
			tag := "</style>"
			if strings.HasPrefix(lower[i:], "<script") {
				tag = "</script>"
			}
			end := strings.Index(lower[i:], tag)
			if end < 0 {
				i = len(body)
			} else {
				i += end + len(tag)
			}
		case body[i] == '<':
			end := strings.IndexByte(body[i:], '>')
			if end < 0 {
				i = len(body)
			} else {
				i += end + 1
			}
			b.WriteByte(' ')
		default:
			b.WriteByte(body[i])
			i++
		}
	}
	return html.UnescapeString(b.String())
}

// snippet is the start of the text, whitespace collapsed, as Gmail cuts it.
func snippet(text string) string {
	words := strings.Join(strings.Fields(text), " ")
	if r := []rune(words); len(r) > 200 {
		return string(r[:200])
	}
	return words
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func newID(n int) string {
	return hex.EncodeToString(randBytes(n))
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
