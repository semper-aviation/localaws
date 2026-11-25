package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/semper-aviation/localaws/internal/nylas"
)

const emailUsage = `usage:
  localaws email send --to <inbox> --from <address> [--subject s] [--body text|@file] [--html]
                      [--cc a]… [--attach file]… [--reply-to <message id>] [--folder SENT]
                      [--grant <id|email>] [--delay s] [--read-after s] [--truncated] [--no-webhook]
  localaws email ls [inbox] [-n 20] | show <id> | grants
  localaws email read|unread <id>                 change it and send message.updated
  localaws email webhook <id> [event] [field=value…]
                                                  send its notification again, or what happened to it since:
                                                  message.opened [ip= userAgent=], thread.replied [reply=<message id>],
                                                  message.bounce_detected [address= reason= code= type=],
                                                  message.send_failed [reason= statusCode=], message.deleted
  localaws email grant <id|email> invalid|valid|delete [--no-webhook]
                                                  expire, restore or delete a grant (grant.expired, .updated, .deleted)
  localaws email fail [429|500|502|504|hang|drop|off] [count] [--retry-after s] [--hang s]
                                                  what the code's next sends meet; no argument shows the knobs`

// emailFlags are send's flags: --to, --cc, --bcc and --attach may repeat.
type emailFlags struct {
	values map[string]string
	lists  map[string][]string
}

