// Package sendgrid catches mail the code sends through SendGrid's v3 API so
// nothing reaches a real inbox; the dashboard shows what was sent.
package sendgrid

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Address is a SendGrid email address.
type Address struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// CustomArgs keep their JSON types. SendGrid's Mail Send errors page says
// every value must be a string, but the live API accepts booleans, arrays
// and objects and reports them back typed on every event (as seen in real
// event webhooks), so they are kept as sent rather than refused.
type CustomArgs map[string]json.RawMessage

// Personalization is one SendGrid personalization block.
type Personalization struct {
	To                  []Address       `json:"to"`
	Cc                  []Address       `json:"cc,omitempty"`
	Bcc                 []Address       `json:"bcc,omitempty"`
	From                *Address        `json:"from,omitempty"`
	Subject             string          `json:"subject,omitempty"`
	DynamicTemplateData json.RawMessage `json:"dynamic_template_data,omitempty"`
	CustomArgs          CustomArgs      `json:"custom_args,omitempty"`
	SendAt              int64           `json:"send_at,omitempty"`
}

// Content is one body part.
type Content struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Attachment is an attachment (content base64-encoded, as sent).
type Attachment struct {
	Content     string `json:"content"`
	Filename    string `json:"filename"`
	Type        string `json:"type,omitempty"`
	Disposition string `json:"disposition,omitempty"`
}

// Mail is the body of POST /v3/mail/send.
type Mail struct {
	Personalizations []Personalization `json:"personalizations"`
	From             Address           `json:"from"`
	ReplyTo          *Address          `json:"reply_to,omitempty"`
	ReplyToList      []Address         `json:"reply_to_list,omitempty"`
	Subject          string            `json:"subject,omitempty"`
	Content          []Content         `json:"content,omitempty"`
	TemplateID       string            `json:"template_id,omitempty"`
	Attachments      []Attachment      `json:"attachments,omitempty"`
	Categories       []string          `json:"categories,omitempty"`
	CustomArgs       CustomArgs        `json:"custom_args,omitempty"`
	SendAt           int64             `json:"send_at,omitempty"`
}

// Recipients lists every To/Cc/Bcc address.
func (m Mail) Recipients() []string {
	var out []string
	for _, p := range m.Personalizations {
		for _, list := range [][]Address{p.To, p.Cc, p.Bcc} {
			for _, a := range list {
				out = append(out, a.Email)
			}
		}
	}
	return out
}

// SubjectLine is the subject, or the template ID for a dynamic template.
func (m Mail) SubjectLine() string {
	if m.Subject != "" {
		return m.Subject
	}
	for _, p := range m.Personalizations {
		if p.Subject != "" {
			return p.Subject
		}
	}
	if m.TemplateID != "" {
		return "template " + m.TemplateID
	}
	return "(no subject)"
}

// HTML returns the text/html part, if any.
func (m Mail) HTML() string {
	for _, part := range m.Content {
		if part.Type == "text/html" {
			return part.Value
		}
	}
	return ""
}

// Recipient is one address a message went to, with the custom args
// SendGrid reports on its events: the message's, overlaid with those of the
// recipient's own personalization.
type Recipient struct {
	Email string
	Args  CustomArgs
}

// EventRecipients lists every To/Cc/Bcc address with its custom args.
func (m Mail) EventRecipients() []Recipient {
	var out []Recipient
	for _, p := range m.Personalizations {
		args := CustomArgs{}
		for k, v := range m.CustomArgs {
			args[k] = v
		}
		for k, v := range p.CustomArgs {
			args[k] = v
		}
		for _, list := range [][]Address{p.To, p.Cc, p.Bcc} {
			for _, a := range list {
				out = append(out, Recipient{Email: a.Email, Args: args})
			}
		}
	}
	return out
}

// Sender is the From address, or the first personalization's own from.
func (m Mail) Sender() string {
	for _, p := range m.Personalizations {
		if p.From != nil && p.From.Email != "" {
			return p.From.Email
		}
	}
	return m.From.Email
}

// SendGrid's documented limits
// (https://www.twilio.com/docs/sendgrid/api-reference/mail-send/limitations);
// the messages for them are those listed at .../mail-send/errors.
const (
	maxMailBytes        = 30 * 1024 * 1024
	maxPersonalizations = 1000
	maxRecipients       = 1000
	maxCategories       = 10
	maxCategoryLength   = 255
	maxScheduleAhead    = 72 * time.Hour
)

