package nylas

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Each test here is one row of the live-behaviour table in
// github.com/semper-aviation/localaws/issues/4.

// request calls the API with a body and headers.
func request(t *testing.T, s *Store, method, path string, body []byte, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/_nylas"+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer nyk_local")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

// sendJSON posts a JSON send, with an Idempotency-Key when key is set.
func sendJSON(t *testing.T, s *Store, grant, key, fields, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/json"}
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	path := "/v3/grants/" + grant + "/messages/send"
	if fields != "" {
		path += "?fields=" + fields
	}
	return request(t, s, http.MethodPost, path, []byte(body), headers)
}

// multipartBody is a multipart send built as Goodwin builds it: a message
// part and a file part, with the boundary given.
func multipartBody(boundary, message string, files map[string]string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "--%s\r\nContent-Disposition: form-data; name=\"message\"\r\nContent-Type: application/json\r\n\r\n%s\r\n", boundary, message)
	for name, content := range files {
		fmt.Fprintf(&b, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: application/pdf\r\n\r\n%s\r\n", boundary, name, content)
	}
	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	return b.Bytes()
}

func sendMultipart(t *testing.T, s *Store, grant, key, boundary, message string, files map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	headers := map[string]string{"Content-Type": "multipart/form-data; boundary=" + boundary, "Idempotency-Key": key}
	return request(t, s, http.MethodPost, "/v3/grants/"+grant+"/messages/send?fields=include_basic_headers", multipartBody(boundary, message, files), headers)
}

func data(out map[string]any) map[string]any {
	d, _ := out["data"].(map[string]any)
	return d
}

