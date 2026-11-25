package nylas

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// brokerStore has a mailbox of a second application, one whose sends may be
// tracked, next to a mailbox of the store's own, which is a trial.
func brokerStore(t *testing.T) *Store {
	t.Helper()
	s := newStore(t,
		Grant{ID: "grant-broker", Email: "broker@brokerage.test", Name: "Broker", ApplicationID: "app-broker"},
		Grant{ID: "grant-ops", Email: "ops@charter.test"})
	s.TrackingApplications = map[string]bool{"app-broker": true}
	return s
}

// sendTracked sends as Goodwin's broker application does, with the tracking
// options it always asks for.
func sendTracked(t *testing.T, s *Store, to string) Message {
	t.Helper()
	m, apiErr := s.Send("grant-broker", SendRequest{
		To: participants{{Email: to}}, Subject: "QR-1234", Body: "<p>Quote request</p>",
		TrackingOptions: json.RawMessage(`{"opens":true,"links":false,"thread_replies":true,"label":"qro-1"}`),
	})
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	return m
}

// notified builds a notification and returns it as its receiver reads it:
// JSON, decoded.
func notified(t *testing.T, s *Store, event string, m Message, fields map[string]string, at time.Time) map[string]any {
	t.Helper()
	n, err := s.NotifyEvent(event, m, fields, at)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(n)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// envelopeOf checks what every notification about a tracked or sent message
// carries, and what Goodwin's handler requires of each: an id, an integer
// time, the type, and the application and grant on data.
func envelopeOf(t *testing.T, p map[string]any, event, source string) map[string]any {
	t.Helper()
	if p["specversion"] != "1.0" || p["type"] != event || p["source"] != source || p["id"] == "" || p["time"] != float64(1790000300) || p["webhook_delivery_attempt"] != float64(1) {
		t.Fatalf("envelope %v", p)
	}
	if dig(p, "data", "application_id") != "app-broker" || dig(p, "data", "grant_id") != "grant-broker" {
		t.Fatalf("data %v", p["data"])
	}
	object, _ := dig(p, "data", "object").(map[string]any)
	return object
}

var later = time.Unix(1790000300, 0)

func TestTrackingOptions(t *testing.T) {
	s := brokerStore(t)
	t.Run("an application that tracks keeps a send's options", func(t *testing.T) {
		m := sendTracked(t, s, "ops@operator.test")
		if opts, ok := s.Tracking(m.ID); !ok || !opts.Opens || opts.Links || !opts.ThreadReplies || opts.Label != "qro-1" {
			t.Fatalf("tracking %+v %v", opts, ok)
		}
		// The API's message has no tracking field.
		rec, out := get(t, s, http.MethodGet, "/v3/grants/grant-broker/messages/"+m.ID, "")
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "tracking") || dig(out, "data", "id") != m.ID {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("a trial application still refuses them", func(t *testing.T) {
		_, apiErr := s.Send("grant-ops", SendRequest{To: participants{{Email: "jane@flyer.test"}}, Subject: "x", Body: "x", TrackingOptions: json.RawMessage(`{"opens":true}`)})
		if apiErr == nil || apiErr.Status != 400 || !strings.HasPrefix(apiErr.Message, "Tracking options are not allowed for trial accounts") {
			t.Fatalf("error %v", apiErr)
		}
	})
	t.Run("options that are no object are refused", func(t *testing.T) {
		_, apiErr := s.Send("grant-broker", SendRequest{To: participants{{Email: "jane@flyer.test"}}, Subject: "x", Body: "x", TrackingOptions: json.RawMessage(`true`)})
		if apiErr == nil || apiErr.Status != 400 || !strings.HasPrefix(apiErr.Message, "tracking_options must be an object") {
			t.Fatalf("error %v", apiErr)
		}
	})
	t.Run("a send without options is not tracked", func(t *testing.T) {
		m, apiErr := s.Send("grant-broker", SendRequest{To: participants{{Email: "jane@flyer.test"}}, Subject: "x", Body: "x"})
		if _, ok := s.Tracking(m.ID); apiErr != nil || ok {
			t.Fatalf("tracked %v, error %v", ok, apiErr)
		}
	})
}

func TestMessageOpened(t *testing.T) {
	s := brokerStore(t)
	m := sendTracked(t, s, "ops@operator.test")

	first := envelopeOf(t, notified(t, s, "message.opened", m, nil, later), "message.opened", "/com/nylas/tracking")
	if first["object"] != "message" || first["grant_id"] != "grant-broker" || first["message_id"] != m.ID || first["label"] != "qro-1" ||
		first["sender_app_id"] != "app-broker" || first["timestamp"] != float64(1790000300) ||
		dig(first, "message_data", "count") != float64(1) || dig(first, "message_data", "timestamp") != float64(1790000300) {
		t.Fatalf("object %v", first)
	}
	recents, _ := first["recents"].([]any)
	if len(recents) != 1 || dig(recents[0], "opened_id") != float64(0) || dig(recents[0], "timestamp") != float64(1790000300) ||
		dig(recents[0], "ip") != "203.0.113.9" || dig(recents[0], "user_agent") != "Mozilla/5.0" {
		t.Fatalf("recents %v", recents)
	}

	// Goodwin keys an open by the newest recent's opened_id, so each open
	// has the next one.
	second := dig(notified(t, s, "message.opened", m, map[string]string{"ip": "198.51.100.7", "userAgent": "Outlook"}, later.Add(time.Minute)), "data", "object").(map[string]any)
	recents, _ = second["recents"].([]any)
	if len(recents) != 2 || dig(recents[1], "opened_id") != float64(1) || dig(recents[1], "ip") != "198.51.100.7" || dig(recents[1], "user_agent") != "Outlook" ||
		dig(recents[1], "timestamp") != float64(1790000360) || dig(second, "message_data", "count") != float64(2) {
		t.Fatalf("second open %v", second)
	}

	t.Run("only the last opens are listed, and they survive a restart", func(t *testing.T) {
		var last map[string]any
		for range recentOpens {
			last = dig(notified(t, s, "message.opened", m, nil, later), "data", "object").(map[string]any)
		}
		recents, _ := last["recents"].([]any)
		if len(recents) != recentOpens || dig(recents[len(recents)-1], "opened_id") != float64(recentOpens+1) || dig(last, "message_data", "count") != float64(recentOpens+2) {
			t.Fatalf("recents %v", recents)
		}
		raw, _ := json.Marshal(s.Snapshot())
		again := brokerStore(t)
		if err := again.Restore(raw); err != nil {
			t.Fatal(err)
		}
		next := dig(notified(t, again, "message.opened", m, nil, later), "data", "object").(map[string]any)
		recents, _ = next["recents"].([]any)
		if dig(recents[len(recents)-1], "opened_id") != float64(recentOpens+2) || next["label"] != "qro-1" {
			t.Fatalf("after a restart %v", next)
		}
		if opts, ok := again.Tracking(m.ID); !ok || !opts.ThreadReplies {
			t.Fatalf("tracking after a restart %+v", opts)
		}
	})
}

func TestThreadReplied(t *testing.T) {
	s := brokerStore(t)
	var hooked [][2]string
	s.OnReplied = func(sent, reply Message) { hooked = append(hooked, [2]string{sent.ID, reply.ID}) }
	m := sendTracked(t, s, "ops@operator.test")

	if _, err := s.NotifyEvent("thread.replied", m, nil, later); err == nil || !strings.Contains(err.Error(), "nothing replied to "+m.ID) {
		t.Fatalf("error %v", err)
	}

	reply := compose(t, s, Compose{InReplyTo: m.ID, Body: "We can do Friday"})
	if len(hooked) != 1 || hooked[0] != [2]string{m.ID, reply.ID} {
		t.Fatalf("a reply to a tracked message should be reported: %v", hooked)
	}
	object := envelopeOf(t, notified(t, s, "thread.replied", m, map[string]string{"reply": reply.ID}, later), "thread.replied", "/com/nylas/tracking")
	want := map[string]any{
		"object": "thread", "grant_id": "grant-broker", "message_id": reply.ID, "root_message_id": m.ID, "reply_to_message_id": m.ID,
		"label": "qro-1", "from_self": false, "sender_app_id": "app-broker", "thread_id": m.ThreadID, "timestamp": float64(reply.Date),
	}
	for k, v := range want {
		if object[k] != v {
			t.Errorf("%s = %v, want %v", k, object[k], v)
		}
	}
	if dig(object, "reply_data", "count") != float64(1) {
		t.Errorf("reply_data %v", object["reply_data"])
	}

	t.Run("a reply to the reply is in the tracked thread too", func(t *testing.T) {
		own := compose(t, s, Compose{InReplyTo: reply.ID, Folder: "SENT", Body: "Booked"})
		if len(hooked) != 2 || hooked[1] != [2]string{m.ID, own.ID} {
			t.Fatalf("hooked %v", hooked)
		}
		// Without a reply named, the newest message of the thread.
		object := dig(notified(t, s, "thread.replied", m, nil, later), "data", "object").(map[string]any)
		if object["message_id"] != own.ID || object["root_message_id"] != m.ID || object["reply_to_message_id"] != reply.ID || object["from_self"] != true ||
			dig(object, "reply_data", "count") != float64(2) {
			t.Fatalf("object %v", object)
		}
	})
	t.Run("a message outside the thread is no reply", func(t *testing.T) {
		other := compose(t, s, Compose{From: "jane@flyer.test", To: []string{"broker@brokerage.test"}, Subject: "Hello"})
		if _, err := s.NotifyEvent("thread.replied", m, map[string]string{"reply": other.ID}, later); err == nil || !strings.Contains(err.Error(), "no message "+other.ID+" in the thread") {
			t.Fatalf("error %v", err)
		}
		if len(hooked) != 2 {
			t.Fatalf("hooked %v", hooked)
		}
	})
	t.Run("a reply to an untracked message is not reported", func(t *testing.T) {
		plain, _ := s.Send("grant-broker", SendRequest{To: participants{{Email: "jane@flyer.test"}}, Subject: "x", Body: "x"})
		compose(t, s, Compose{InReplyTo: plain.ID, Body: "ok"})
		if len(hooked) != 2 {
			t.Fatalf("hooked %v", hooked)
		}
	})
}

func TestBounceDetected(t *testing.T) {
	s := brokerStore(t)
	m, apiErr := s.Send("grant-broker", SendRequest{
		To: participants{{Email: "ops@operator.test"}, {Email: "nobody@gone.invalid"}}, Cc: participants{{Email: "cc@operator.test"}}, Subject: "QR-1234", Body: "x"})
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	if address, ok := Bounces(m); !ok || address != "nobody@gone.invalid" {
		t.Fatalf("Bounces = %q %v", address, ok)
	}
	if _, ok := Bounces(sendTracked(t, s, "ops@operator.test")); ok {
		t.Fatal("mail to a real domain does not bounce")
	}

	object := envelopeOf(t, notified(t, s, "message.bounce_detected", m, nil, later), "message.bounce_detected", "/nylas/send")
	if object["bounce_reason"] != "The email account that you tried to reach does not exist." || object["type"] != "mailbox_unavailable" || object["code"] != "550" ||
		object["bounced_addresses"] != "nobody@gone.invalid" || object["grant_id"] != "grant-broker" || object["bounce_date"] != "Mon, 21 Sep 2026 14:18:20 +0000" {
		t.Fatalf("object %v", object)
	}
	// Goodwin matches the bounce by origin.id, else by origin.mimeId against
	// the Message-ID the send answered; Nylas documents mime_id.
	origin, _ := object["origin"].(map[string]any)
	mimeID := m.HeaderValue("Message-ID")
	if origin["id"] != m.ID || mimeID == "" || origin["mimeId"] != mimeID || origin["mime_id"] != mimeID || origin["subject"] != "QR-1234" ||
		origin["from"] != "broker@brokerage.test" || len(origin["to"].([]any)) != 2 || origin["to"].([]any)[1] != "nobody@gone.invalid" ||
		len(origin["cc"].([]any)) != 1 || len(origin["bcc"].([]any)) != 0 || origin["original_send_at"] == "" {
		t.Fatalf("origin %v", origin)
	}

	given := dig(notified(t, s, "message.bounce_detected", m, map[string]string{"address": "ops@operator.test", "reason": "Domain not found", "code": "554", "type": "domain_not_found"}, later), "data", "object").(map[string]any)
	if given["bounced_addresses"] != "ops@operator.test" || given["bounce_reason"] != "Domain not found" || given["code"] != "554" || given["type"] != "domain_not_found" {
		t.Fatalf("given %v", given)
	}
}

func TestSendFailedAndDeleted(t *testing.T) {
	s := brokerStore(t)
	m := sendTracked(t, s, "ops@operator.test")

	p := notified(t, s, "message.send_failed", m, nil, later)
	object := envelopeOf(t, p, "message.send_failed", "/nylas/send")
	if object["id"] != m.ID || object["object"] != "message" || object["grant_id"] != "grant-broker" || object["subject"] != "QR-1234" || object["body"] != "<p>Quote request</p>" ||
		dig(object, "to").([]any)[0].(map[string]any)["email"] != "ops@operator.test" {
		t.Fatalf("object %v", object)
	}
	if dig(p, "data", "reason") != "Could not authenticate" || dig(p, "data", "error", "type") != "api.provider_error" ||
		dig(p, "data", "error", "message") != "Could not authenticate" || dig(p, "data", "error", "status_code") != float64(401) {
		t.Fatalf("data %v", p["data"])
	}
	p = notified(t, s, "message.send_failed", m, map[string]string{"reason": "Mailbox full", "statusCode": "552"}, later)
	if dig(p, "data", "reason") != "Mailbox full" || dig(p, "data", "error", "status_code") != float64(552) {
		t.Fatalf("data %v", p["data"])
	}
	if _, err := s.NotifyEvent("message.send_failed", m, map[string]string{"statusCode": "ok"}, later); err == nil {
		t.Fatal("took a status that is no number")
	}

	// A deletion carries only ids, and the grant only on the object, as the
	// operator's processor reads it.
	withMetadata, _ := s.Send("grant-ops", SendRequest{To: participants{{Email: "jane@flyer.test"}}, Subject: "x", Body: "x", Metadata: map[string]string{"outbound_email_id": "ooe1"}})
	p = notified(t, s, "message.deleted", withMetadata, nil, later)
	raw, _ := json.Marshal(p["data"])
	if p["type"] != "message.deleted" || p["source"] != "/google/emails/realtime" ||
		string(raw) != `{"application_id":"localaws","object":{"grant_id":"grant-ops","id":"`+withMetadata.ID+`","metadata":{"outbound_email_id":"ooe1"},"object":"message"}}` {
		t.Fatalf("deleted %s", raw)
	}
	if _, ok := s.Message(withMetadata.ID); !ok {
		t.Fatal("reporting a deletion should leave the message in the mailbox")
	}
}

// Notifications name the application of the grant they are about.
func TestNotificationsNameTheGrantsApplication(t *testing.T) {
	s := brokerStore(t)
	s.ApplicationID = "app-operator"
	m := sendTracked(t, s, "ops@operator.test")
	inbound := compose(t, s, Compose{From: "jane@flyer.test", To: []string{"ops@charter.test"}, Body: "hi"})
	if app := s.Notify("message.created", m, later).Data.ApplicationID; app != "app-broker" {
		t.Errorf("a broker message's application = %q", app)
	}
	if app := s.Notify("message.created", inbound, later).Data.ApplicationID; app != "app-operator" {
		t.Errorf("an operator message's application = %q", app)
	}
	g, err := s.DeleteGrant("grant-broker")
	if err != nil {
		t.Fatal(err)
	}
	if n := s.NotifyGrant("grant.deleted", g, later); n.Data.ApplicationID != "app-broker" || n.Data.Object["grant_id"] != "grant-broker" {
		t.Errorf("grant.deleted %+v", n.Data)
	}
	if _, ok := s.Tracking(m.ID); ok {
		t.Error("a deleted grant's tracking should go with its mail")
	}
}