// validate makes the checks SendGrid makes that code most often trips over.
// It returns the error message and the field it names.
func (m Mail) validate(now time.Time) (string, string) {
	if m.From.Email == "" {
		return "The from object must be provided for every email send.", "from"
	}
	if len(m.Personalizations) == 0 {
		return "The personalizations field is required and must have at least one personalization.", "personalizations"
	}
	if len(m.Personalizations) > maxPersonalizations {
		return fmt.Sprintf("The personalization block is limited to %d personalizations per API request. You have provided %d personalizations. Please consider splitting this into multiple requests and resending your request.", maxPersonalizations, len(m.Personalizations)), "personalizations"
	}
	latest := now.Add(maxScheduleAhead).Unix()
	recipients, everySubject := 0, true
	for i, p := range m.Personalizations {
		if len(p.To) == 0 {
			return "The to array is required for all personalization objects, and must have at least one email object with a valid email address.", fmt.Sprintf("personalizations.%d.to", i)
		}
		seen := map[string]bool{}
		for _, field := range []struct {
			name string
			list []Address
		}{{"to", p.To}, {"cc", p.Cc}, {"bcc", p.Bcc}} {
			for _, a := range field.list {
				email := strings.ToLower(strings.TrimSpace(a.Email))
				if seen[email] {
					return fmt.Sprintf("Each email address in the personalization block should be unique between to, cc, and bcc. We found the first duplicate instance of [%s] in the personalizations.%d.%s field.", a.Email, i, field.name), fmt.Sprintf("personalizations.%d.%s", i, field.name)
				}
				seen[email] = true
			}
			recipients += len(field.list)
		}
		everySubject = everySubject && p.Subject != ""
		if p.CustomArgs != nil && len(p.CustomArgs) == 0 {
			return "'custom_args' can't be empty.", fmt.Sprintf("personalizations.%d.custom_args", i)
		}
		if p.SendAt > latest {
			return "Scheduling more than 72 hours in advance is forbidden.", fmt.Sprintf("personalizations.%d.send_at", i)
		}
	}
	if recipients > maxRecipients {
		return "There is a limit of 1000 total recipients (to + cc + bcc) per request.", "personalizations"
	}
	if m.TemplateID == "" && len(m.Content) == 0 {
		return "Unless a valid template_id is provided, the content parameter is required.", "content"
	}
	// text/plain, then text/html, then anything else (RFC 1341 7.2).
	rank := 0
	for i, part := range m.Content {
		if part.Value == "" {
			return "The content value must be a string at least one character in length.", fmt.Sprintf("content.%d.value", i)
		}
		r := 2
		switch strings.ToLower(part.Type) {
		case "text/plain":
			r = 0
		case "text/html":
			r = 1
		}
		if r < rank {
			return "Following RFC 1341, section 7.2, if either text/html or text/plain are to be sent in your email: text/plain needs to be first, followed by text/html, followed by any other content.", fmt.Sprintf("content.%d.type", i)
		}
		rank = r
	}
	// A template may carry its own subject; SendGrid cannot be second-guessed
	// here, so only a send with no template needs one.
	if m.Subject == "" && m.TemplateID == "" && !everySubject {
		return "The subject is required. You can get around this requirement if you use a template with a subject defined or if every personalization has a subject defined.", "subject"
	}
	if message := checkCategories(m.Categories); message != "" {
		return message, "categories"
	}
	if m.CustomArgs != nil && len(m.CustomArgs) == 0 {
		return "'custom_args' can't be empty.", "custom_args"
	}
	if m.SendAt > latest {
		return "Scheduling more than 72 hours in advance is forbidden.", "send_at"
	}
	if m.ReplyTo != nil && m.ReplyTo.Email == "" {
		return "The reply_to object, when used, must at least have an email parameter with a valid email address and it may also contain a name parameter.", "reply_to"
	}
	if m.ReplyTo != nil && len(m.ReplyToList) > 0 {
		// The docs allow one or the other but give no message for both.
		return "Use either reply_to or reply_to_list, not both.", "reply_to_list"
	}
	for i, a := range m.Attachments {
		if a.Filename == "" {
			return "filename is required.", fmt.Sprintf("attachments.%d.filename", i)
		}
		if _, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(a.Content), "")); err != nil {
			return "The attachment content must be base64 encoded.", fmt.Sprintf("attachments.%d.content", i)
		}
		if a.Disposition != "" && a.Disposition != "inline" && a.Disposition != "attachment" {
			return fmt.Sprintf(`The disposition of your attachment can be either "inline" or "attachment". You provided %s.`, a.Disposition), fmt.Sprintf("attachments.%d.disposition", i)
		}
	}
	return "", ""
}