func str(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func headerIn(m map[string]any, name string) string {
	list, _ := m["headers"].([]any)
	for _, h := range list {
		h := h.(map[string]any)
		if strings.EqualFold(str(h, "name"), name) {
			return str(h, "value")
		}
	}
	return ""
}

func headerNames(m map[string]any) string {
	list, _ := m["headers"].([]any)
	var names []string
	for _, h := range list {
		names = append(names, str(h.(map[string]any), "name"))
	}
	return strings.Join(names, ",")
}

// sendStore is a store with a Google and a Microsoft grant, an RFQ in each
// inbox, and no send latency.
func sendStore(t *testing.T) (*Store, Message, Message) {
	t.Helper()
	s := newStore(t, Grant{ID: "grant-ops", Email: "ops@charter.test", Name: "Charter Ops"}, Grant{ID: "grant-ms", Email: "ops@ms.test", Name: "MS Ops", Provider: "microsoft"})
	s.SetTiming(Timing{})
	rfq := compose(t, s, Compose{From: "Sam Broker <sam@broker.test>", To: []string{"ops@charter.test"}, Subject: "Quote KTEB-KPBI", Body: "6 pax"})
	rfqMS := compose(t, s, Compose{From: "Sam Broker <sam@broker.test>", To: []string{"ops@ms.test"}, Subject: "Quote KTEB-KPBI", Body: "6 pax"})
	return s, rfq, rfqMS
}

const proposal = `{"to":[{"email":"sam@broker.test","name":"Sam Broker"}],"cc":[{"email":"ops@teamgoodwin.com"}],"subject":"Re: Quote KTEB-KPBI","body":"<p>Our quote</p>",` +
	`"metadata":{"outbound_email_id":"ooe1","proposal_master_id":"prm1"},"custom_headers":[{"name":"X-Goodwin-Proposal-Id","value":"prm1"}]}`

func TestSend(t *testing.T) {
	t.Run("answers {request_id, data} with the copy stored in Sent, metadata kept, no headers by default", func(t *testing.T) {
		s, _, _ := sendStore(t)
		var sent []string
		s.OnSent = func(m Message) { sent = append(sent, m.ID) }
		rec, out := sendJSON(t, s, "grant-ops", "", "", proposal)
		d := data(out)
		if rec.Code != 200 || out["request_id"] == nil || str(d, "object") != "message" || str(d, "id") == "" || str(d, "grant_id") != "grant-ops" || str(d, "thread_id") == "" {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		folders, _ := json.Marshal(d["folders"])
		meta, _ := json.Marshal(d["metadata"])
		if string(folders) != `["SENT"]` || string(meta) != `{"outbound_email_id":"ooe1","proposal_master_id":"prm1"}` || d["unread"] != false || str(d, "snippet") != "Our quote" {
			t.Fatalf("copy %s", rec.Body.String())
		}
		if from := d["from"].([]any)[0].(map[string]any); from["email"] != "ops@charter.test" || from["name"] != "Charter Ops" {
			t.Fatalf("from %v", from)
		}
		if _, has := d["headers"]; has {
			t.Fatalf("standard answer carries headers: %s", rec.Body.String())
		}
		if len(sent) != 1 || sent[0] != str(d, "id") {
			t.Fatalf("OnSent got %v, want %s", sent, str(d, "id"))
		}
		// Readable later by the returned id, metadata and all.
		_, got := get(t, s, "GET", "/v3/grants/grant-ops/messages/"+str(d, "id"), "")
		if g := data(got); str(g, "id") != str(d, "id") || str(g, "thread_id") != str(d, "thread_id") || g["metadata"] == nil {
			t.Fatalf("read back %v", got)
		}
		_, listed := get(t, s, "GET", "/v3/grants/grant-ops/messages?in=SENT", "")
		if items := listed["data"].([]any); len(items) != 1 || str(items[0].(map[string]any), "id") != str(d, "id") {
			t.Fatalf("Sent folder %v", listed)
		}
	})

	t.Run("fields=include_basic_headers returns Message-ID, In-Reply-To and References; include_headers the custom ones too", func(t *testing.T) {
		s, rfq, _ := sendStore(t)
		rfqID := func() string { m, _ := s.Message(rfq.ID); return m.HeaderValue("Message-ID") }()
		if !regexp.MustCompile(`^<[0-9a-f]{32}@broker\.test>$`).MatchString(rfqID) {
			t.Fatalf("the RFQ's Message-ID is %q", rfqID)
		}
		reply := strings.Replace(proposal, `"subject"`, `"reply_to_message_id":"`+rfq.ID+`","subject"`, 1)
		_, out := sendJSON(t, s, "grant-ops", "", "include_basic_headers", reply)
		d := data(out)
		if headerNames(d) != "Message-ID,In-Reply-To,References" {
			t.Fatalf("headers %s", headerNames(d))
		}
		if id := headerIn(d, "Message-ID"); !regexp.MustCompile(`^<CA\+[A-Za-z0-9_-]+@mail\.gmail\.com>$`).MatchString(id) {
			t.Fatalf("Message-ID %q is not Gmail's", id)
		}
		if headerIn(d, "In-Reply-To") != rfqID || headerIn(d, "References") != rfqID {
			t.Fatalf("In-Reply-To %q References %q, want %q", headerIn(d, "In-Reply-To"), headerIn(d, "References"), rfqID)
		}
		_, all := get(t, s, "GET", "/v3/grants/grant-ops/messages/"+str(d, "id")+"?fields=include_headers", "")
		if headerNames(data(all)) != "Message-ID,In-Reply-To,References,X-Goodwin-Proposal-Id" || headerIn(data(all), "X-Goodwin-Proposal-Id") != "prm1" {
			t.Fatalf("include_headers %s", headerNames(data(all)))
		}
		_, standard := get(t, s, "GET", "/v3/grants/grant-ops/messages/"+str(d, "id"), "")
		if _, has := data(standard)["headers"]; has {
			t.Fatal("the standard read carries headers")
		}
		// A reply to the reply chains the References.
		second := strings.Replace(proposal, `"subject"`, `"reply_to_message_id":"`+str(d, "id")+`","subject"`, 1)
		_, out2 := sendJSON(t, s, "grant-ops", "", "include_basic_headers", second)
		if refs := headerIn(data(out2), "References"); refs != rfqID+" "+headerIn(d, "Message-ID") {
			t.Fatalf("References %q", refs)
		}
	})

	t.Run("a Microsoft grant's Message-ID is Exchange Online's and its copy sits in Sent Items", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_, out := sendJSON(t, s, "grant-ms", "", "include_basic_headers", proposal)
		d := data(out)
		if id := headerIn(d, "Message-ID"); !regexp.MustCompile(`^<[A-Z0-9]+@[A-Z0-9]+\.namprd00\.prod\.outlook\.com>$`).MatchString(id) {
			t.Fatalf("Message-ID %q is not Exchange's", id)
		}
		g, _ := s.Grant("grant-ms")
		sentFolder, _ := FindFolder(g, `\Sent`)
		if folders := d["folders"].([]any); len(folders) != 1 || folders[0] != sentFolder.ID {
			t.Fatalf("folders %v, want %s", folders, sentFolder.ID)
		}
	})

	t.Run("reply_to_message_id joins the target's thread on Google whatever the subject", func(t *testing.T) {
		s, rfq, _ := sendStore(t)
		for _, subject := range []string{"Re: Quote KTEB-KPBI", "Quote KTEB-KPBI", "Something else entirely"} {
			body := fmt.Sprintf(`{"to":[{"email":"sam@broker.test"}],"subject":%q,"body":"x","reply_to_message_id":%q}`, subject, rfq.ID)
			_, out := sendJSON(t, s, "grant-ops", "", "", body)
			if str(data(out), "thread_id") != rfq.ThreadID {
				t.Errorf("%q: thread %s, want %s", subject, str(data(out), "thread_id"), rfq.ThreadID)
			}
		}
	})

	t.Run("on a Microsoft grant a reply whose subject differs, ignoring Re:, starts a new conversation", func(t *testing.T) {
		s, _, rfqMS := sendStore(t)
		cases := []struct {
			subject string
			same    bool
		}{{"Re: Quote KTEB-KPBI", true}, {"Quote KTEB-KPBI", true}, {"RE:  quote  KTEB-KPBI", true}, {"Re: Quote KTEB-KPBI (edited)", false}, {"Proposal", false}}
		for _, c := range cases {
			body := fmt.Sprintf(`{"to":[{"email":"sam@broker.test"}],"subject":%q,"body":"x","reply_to_message_id":%q}`, c.subject, rfqMS.ID)
			rec, out := sendJSON(t, s, "grant-ms", "", "include_basic_headers", body)
			d := data(out)
			if rec.Code != 200 || (str(d, "thread_id") == rfqMS.ThreadID) != c.same {
				t.Errorf("%q: %d thread %s (RFQ %s), want same=%v", c.subject, rec.Code, str(d, "thread_id"), rfqMS.ThreadID, c.same)
			}
			if headerIn(d, "In-Reply-To") == "" {
				t.Errorf("%q: no In-Reply-To", c.subject)
			}
		}
	})

	t.Run("a malformed reply_to_message_id is 400 api.provider_error in the provider's words", func(t *testing.T) {
		s, _, _ := sendStore(t)
		for grant, want := range map[string]string{"grant-ops": "Invalid id value", "grant-ms": "Id is malformed."} {
			rec, out := sendJSON(t, s, grant, "", "", `{"to":[{"email":"sam@broker.test"}],"subject":"x","body":"x","reply_to_message_id":"spike-missing-1234"}`)
			nylasError(t, rec, out, http.StatusBadRequest, "api.provider_error", want)
		}
	})

	t.Run("a well-formed reply_to_message_id the grant lacks is 404 api.not_found_error", func(t *testing.T) {
		s, _, rfqMS := sendStore(t)
		for _, id := range []string{"0123456789abcdef", rfqMS.ID} {
			rec, out := sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"sam@broker.test"}],"subject":"x","body":"x","reply_to_message_id":"`+id+`"}`)
			nylasError(t, rec, out, http.StatusNotFound, "api.not_found_error", "Resource not found.")
		}
		if n := len(s.Messages("grant-ops")); n != 1 {
			t.Fatalf("%d messages stored", n)
		}
	})

	t.Run("refuses a grant without a send scope with 403 api.insufficient_scopes", func(t *testing.T) {
		s := newStore(t,
			Grant{ID: "g-read", Email: "read@charter.test", Scope: []string{"gmail.readonly"}},
			Grant{ID: "g-none", Email: "none@charter.test", Scope: []string{}},
			Grant{ID: "g-ms-send", Email: "send@ms.test", Provider: "microsoft", Scope: []string{"Mail.Read", "Mail.Send"}},
			Grant{ID: "g-ms-shared", Email: "shared@ms.test", Provider: "microsoft", Scope: []string{"Mail.Send", "Mail.ReadWrite.Shared"}},
			Grant{ID: "g-modify", Email: "modify@charter.test", Scope: []string{"https://www.googleapis.com/auth/gmail.modify"}},
			Grant{ID: "g-imap", Email: "box@imap.test", Provider: "imap"})
		s.SetTiming(Timing{})
		for grant, allowed := range map[string]bool{"g-read": false, "g-none": false, "g-ms-send": false, "g-ms-shared": true, "g-modify": true, "g-imap": true} {
			rec, out := sendJSON(t, s, grant, "", "", proposal)
			if allowed && rec.Code != 200 {
				t.Errorf("%s: %d %s", grant, rec.Code, rec.Body.String())
			}
			if !allowed {
				nylasError(t, rec, out, http.StatusForbidden, "api.insufficient_scopes", "missing scope required to send email")
			}
		}
	})

	t.Run("refuses tracking_options with 400, as a trial application does", func(t *testing.T) {
		s, _, _ := sendStore(t)
		rec, out := sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"sam@broker.test"}],"subject":"x","body":"x","tracking_options":{"opens":true}}`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "Tracking options are not allowed for trial accounts. Please upgrade your account to enable this feature")
	})

	t.Run("refuses a send it cannot parse or with no recipient", func(t *testing.T) {
		s, _, _ := sendStore(t)
		rec, out := sendJSON(t, s, "grant-ops", "", "", `{"subject":"x","body":"x"}`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "to is required")
		rec, out = sendJSON(t, s, "grant-ops", "", "", `{"to":[`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_payload", "Invalid JSON payload format.")
		rec, out = sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"a@b.test"}],"metadata":{"n":1}}`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "metadata must be an object of string values")
		rec, out = request(t, s, http.MethodPost, "/v3/grants/grant-ops/messages/send", multipartBody("b", "", nil)[len("--b\r\n"):], map[string]string{"Content-Type": "multipart/form-data; boundary=b"})
		if rec.Code != 400 {
			t.Fatalf("a multipart body without a message part: %d %v", rec.Code, out)
		}
	})

	t.Run("an invalid grant still reads, with its status, but its mailbox answers 401", func(t *testing.T) {
		s, _, _ := sendStore(t)
		if _, err := s.SetGrantStatus("ops@charter.test", "invalid"); err != nil {
			t.Fatal(err)
		}
		_, out := get(t, s, "GET", "/v3/grants/grant-ops", "")
		if str(data(out), "grant_status") != "invalid" {
			t.Fatalf("grant %v", out)
		}
		rec, out := sendJSON(t, s, "grant-ops", "", "", proposal)
		nylasError(t, rec, out, http.StatusUnauthorized, "api.authentication_error", "Unauthorized")
		rec, out = get(t, s, "GET", "/v3/grants/grant-ops/messages", "")
		nylasError(t, rec, out, http.StatusUnauthorized, "api.authentication_error", "Unauthorized")
		if _, err := s.SetGrantStatus("grant-ops", "valid"); err != nil {
			t.Fatal(err)
		}
		if rec, _ := sendJSON(t, s, "grant-ops", "", "", proposal); rec.Code != 200 {
			t.Fatalf("after restoring: %d", rec.Code)
		}
		if _, err := s.SetGrantStatus("grant-ops", "expired"); err == nil {
			t.Fatal("took an unknown status")
		}
	})

	t.Run("a deleted grant is grant.not_found, its mail gone, and a configured one comes back valid", func(t *testing.T) {
		s, rfq, _ := sendStore(t)
		gone, err := s.DeleteGrant("grant-ops")
		if err != nil || gone.Email != "ops@charter.test" {
			t.Fatal(err, gone)
		}
		rec, out := get(t, s, "GET", "/v3/grants/grant-ops", "")
		nylasError(t, rec, out, http.StatusNotFound, "grant.not_found", "Grant not found.")
		if _, ok := s.Message(rfq.ID); ok || len(s.Grants()) != 1 {
			t.Fatalf("mail or grant left behind: %+v", s.Grants())
		}
		if d, ok := s.DeletedGrant("ops@charter.test"); !ok || d.ID != "grant-ops" {
			t.Fatalf("deleted grant %+v %v", d, ok)
		}
		if _, err := s.DeleteGrant("grant-ops"); err == nil {
			t.Fatal("deleted twice")
		}
		back, err := s.SetGrantStatus("grant-ops", "valid")
		if err != nil || back.GrantStatus != "valid" || len(back.Scope) != 5 {
			t.Fatalf("restored %+v %v", back, err)
		}
		if _, ok := s.DeletedGrant("grant-ops"); ok {
			t.Fatal("still listed as deleted")
		}
	})

	t.Run("takes multipart/form-data as the client sends it: a message part and file parts", func(t *testing.T) {
		s, _, _ := sendStore(t)
		rec, out := sendMultipart(t, s, "grant-ops", "key-mp", "goodwin-key-mp", proposal, map[string]string{"Proposal_For_Pat.pdf": "%PDF-1.4 proposal"})
		d := data(out)
		if rec.Code != 200 || str(d, "subject") != "Re: Quote KTEB-KPBI" || d["metadata"] == nil || headerIn(d, "Message-ID") == "" {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		atts := d["attachments"].([]any)
		if len(atts) != 1 {
			t.Fatalf("attachments %v", atts)
		}
		a := atts[0].(map[string]any)
		if a["filename"] != "Proposal_For_Pat.pdf" || a["content_type"] != "application/pdf" || a["size"] != float64(17) || a["is_inline"] != false || a["content_disposition"] != `attachment; filename=Proposal_For_Pat.pdf` {
			t.Fatalf("attachment %v", a)
		}
		if _, raw, err := s.AttachmentContent(str(d, "id"), str(a, "id")); err != nil || string(raw) != "%PDF-1.4 proposal" {
			t.Fatalf("content %q %v", raw, err)
		}
		_, listed := get(t, s, "GET", "/v3/grants/grant-ops/messages?has_attachment=true&in=SENT", "")
		if len(listed["data"].([]any)) != 1 {
			t.Fatalf("list %v", listed)
		}
	})

	t.Run("takes JSON attachments as base64", func(t *testing.T) {
		s, _, _ := sendStore(t)
		body := `{"to":[{"email":"sam@broker.test"}],"subject":"x","body":"<img src=\"cid:logo\">","attachments":[{"filename":"logo.png","content_type":"image/png","content":"` +
			base64.StdEncoding.EncodeToString([]byte("PNG!")) + `","content_id":"logo"}]}`
		rec, out := sendJSON(t, s, "grant-ops", "", "", body)
		a := data(out)["attachments"].([]any)[0].(map[string]any)
		if rec.Code != 200 || a["filename"] != "logo.png" || a["size"] != float64(4) || a["is_inline"] != true || a["content_id"] != "logo" {
			t.Fatalf("%d %v", rec.Code, a)
		}
		rec, out = sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"sam@broker.test"}],"attachments":[{"content":"eA=="}]}`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "attachments: each attachment needs a filename")
	})

	t.Run("refuses a JSON send over 3 MB and a multipart one over 25 MB", func(t *testing.T) {
		s, _, _ := sendStore(t)
		big := `{"to":[{"email":"sam@broker.test"}],"body":"` + strings.Repeat("x", 3<<20) + `"}`
		rec, out := sendJSON(t, s, "grant-ops", "", "", big)
		if rec.Code != http.StatusRequestEntityTooLarge || data(out) != nil {
			t.Fatalf("JSON: %d", rec.Code)
		}
		req := httptest.NewRequest(http.MethodPost, "/_nylas/v3/grants/grant-ops/messages/send", bytes.NewReader(multipartBody("b", proposal, nil)))
		req.Header.Set("Authorization", "Bearer nyk_local")
		req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
		req.ContentLength = 26 << 20
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("multipart: %d", rec.Code)
		}
		if len(s.Messages("grant-ops")) != 1 {
			t.Fatal("stored a refused send")
		}
	})

	t.Run("from is the grant's address; naming it with another display name keeps the name", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_, out := sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"sam@broker.test"}],"from":{"email":"ops@charter.test","name":"Charter desk"},"subject":"x","body":"x"}`)
		if from := data(out)["from"].([]any)[0].(map[string]any); from["email"] != "ops@charter.test" || from["name"] != "Charter desk" {
			t.Fatalf("from %v", from)
		}
		_, out = sendJSON(t, s, "grant-ops", "", "", `{"to":[{"email":"sam@broker.test"}],"from":[{"email":"other@charter.test","name":"Other"}],"subject":"x","body":"x"}`)
		if from := data(out)["from"].([]any)[0].(map[string]any); from["email"] != "ops@charter.test" || from["name"] != "Charter Ops" {
			t.Fatalf("from %v", from)
		}
	})

	t.Run("the copy joins the thread view as sent mail", func(t *testing.T) {
		s, rfq, _ := sendStore(t)
		_, out := sendJSON(t, s, "grant-ops", "", "", strings.Replace(proposal, `"subject"`, `"reply_to_message_id":"`+rfq.ID+`","subject"`, 1))
		_, th := get(t, s, "GET", "/v3/grants/grant-ops/threads/"+rfq.ThreadID, "")
		ids, _ := json.Marshal(data(th)["message_ids"])
		if string(ids) != `["`+rfq.ID+`","`+str(data(out), "id")+`"]` || data(th)["latest_message_sent_date"] != float64(1790000000) {
			t.Fatalf("thread %v", th)
		}
	})
}

