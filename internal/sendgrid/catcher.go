// Package sendgrid catches mail the code sends through SendGrid's v3 API so
// nothing reaches a real inbox; the dashboard shows what was sent.
package sendgrid

import (
	"encoding/json"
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

// Personalization is one SendGrid personalization block.
type Personalization struct {
	To                  []Address         `json:"to"`
	Cc                  []Address         `json:"cc,omitempty"`
	Bcc                 []Address         `json:"bcc,omitempty"`
	Subject             string            `json:"subject,omitempty"`
	DynamicTemplateData json.RawMessage   `json:"dynamic_template_data,omitempty"`
	CustomArgs          map[string]string `json:"custom_args,omitempty"`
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
	CustomArgs       map[string]string `json:"custom_args,omitempty"`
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

// CustomArgs merges message-level and personalization custom_args, which
// SendGrid copies onto every event it later reports for the message.
func (m Mail) AllCustomArgs() map[string]string {
	out := map[string]string{}
	for k, v := range m.CustomArgs {
		out[k] = v
	}
	for _, p := range m.Personalizations {
		for k, v := range p.CustomArgs {
			out[k] = v
		}
	}
	return out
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
		verdict := "Valid"
		if !strings.Contains(req.Email, "@") {
			verdict = "Invalid"
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{
			"email": req.Email, "verdict": verdict, "score": 0.99, "local": strings.Split(req.Email, "@")[0],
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
	// The checks SendGrid makes that code most often trips over.
	if mail.From.Email == "" {
		writeJSON(w, http.StatusBadRequest, errorBody("The from object must be provided for every email send.", "from"))
		return
	}
	if len(mail.Personalizations) == 0 {
		writeJSON(w, http.StatusBadRequest, errorBody("The personalizations field is required and must have at least one personalization.", "personalizations"))
		return
	}
	if mail.TemplateID == "" && len(mail.Content) == 0 {
		writeJSON(w, http.StatusBadRequest, errorBody("Unless a valid template_id is provided, the content parameter is required.", "content"))
		return
	}
	meta := map[string]string{}
	if mail.TemplateID != "" {
		meta["templateId"] = mail.TemplateID
	}
	item := c.Outbox.Add(outbox.Item{
		ID:      strings.ReplaceAll(sqs.NewID(), "-", "")[:22],
		Kind:    outbox.Mail,
		From:    mail.From.Email,
		To:      mail.Recipients(),
		Subject: mail.SubjectLine(),
		Meta:    meta,
		Payload: raw,
	})
	logx.Printf("sendgrid", "caught \"%s\" from %s to %s (not sent)", item.Subject, mail.From.Email, strings.Join(item.To, ", "))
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