func parseEmailFlags(args []string) (emailFlags, error) {
	f := emailFlags{values: map[string]string{}, lists: map[string][]string{}}
	repeated := map[string]bool{"to": true, "cc": true, "bcc": true, "attach": true}
	single := map[string]bool{"from": true, "subject": true, "body": true, "reply-to": true, "folder": true, "grant": true, "delay": true, "read-after": true}
	bare := map[string]bool{"html": true, "truncated": true, "no-webhook": true}
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(strings.TrimPrefix(args[i], "--"), "=")
		if !strings.HasPrefix(args[i], "--") {
			return f, fmt.Errorf("unexpected %q\n%s", args[i], emailUsage)
		}
		switch {
		case bare[name]:
			f.values[name] = "true"
			continue
		case !repeated[name] && !single[name]:
			return f, fmt.Errorf("unknown flag --%s\n%s", name, emailUsage)
		}
		if !hasValue {
			if i+1 >= len(args) {
				return f, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		if repeated[name] {
			f.lists[name] = append(f.lists[name], value)
		} else {
			f.values[name] = value
		}
	}
	return f, nil
}

// emailMessage is a message as the internal API returns it.
type emailMessage struct {
	ID          string             `json:"id"`
	GrantID     string             `json:"grant_id"`
	ThreadID    string             `json:"thread_id"`
	Mailbox     string             `json:"mailbox"`
	Subject     string             `json:"subject"`
	Date        int64              `json:"date"`
	Folders     []string           `json:"folders"`
	Snippet     string             `json:"snippet"`
	Body        string             `json:"body"`
	Unread      bool               `json:"unread"`
	From        []emailParticipant `json:"from"`
	To          []emailParticipant `json:"to"`
	Attachments []struct {
		ID          string `json:"id"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		Size        int    `json:"size"`
	} `json:"attachments"`
	Deliveries []emailDelivery `json:"deliveries"`
}

type emailParticipant struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type emailDelivery struct {
	At         time.Time `json:"at"`
	Event      string    `json:"event"`
	Function   string    `json:"function"`
	Status     int       `json:"status"`
	Response   string    `json:"response"`
	Invocation string    `json:"invocation"`
	Error      string    `json:"error"`
}

type emailResult struct {
	Message   emailMessage   `json:"message"`
	Delivery  *emailDelivery `json:"delivery"`
	Scheduled bool           `json:"scheduled"`
}

func participants(list []emailParticipant) string {
	var out []string
	for _, p := range list {
		if p.Name != "" {
			out = append(out, p.Name+" <"+p.Email+">")
		} else {
			out = append(out, p.Email)
		}
	}
	return strings.Join(out, ", ")
}

func (c *client) email(args []string) error {
	if len(args) == 0 {
		return errors.New(emailUsage)
	}
	switch args[0] {
	case "send":
		return c.emailSend(args[1:])
	case "ls":
		return c.emailList(args[1:])
	case "show":
		if len(args) != 2 {
			return errors.New("usage: localaws email show <message id>")
		}
		var m emailMessage
		if err := c.get("/_localaws/api/nylas/messages/"+url.PathEscape(args[1]), &m); err != nil {
			return err
		}
		printEmail(m)
		return nil
	case "grants":
		var grants []struct {
			ID       string   `json:"id"`
			Email    string   `json:"email"`
			Provider string   `json:"provider"`
			Status   string   `json:"grant_status"`
			Scope    []string `json:"scope"`
			Messages int      `json:"messages"`
			Unread   int      `json:"unread"`
		}
		if err := c.get("/_localaws/api/nylas/grants", &grants); err != nil {
			return err
		}
		if len(grants) == 0 {
			fmt.Println("no mailboxes yet: list some in localaws.json nylas.grants, or send mail to one")
			return nil
		}
		return table("GRANT\tEMAIL\tPROVIDER\tSTATUS\tMESSAGES\tUNREAD\tSCOPE", func(w *tabwriter.Writer) {
			for _, g := range grants {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n", g.ID, g.Email, g.Provider, g.Status, g.Messages, g.Unread, shortScopes(g.Scope))
			}
		})
	case "grant":
		return c.emailGrant(args[1:])
	case "fail":
		return c.emailFail(args[1:])
	case "read", "unread":
		if len(args) != 2 {
			return fmt.Errorf("usage: localaws email %s <message id>", args[0])
		}
		var res emailResult
		if err := c.post("/_localaws/api/nylas/messages/"+url.PathEscape(args[1])+"/update", map[string]bool{"unread": args[0] == "unread"}, &res); err != nil {
			return err
		}
		fmt.Printf("marked %s %s\n", res.Message.ID, args[0])
		return reportDelivery(res)
	case "webhook":
		if len(args) < 2 {
			return errors.New("usage: localaws email webhook <message id> [event] [field=value…]")
		}
		req := map[string]any{"event": "message.created"}
		rest := args[2:]
		if len(rest) > 0 && !strings.Contains(rest[0], "=") {
			req["event"] = rest[0]
			rest = rest[1:]
		}
		fields := map[string]string{}
		for _, kv := range rest {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("%q is not field=value\nusage: localaws email webhook <message id> [event] [field=value…]", kv)
			}
			fields[k] = v
		}
		if len(fields) > 0 {
			req["fields"] = fields
		}
		var res emailResult
		if err := c.post("/_localaws/api/nylas/messages/"+url.PathEscape(args[1])+"/webhook", req, &res); err != nil {
			return err
		}
		return reportDelivery(res)
	}
	return errors.New(emailUsage)
}

func (c *client) emailSend(args []string) error {
	f, err := parseEmailFlags(args)
	if err != nil {
		return err
	}
	req := map[string]any{}
	for flag, field := range map[string]string{"from": "from", "subject": "subject", "reply-to": "inReplyTo", "folder": "folder", "grant": "grant"} {
		if v := f.values[flag]; v != "" {
			req[field] = v
		}
	}
	for flag, field := range map[string]string{"to": "to", "cc": "cc", "bcc": "bcc"} {
		if v := f.lists[flag]; len(v) > 0 {
			req[field] = v
		}
	}
	if req["to"] == nil && req["inReplyTo"] == nil && req["grant"] == nil {
		return errors.New("--to (the inbox) is required, unless --reply-to names the thread\n" + emailUsage)
	}
	if b := f.values["body"]; b != "" {
		raw, err := readPayload(b)
		if err != nil {
			return err
		}
		req["body"] = string(raw)
	}
	for flag, field := range map[string]string{"html": "html", "truncated": "truncated", "no-webhook": "noWebhook"} {
		if f.values[flag] == "true" {
			req[field] = true
		}
	}
	for flag, field := range map[string]string{"delay": "delaySeconds", "read-after": "readAfterSeconds"} {
		if v := f.values[flag]; v != "" {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n < 0 {
				return fmt.Errorf("--%s takes a number of seconds", flag)
			}
			req[field] = n
		}
	}
	var attachments []map[string]any
	for _, path := range f.lists["attach"] {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// []byte encodes as base64, as the API takes it.
		attachments = append(attachments, map[string]any{"filename": filepath.Base(path), "content": raw})
	}
	if len(attachments) > 0 {
		req["attachments"] = attachments
	}
	var res emailResult
	if err := c.post("/_localaws/api/nylas/messages", req, &res); err != nil {
		return err
	}
	m := res.Message
	fmt.Printf("stored %s in %s (%s, thread %s)\n", m.ID, m.Mailbox, strings.Join(m.Folders, ","), m.ThreadID)
	return reportDelivery(res)
}

// shortScopes lists scopes without their provider prefixes.
func shortScopes(scopes []string) string {
	out := make([]string, len(scopes))
	for i, sc := range scopes {
		out[i] = strings.TrimPrefix(strings.TrimPrefix(sc, "https://www.googleapis.com/auth/"), "https://graph.microsoft.com/")
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, ",")
}

// emailGrant expires, restores or deletes a grant, and reports the grant
// notification that went out about it.
func (c *client) emailGrant(args []string) error {
	flags, positional := splitFlags(args)
	if len(positional) != 2 || !slices.Contains([]string{"invalid", "valid", "delete"}, positional[1]) {
		return errors.New("usage: localaws email grant <id|email> invalid|valid|delete [--no-webhook]")
	}
	ref, change := positional[0], positional[1]
	var res struct {
		Grant struct {
			ID     string `json:"id"`
			Email  string `json:"email"`
			Status string `json:"grant_status"`
		} `json:"grant"`
		Delivery *emailDelivery `json:"delivery"`
	}
	noWebhook := flags["no-webhook"] == "true"
	if change == "delete" {
		path := "/_localaws/api/nylas/grants/" + url.PathEscape(ref)
		if noWebhook {
			path += "?noWebhook=true"
		}
		if err := c.del(path, &res); err != nil {
			return err
		}
		fmt.Printf("deleted grant %s (%s): the API answers grant.not_found for it\n", res.Grant.ID, res.Grant.Email)
	} else {
		req := map[string]any{"grantStatus": change}
		if noWebhook {
			req["noWebhook"] = true
		}
		if err := c.post("/_localaws/api/nylas/grants/"+url.PathEscape(ref)+"/update", req, &res); err != nil {
			return err
		}
		fmt.Printf("grant %s (%s) is now %s\n", res.Grant.ID, res.Grant.Email, res.Grant.Status)
	}
	return reportDelivery(emailResult{Delivery: res.Delivery})
}

// emailFail sets what the code's next sends meet, or shows the send knobs.
func (c *client) emailFail(args []string) error {
	flags, positional := splitFlags(args, "retry-after", "hang")
	var sending nylas.Sending
	if len(positional) == 0 && len(flags) == 0 {
		if err := c.get("/_localaws/api/nylas/sending", &sending); err != nil {
			return err
		}
		fmt.Println(sending.Describe())
		return nil
	}
	if len(positional) == 0 || len(positional) > 2 || !slices.Contains(append([]string{"off"}, nylas.FaultKinds...), positional[0]) {
		return errors.New("usage: localaws email fail [429|500|502|504|hang|drop|off] [count] [--retry-after s] [--hang s]")
	}
	req := map[string]any{"fault": positional[0]}
	if len(positional) == 2 {
		n, err := strconv.Atoi(positional[1])
		if err != nil || n < 0 {
			return fmt.Errorf("count takes a whole number of sends, not %q", positional[1])
		}
		req["faultCount"] = n
	}
	for flag, field := range map[string]string{"retry-after": "retryAfterSeconds", "hang": "hangSeconds"} {
		if v, ok := flags[flag]; ok {
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n < 0 {
				return fmt.Errorf("--%s takes a number of seconds", flag)
			}
			req[field] = n
		}
	}
	if err := c.post("/_localaws/api/nylas/sending", req, &sending); err != nil {
		return err
	}
	fmt.Println(sending.Describe())
	return nil
}

// reportDelivery prints what the webhook function answered.
func reportDelivery(res emailResult) error {
	d := res.Delivery
	switch {
	case res.Scheduled:
		fmt.Println("the webhook follows after the delay; see it with `localaws email show " + res.Message.ID + "`")
	case d == nil:
		fmt.Println("no webhook sent")
	case d.Error != "":
		return fmt.Errorf("the webhook was not sent: %s", d.Error)
	default:
		fmt.Printf("%s → %s answered %d\n", d.Event, d.Function, d.Status)
		if strings.TrimSpace(d.Response) != "" {
			fmt.Println(prettyJSON([]byte(d.Response)))
		}
		if d.Invocation != "" {
			fmt.Println("see the invocation with `localaws logs " + d.Invocation + "`")
		}
	}
	return nil
}

func (c *client) emailList(args []string) error {
	flags, positional := splitFlags(args, "n")
	q := url.Values{"limit": {"20"}}
	if n := flags["n"]; n != "" {
		q.Set("limit", n)
	}
	if len(positional) > 0 {
		q.Set("grant", positional[0])
	}
	var messages []emailMessage
	if err := c.get("/_localaws/api/nylas/messages?"+q.Encode(), &messages); err != nil {
		return err
	}
	if len(messages) == 0 {
		fmt.Println("no mail yet; compose some with `localaws email send`")
		return nil
	}
	return table("TIME\tID\tMAILBOX\tFOLDER\tFROM\tSUBJECT\tWEBHOOK", func(w *tabwriter.Writer) {
		for _, m := range messages {
			hook := "-"
			if n := len(m.Deliveries); n > 0 {
				if d := m.Deliveries[n-1]; d.Error != "" {
					hook = "failed"
				} else {
					hook = strconv.Itoa(d.Status)
				}
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", shortTime(time.Unix(m.Date, 0)), m.ID, m.Mailbox, strings.Join(m.Folders, ","),
				truncate(participants(m.From), 30), truncate(m.Subject, 40), hook)
		}
	})
}

func printEmail(m emailMessage) {
	state := "read"
	if m.Unread {
		state = "unread"
	}
	fmt.Printf("%s  %s\n", m.ID, m.Subject)
	fmt.Printf("mailbox  %s (%s)\nthread   %s\nfolders  %s, %s\nfrom     %s\nto       %s\ndate     %s\n",
		m.Mailbox, m.GrantID, m.ThreadID, strings.Join(m.Folders, ","), state, participants(m.From), participants(m.To), time.Unix(m.Date, 0).Local().Format(time.RFC1123))
	for _, a := range m.Attachments {
		fmt.Printf("attached %s (%s, %d B)\n", a.Filename, a.ContentType, a.Size)
	}
	fmt.Println()
	fmt.Println(m.Body)
	for _, d := range m.Deliveries {
		if d.Error != "" {
			fmt.Printf("%s  %s  not sent: %s\n", shortTime(d.At), d.Event, d.Error)
			continue
		}
		fmt.Printf("%s  %s → %s %d  invocation %s\n", shortTime(d.At), d.Event, d.Function, d.Status, d.Invocation)
	}
}