func TestIdempotency(t *testing.T) {
	t.Run("replays the first answer, Idempotent-Response: true, for the same key and message, even re-encoded", func(t *testing.T) {
		s, _, _ := sendStore(t)
		var sent int
		s.OnSent = func(Message) { sent++ }
		first, out := sendMultipart(t, s, "grant-ops", "key-1", "goodwin-a", proposal, map[string]string{"p.pdf": "%PDF"})
		if first.Code != 200 || first.Header().Get("Idempotent-Response") != "" {
			t.Fatalf("first %d %v", first.Code, first.Header())
		}
		same, _ := sendMultipart(t, s, "grant-ops", "key-1", "goodwin-a", proposal, map[string]string{"p.pdf": "%PDF"})
		reencoded, again := sendMultipart(t, s, "grant-ops", "key-1", "goodwin-b", proposal, map[string]string{"p.pdf": "%PDF"})
		for name, rec := range map[string]*httptest.ResponseRecorder{"same bytes": same, "new boundary": reencoded} {
			if rec.Code != 200 || rec.Header().Get("Idempotent-Response") != "true" || rec.Body.String() != first.Body.String() {
				t.Errorf("%s: %d %q %s", name, rec.Code, rec.Header().Get("Idempotent-Response"), rec.Body.String())
			}
		}
		if str(data(again), "id") != str(data(out), "id") || sent != 1 || len(s.Messages("grant-ops")) != 2 {
			t.Fatalf("replay id %s (first %s), %d sends, %d messages", str(data(again), "id"), str(data(out), "id"), sent, len(s.Messages("grant-ops")))
		}
	})

	t.Run("the same key with a different message is 409 api.invalid_idempotent_request", func(t *testing.T) {
		s, _, _ := sendStore(t)
		sendMultipart(t, s, "grant-ops", "key-2", "a", proposal, map[string]string{"p.pdf": "%PDF"})
		rec, out := sendMultipart(t, s, "grant-ops", "key-2", "a", strings.Replace(proposal, "Re: Quote", "Re: Quote (changed)", 1), map[string]string{"p.pdf": "%PDF"})
		nylasError(t, rec, out, http.StatusConflict, "api.invalid_idempotent_request", "This Idempotency-Key was already used with a different request.")
		rec, out = sendMultipart(t, s, "grant-ops", "key-2", "a", proposal, map[string]string{"p.pdf": "%PDF-changed"})
		nylasError(t, rec, out, http.StatusConflict, "api.invalid_idempotent_request", "This Idempotency-Key was already used with a different request.")
	})

	t.Run("the same key while the first request is in flight is 409 api.concurrent_idempotent_request", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_ = s.SetFault(Fault{Kind: "hang", Remaining: 1, Hang: 300 * time.Millisecond})
		var wg sync.WaitGroup
		var first *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			first, _ = sendJSON(t, s, "grant-ops", "key-3", "", proposal)
		}()
		time.Sleep(100 * time.Millisecond)
		rec, out := sendJSON(t, s, "grant-ops", "key-3", "", proposal)
		nylasError(t, rec, out, http.StatusConflict, "api.concurrent_idempotent_request", "A request with this Idempotency-Key is still in progress.")
		wg.Wait()
		replay, _ := sendJSON(t, s, "grant-ops", "key-3", "", proposal)
		if first.Code != 200 || replay.Code != 200 || replay.Header().Get("Idempotent-Response") != "true" || replay.Body.String() != first.Body.String() {
			t.Fatalf("first %d, replay %d %q", first.Code, replay.Code, replay.Header().Get("Idempotent-Response"))
		}
	})

	t.Run("a 429 is cached against the key; another key sends", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_ = s.SetFault(Fault{Kind: "429", Remaining: 1})
		rec, out := sendJSON(t, s, "grant-ops", "key-4", "", proposal)
		nylasError(t, rec, out, http.StatusTooManyRequests, "api.rate_limit_error", "Rate limit error.")
		if rec.Header().Get("Retry-After") != "30" {
			t.Fatalf("Retry-After %q", rec.Header().Get("Retry-After"))
		}
		again, _ := sendJSON(t, s, "grant-ops", "key-4", "", proposal)
		if again.Code != 429 || again.Header().Get("Idempotent-Response") != "true" || again.Header().Get("Retry-After") != "30" {
			t.Fatalf("replayed 429: %d %v", again.Code, again.Header())
		}
		if fresh, _ := sendJSON(t, s, "grant-ops", "key-5", "", proposal); fresh.Code != 200 {
			t.Fatalf("a new key: %d", fresh.Code)
		}
		if len(s.Messages("grant-ops")) != 2 {
			t.Fatalf("%d messages", len(s.Messages("grant-ops")))
		}
	})

	t.Run("keys are per grant and last an hour", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_, first := sendJSON(t, s, "grant-ops", "key-6", "", proposal)
		other, ms := sendJSON(t, s, "grant-ms", "key-6", "", proposal)
		if other.Code != 200 || other.Header().Get("Idempotent-Response") != "" || str(data(ms), "id") == str(data(first), "id") {
			t.Fatalf("the other grant replayed: %d %v", other.Code, other.Header())
		}
		s.now = func() time.Time { return time.Unix(1790000000+3601, 0) }
		later, out := sendJSON(t, s, "grant-ops", "key-6", "", proposal)
		if later.Header().Get("Idempotent-Response") != "" || str(data(out), "id") == str(data(first), "id") {
			t.Fatal("replayed after an hour")
		}
	})

	t.Run("a key over 256 characters is 400 api.invalid_idempotency_key", func(t *testing.T) {
		s, _, _ := sendStore(t)
		rec, out := sendJSON(t, s, "grant-ops", strings.Repeat("k", 257), "", proposal)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_idempotency_key", "Idempotency-Key must be 256 characters or fewer.")
	})
}

