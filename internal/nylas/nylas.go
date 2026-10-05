// Package nylas is a local Nylas v3 Email API: grants, their folders,
// messages, threads and attachments, answered with Nylas's response
// envelopes and error shapes. Messages arrive through Compose (the inbound
// email simulator) rather than from a mailbox; the server then sends the
// message.created notification a real arrival would.
package nylas

import (
	"crypto/rand"
	"crypto/sha256"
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

// Grant is a connected mailbox.
type Grant struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Name      string `json:"name,omitempty"`
	Provider  string `json:"provider"`
	CreatedAt int64  `json:"created_at"`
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
type Message struct {
	Object      string        `json:"object"`
	ID          string        `json:"id"`
	GrantID     string        `json:"grant_id"`
	ThreadID    string        `json:"thread_id"`
	Subject     string        `json:"subject"`
	From        []Participant `json:"from"`
	To          []Participant `json:"to"`
	Cc          []Participant `json:"cc"`
	Bcc         []Participant `json:"bcc"`
	ReplyTo     []Participant `json:"reply_to"`
	Date        int64         `json:"date"`
	Folders     []string      `json:"folders"`
	Snippet     string        `json:"snippet"`
	Body        string        `json:"body"`
	Attachments []Attachment  `json:"attachments"`
	Unread      bool          `json:"unread"`
	Starred     bool          `json:"starred"`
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
	// ApplicationID is the data.application_id of notifications.
	ApplicationID string
	// OnChange is called after anything changes, for persistence.
	OnChange func()
	// OnUpdate is called (unlocked) after the API changes a message, so the
	// message.updated notification Nylas would send can go out.
	OnUpdate func(Message)

	mu         sync.Mutex
	dir        string
	configured []Grant
	grants     []Grant
	messages   []*Message
	deliveries map[string][]Delivery
	now        func() time.Time
}

// New keeps attachment bytes under dir and starts with the configured
// grants (a provider defaults to google).
func New(dir string, grants []Grant) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{ApplicationID: "localaws", dir: dir, deliveries: map[string][]Delivery{}, now: time.Now}
	for _, g := range grants {
		if g.ID == "" || g.Email == "" {
			return nil, fmt.Errorf("a Nylas grant needs a grantId and an email (got %+v)", g)
		}
		if g.Provider == "" {
			g.Provider = "google"
		}
		g.Email = strings.ToLower(g.Email)
		if g.CreatedAt == 0 {
			g.CreatedAt = s.now().Unix()
		}
		s.configured = append(s.configured, g)
	}
	s.grants = slices.Clone(s.configured)
	return s, nil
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
	return slices.Clone(s.grants)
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
	s.grants = append(s.grants, Grant{ID: newUUID(), Email: strings.ToLower(p.Email), Name: p.Name, Provider: "google", CreatedAt: s.now().Unix()})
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
	s.mu.Unlock()
	s.changed()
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
	Messages   []*Message            `json:"messages"`
	Deliveries map[string][]Delivery `json:"deliveries"`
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
	return snapshot{Grants: slices.Clone(s.grants), Messages: messages, Deliveries: deliveries}
}

// Restore loads a snapshot. The configured grants keep what localaws.json
// says; grants made on first use come back.
func (s *Store) Restore(raw []byte) error {
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range snap.Grants {
		if s.grantLocked(g.ID) == nil && s.grantLocked(g.Email) == nil {
			s.grants = append(s.grants, g)
		}
	}
	s.messages = append(snap.Messages, s.messages...)
	for k, v := range snap.Deliveries {
		s.deliveries[k] = append(v, s.deliveries[k]...)
	}
	return nil
}

// Reset forgets the mail and the grants made on first use.
func (s *Store) Reset() {
	s.mu.Lock()
	s.grants = slices.Clone(s.configured)
	s.messages = nil
	s.deliveries = map[string][]Delivery{}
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

func newID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
