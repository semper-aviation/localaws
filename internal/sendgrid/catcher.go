// Package sendgrid catches mail the code sends through SendGrid's v3 API so
// nothing reaches a real inbox; the dashboard shows what was sent.
package sendgrid

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Address is a SendGrid email address.
type Address struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// CustomArgs keep their JSON types: SendGrid accepts any JSON value and
// reports it back unchanged on every event for the message.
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

// validate makes the checks SendGrid makes that code most often trips over.
// It returns the error message and the field it names.
func (m Mail) validate() (string, string) {
	if m.From.Email == "" {
		return "The from object must be provided for every email send.", "from"
	}
	if len(m.Personalizations) == 0 {
		return "The personalizations field is required and must have at least one personalization.", "personalizations"
	}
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
		}
	}
	if m.TemplateID == "" && len(m.Content) == 0 {
		return "Unless a valid template_id is provided, the content parameter is required.", "content"
	}
	return "", ""
}

// verdict is what email validation answers. Real SendGrid checks the
// domain's mail servers; locally an address is Invalid only when it says so
// (a local part starting "invalid", or an .invalid domain) or is malformed.
func verdict(email string) string {
	local, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	switch {
	case !ok || local == "" || !strings.Contains(domain, ".") || strings.HasSuffix(domain, "."):
		return "Invalid"
	case strings.HasPrefix(local, "invalid") || strings.HasSuffix(domain, ".invalid"):
		return "Invalid"
	}
	return "Valid"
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
			Email string `json:"email"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{
			"email": req.Email, "verdict": verdict(req.Email), "score": 0.99, "local": strings.Split(req.Email, "@")[0],
			"host": "localaws", "checks": map[string]any{}, "source": "localaws",
		}})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"errors": []map[string]string{{
			"message": "localaws implements only POST /v3/mail/send and /v3/validations/email",
		}}})
	}
}

func (c *Catcher) send(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 30*1024*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("unreadable body", ""))
		return
	}
	var mail Mail
	if err := json.Unmarshal(raw, &mail); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("The JSON body is not valid: "+err.Error(), ""))
		return
	}
	if message, field := mail.validate(); message != "" {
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