func TestSendFaults(t *testing.T) {
	t.Run("500, 502 and 504 send nothing and are cached against the key", func(t *testing.T) {
		s, _, _ := sendStore(t)
		for status, want := range map[string]struct{ typ, contentType string }{"500": {"api.internal_error", "application/json"}, "502": {"", "text/html"}, "504": {"api.provider_error", "application/json"}} {
			_ = s.SetFault(Fault{Kind: status, Remaining: 1})
			rec, out := sendJSON(t, s, "grant-ops", "key-"+status, "", proposal)
			e, _ := out["error"].(map[string]any)
			if rec.Code != atoi(status) || rec.Header().Get("Content-Type") != want.contentType || (want.typ != "" && e["type"] != want.typ) {
				t.Errorf("%s: %d %s %s", status, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
			}
			again, _ := sendJSON(t, s, "grant-ops", "key-"+status, "", proposal)
			if again.Code != atoi(status) || again.Header().Get("Idempotent-Response") != "true" {
				t.Errorf("%s replayed: %d %v", status, again.Code, again.Header())
			}
		}
		if n := len(s.Messages("grant-ops")); n != 1 {
			t.Fatalf("%d messages after faults", n)
		}
		if f := s.Fault(); f.Kind != "" {
			t.Fatalf("fault left: %+v", f)
		}
	})

	t.Run("a hang sends the mail, announces it, and answers late", func(t *testing.T) {
		s, _, _ := sendStore(t)
		var announced time.Time
		s.OnSent = func(Message) { announced = time.Now() }
		_ = s.SetFault(Fault{Kind: "hang", Remaining: 1, Hang: 150 * time.Millisecond})
		started := time.Now()
		rec, _ := sendJSON(t, s, "grant-ops", "", "", proposal)
		if rec.Code != 200 || time.Since(started) < 150*time.Millisecond || announced.IsZero() || announced.Sub(started) > 100*time.Millisecond {
			t.Fatalf("%d after %s, announced after %s", rec.Code, time.Since(started), announced.Sub(started))
		}
	})

	t.Run("a drop sends the mail and closes the connection; the key then replays the answer", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_ = s.SetFault(Fault{Kind: "drop", Remaining: 1})
		srv := httptest.NewServer(s)
		defer srv.Close()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v3/grants/grant-ops/messages/send", strings.NewReader(proposal))
		req.Header.Set("Authorization", "Bearer nyk_local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "key-drop")
		if res, err := srv.Client().Do(req); err == nil {
			res.Body.Close()
			t.Fatalf("answered %d", res.StatusCode)
		}
		if len(s.Messages("grant-ops")) != 2 {
			t.Fatalf("%d messages", len(s.Messages("grant-ops")))
		}
		rec, out := sendJSON(t, s, "grant-ops", "key-drop", "", proposal)
		if rec.Code != 200 || rec.Header().Get("Idempotent-Response") != "true" || str(data(out), "id") != s.Messages("grant-ops")[0].ID {
			t.Fatalf("retry %d %v %v", rec.Code, rec.Header(), out)
		}
	})

	t.Run("a send takes the configured latency, longer with an attachment", func(t *testing.T) {
		s, _, _ := sendStore(t)
		s.SetTiming(Timing{Latency: 60 * time.Millisecond, AttachmentLatency: 150 * time.Millisecond})
		started := time.Now()
		sendJSON(t, s, "grant-ops", "", "", proposal)
		plain := time.Since(started)
		started = time.Now()
		sendMultipart(t, s, "grant-ops", "", "b", proposal, map[string]string{"p.pdf": "%PDF"})
		withFile := time.Since(started)
		if plain < 60*time.Millisecond || withFile < 150*time.Millisecond {
			t.Fatalf("plain %s, with a file %s", plain, withFile)
		}
	})

	t.Run("refuses a fault it does not know and describes the knobs", func(t *testing.T) {
		s, _, _ := sendStore(t)
		if err := s.SetFault(Fault{Kind: "418", Remaining: 1}); err == nil {
			t.Fatal("took 418")
		}
		_ = s.SetFault(Fault{Kind: "429", Remaining: 2})
		if got := s.Sending().Describe(); got != "the next 2 sends answer 429 with Retry-After 30s, nothing sent; a send takes 0s (0s with an attachment); the Sent copy's message.created follows 0s later" {
			t.Fatal(got)
		}
		_ = s.SetFault(Fault{})
		if got := s.Sending().Describe(); !strings.HasPrefix(got, "sends answer normally") {
			t.Fatal(got)
		}
	})
}

func atoi(s string) int {
	n := 0
	fmt.Sscanf(s, "%d", &n)
	return n
}

func TestGrantScopes(t *testing.T) {
	s := newStore(t,
		Grant{ID: "g-google", Email: "g@charter.test"},
		Grant{ID: "g-ms", Email: "m@ms.test", Provider: "microsoft"},
		Grant{ID: "g-bare", Email: "b@charter.test", Scope: []string{"gmail.send", "https://mail.google.com/", "openid"}},
		Grant{ID: "g-ms-bare", Email: "mb@ms.test", Provider: "microsoft", Scope: []string{"Mail.Send", "https://graph.microsoft.com/Mail.ReadWrite", "offline_access"}},
		Grant{ID: "g-none", Email: "n@charter.test", Scope: []string{}},
		Grant{ID: "g-imap", Email: "i@imap.test", Provider: "imap"})
	want := map[string]string{
		"g-google":  "https://www.googleapis.com/auth/gmail.readonly,https://www.googleapis.com/auth/gmail.modify,https://www.googleapis.com/auth/gmail.send,https://www.googleapis.com/auth/gmail.compose,https://www.googleapis.com/auth/gmail.labels",
		"g-ms":      "https://graph.microsoft.com/Mail.Read,https://graph.microsoft.com/Mail.ReadWrite,https://graph.microsoft.com/Mail.Send",
		"g-bare":    "https://www.googleapis.com/auth/gmail.send,https://mail.google.com/,openid",
		"g-ms-bare": "https://graph.microsoft.com/Mail.Send,https://graph.microsoft.com/Mail.ReadWrite,offline_access",
		"g-none":    "",
		"g-imap":    "",
	}
	for id, scopes := range want {
		_, out := get(t, s, "GET", "/v3/grants/"+id, "")
		d := data(out)
		var got []string
		for _, sc := range d["scope"].([]any) {
			got = append(got, sc.(string))
		}
		if strings.Join(got, ",") != scopes || d["grant_status"] != "valid" {
			t.Errorf("%s: scope %v status %v", id, got, d["grant_status"])
		}
	}
	// A grant made on first use gets the Google defaults.
	m := compose(t, s, Compose{From: "a@x.test", To: []string{"new@charter.test"}})
	if g, _ := s.Grant(m.GrantID); len(g.Scope) != 5 || g.GrantStatus != "valid" || !g.MaySend() {
		t.Fatalf("first-use grant %+v", g)
	}
	if _, err := New(t.TempDir(), []Grant{{ID: "g", Email: "a@b.test", GrantStatus: "expired"}}); err == nil {
		t.Fatal("took an unknown status")
	}
}

func TestGrantNotifications(t *testing.T) {
	s := newStore(t, Grant{ID: "g1", Email: "ops@charter.test"})
	s.ApplicationID = "app-1"
	g, _ := s.Grant("g1")
	for event, want := range map[string]map[string]any{
		"grant.expired": {"code": float64(25009), "grant_id": "g1", "integration_id": "localaws-google", "provider": "google", "email": "ops@charter.test", "grant_updated_at": float64(g.CreatedAt)},
		"grant.deleted": {"code": float64(25013), "grant_id": "g1", "integration_id": "localaws-google", "provider": "google", "email": "ops@charter.test"},
		"grant.updated": {"code": float64(25014), "grant_id": "g1", "integration_id": "localaws-google", "provider": "google", "email": "ops@charter.test"},
	} {
		raw, _ := json.Marshal(s.NotifyGrant(event, g, time.Unix(1790000100, 0)))
		var got map[string]any
		_ = json.Unmarshal(raw, &got)
		d := got["data"].(map[string]any)
		object, _ := json.Marshal(d["object"])
		expected, _ := json.Marshal(want)
		if got["type"] != event || got["source"] != "/nylas/system" || got["specversion"] != "1.0" || got["time"] != float64(1790000100) || d["application_id"] != "app-1" || string(object) != string(expected) {
			t.Errorf("%s: %s", event, raw)
		}
	}
}

func TestInboundFidelity(t *testing.T) {
	t.Run("the subject filter answers nothing on a Microsoft grant", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g-google", Email: "g@charter.test"}, Grant{ID: "g-ms", Email: "m@ms.test", Provider: "microsoft"})
		compose(t, s, Compose{From: "a@x.test", To: []string{"g@charter.test"}, Subject: "Quote"})
		compose(t, s, Compose{From: "a@x.test", To: []string{"m@ms.test"}, Subject: "Quote"})
		_, google := get(t, s, "GET", "/v3/grants/g-google/messages?subject=Quote", "")
		_, ms := get(t, s, "GET", "/v3/grants/g-ms/messages?subject=Quote", "")
		_, all := get(t, s, "GET", "/v3/grants/g-ms/messages", "")
		if len(google["data"].([]any)) != 1 || len(ms["data"].([]any)) != 0 || len(all["data"].([]any)) != 1 {
			t.Fatalf("google %v, microsoft %v", google, ms)
		}
	})

	t.Run("a folder move keeps the message id on Google and Microsoft", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g-google", Email: "g@charter.test"}, Grant{ID: "g-ms", Email: "m@ms.test", Provider: "microsoft"})
		for _, grant := range []string{"g-google", "g-ms"} {
			g, _ := s.Grant(grant)
			m := compose(t, s, Compose{Grant: grant, From: "a@x.test", To: []string{g.Email}, Subject: "Quote"})
			trash, _ := FindFolder(g, `\Trash`)
			_, out := get(t, s, "PUT", "/v3/grants/"+grant+"/messages/"+m.ID, `{"folders":["`+trash.ID+`"]}`)
			d := data(out)
			if str(d, "id") != m.ID || d["folders"].([]any)[0] != trash.ID {
				t.Errorf("%s: moved copy %v", grant, d)
			}
			if _, got := get(t, s, "GET", "/v3/grants/"+grant+"/messages/"+m.ID, ""); str(data(got), "id") != m.ID {
				t.Errorf("%s: gone after the move: %v", grant, got)
			}
		}
	})

	t.Run("mail that lands in Junk says so in its notification's folders", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g-google", Email: "g@charter.test"}, Grant{ID: "g-ms", Email: "m@ms.test", Provider: "microsoft"})
		// Gmail's folder is SPAM; the \Junk attribute finds it on any provider.
		for grant, folder := range map[string]string{"g-google": "SPAM", "g-ms": "Junk"} {
			g, _ := s.Grant(grant)
			junk, _ := FindFolder(g, `\Junk`)
			want := junk.ID
			m := compose(t, s, Compose{From: "a@x.test", To: []string{g.Email}, Subject: "Quote", Folder: folder})
			raw, _ := json.Marshal(s.Notify("message.created", m, time.Now()))
			var n map[string]any
			_ = json.Unmarshal(raw, &n)
			object := n["data"].(map[string]any)["object"].(map[string]any)
			if folders := object["folders"].([]any); len(folders) != 1 || folders[0] != want || !object["unread"].(bool) {
				t.Errorf("%s: %s", grant, raw)
			}
		}
	})

	t.Run("a notification carries the copy's metadata and folders but no headers", func(t *testing.T) {
		s, _, _ := sendStore(t)
		_, out := sendJSON(t, s, "grant-ops", "", "", proposal)
		m, _ := s.Message(str(data(out), "id"))
		raw, _ := json.Marshal(s.Notify("message.created", m, time.Now()))
		var n map[string]any
		_ = json.Unmarshal(raw, &n)
		object := n["data"].(map[string]any)["object"].(map[string]any)
		_, hasHeaders := object["headers"]
		if hasHeaders || object["metadata"] == nil || object["folders"].([]any)[0] != "SENT" || n["source"] != "/google/emails/realtime" {
			t.Fatalf("%s", raw)
		}
	})

	t.Run("composed mail carries threading headers for replies to reference", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g1", Email: "ops@charter.test"})
		in := compose(t, s, Compose{From: "a@flyer.test", To: []string{"ops@charter.test"}, Subject: "Hi"})
		reply := compose(t, s, Compose{InReplyTo: in.ID, Folder: "SENT", Body: "re"})
		if in.HeaderValue("Message-ID") == "" || reply.HeaderValue("In-Reply-To") != in.HeaderValue("Message-ID") || reply.HeaderValue("References") != in.HeaderValue("Message-ID") || !strings.HasSuffix(reply.HeaderValue("Message-ID"), "@mail.gmail.com>") {
			t.Fatalf("in %v reply %v", in.Headers, reply.Headers)
		}
	})
}