func checkCategories(categories []string) string {
	if len(categories) > maxCategories {
		return fmt.Sprintf("There is a limit of %d categories for each email that is sent. You provided %d categories.", maxCategories, len(categories))
	}
	seen := map[string]bool{}
	for _, c := range categories {
		if utf8.RuneCountInString(c) > maxCategoryLength {
			return fmt.Sprintf("Each category must not be longer than %d characters. %s exceeds this limit.", maxCategoryLength, c)
		}
		for _, r := range c {
			if r > 127 {
				return "Categories can not contain non-ASCII characters."
			}
		}
		if seen[c] {
			return fmt.Sprintf("The categories must be a unique list, and you have included %s more than once.", c)
		}
		seen[c] = true
	}
	return ""
}

// validation is what email validation answers. Real SendGrid checks the
// domain's mail servers and its bounce history; locally an address is
// Invalid only when it says so (a local part starting "invalid", or an
// .invalid domain) or is malformed, and Risky when its local part starts
// "risky".
func validation(email, source string) map[string]any {
	local, host, ok := strings.Cut(strings.TrimSpace(email), "@")
	lowerLocal, lowerHost := strings.ToLower(local), strings.ToLower(host)
	syntax := ok && local != "" && strings.Contains(host, ".") && !strings.HasSuffix(host, ".")
	resolves := syntax && !strings.HasSuffix(lowerHost, ".invalid")
	bounces := strings.HasPrefix(lowerLocal, "invalid")
	verdict, score := "Valid", 0.99
	switch {
	case !resolves || bounces:
		verdict, score = "Invalid", 0.01
	case strings.HasPrefix(lowerLocal, "risky"):
		verdict, score = "Risky", 0.5
	}
	result := map[string]any{
		"email": email, "verdict": verdict, "score": score, "local": local, "host": host,
		"checks": map[string]any{
			"domain": map[string]bool{
				"has_valid_address_syntax":        syntax,
				"has_mx_or_a_record":              resolves,
				"is_suspected_disposable_address": false,
			},
			"local_part": map[string]bool{"is_suspected_role_address": false},
			"additional": map[string]bool{"has_known_bounces": bounces, "has_suspected_bounces": false},
		},
	}
	if source != "" {
		result["source"] = source
	}
	return result
}

// Catcher accepts SendGrid API calls and records mail in the outbox.
type Catcher struct {
	Outbox *outbox.Store
}

func (c *Catcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v3/mail/send":
		c.send(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/validations/email":
		var req struct {
			Email  string `json:"email"`
			Source string `json:"source"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, map[string]any{"result": validation(req.Email, req.Source)})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{
			"message": "localaws implements only POST /v3/mail/send and /v3/validations/email",
		}}})
	}
}

func (c *Catcher) send(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxMailBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("unreadable body", ""))
		return
	}
	if len(raw) > maxMailBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody("The total size of your email, including attachments, must be less than 30MB.", ""))
		return
	}
	var mail Mail
	if err := json.Unmarshal(raw, &mail); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("The JSON body is not valid: "+err.Error(), ""))
		return
	}
	if message, field := mail.validate(time.Now()); message != "" {
		writeJSON(w, http.StatusBadRequest, errorBody(message, field))
		return
	}
	meta := map[string]string{}
	if mail.TemplateID != "" {
		meta["templateId"] = mail.TemplateID
	}
	item := c.Outbox.Add(outbox.Item{
		ID:      strings.ReplaceAll(sqs.NewID(), "-", "")[:22],
		Kind:    outbox.Mail,
		From:    mail.Sender(),
		To:      mail.Recipients(),
		Subject: mail.SubjectLine(),
		Meta:    meta,
		Payload: raw,
	})
	logx.Printf("sendgrid", "caught \"%s\" from %s to %s (not sent)", item.Subject, item.From, strings.Join(item.To, ", "))
	w.Header().Set("X-Message-Id", item.ID)
	w.WriteHeader(http.StatusAccepted)
}

func errorBody(message, field string) map[string]any {
	entry := map[string]any{"message": message}
	if field != "" {
		entry["field"] = field
	}
	return map[string]any{"errors": []any{entry}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