func TestGrantStatePersists(t *testing.T) {
	dir := t.TempDir()
	grants := []Grant{{ID: "g1", Email: "a@charter.test"}, {ID: "g2", Email: "b@charter.test"}, {ID: "g3", Email: "c@charter.test"}}
	before, _ := New(dir, grants)
	before.SetTiming(Timing{})
	_, _ = before.SetGrantStatus("g1", "invalid")
	_, _ = before.DeleteGrant("g2")
	_ = before.SetFault(Fault{Kind: "429", Remaining: 1})
	raw, _ := json.Marshal(before.Snapshot())

	after, _ := New(dir, grants)
	if err := after.Restore(raw); err != nil {
		t.Fatal(err)
	}
	g1, _ := after.Grant("g1")
	_, hasG2 := after.Grant("g2")
	g3, _ := after.Grant("g3")
	if g1.GrantStatus != "invalid" || hasG2 || g3.GrantStatus != "valid" || len(after.Grants()) != 2 {
		t.Fatalf("restored %+v", after.Grants())
	}
	if _, ok := after.DeletedGrant("g2"); !ok {
		t.Fatal("the deletion was lost")
	}
	before.Reset()
	g1, _ = before.Grant("g1")
	if _, ok := before.Grant("g2"); !ok || g1.GrantStatus != "valid" || before.Fault().Kind != "" {
		t.Fatalf("after reset: %+v fault %+v", before.Grants(), before.Fault())
	}
}
