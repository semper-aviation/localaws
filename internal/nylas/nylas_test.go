package nylas

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const inbox = "ops@charter.test"

func newStore(t *testing.T, grants ...Grant) *Store {
	t.Helper()
	s, err := New(t.TempDir(), grants)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Unix(1790000000, 0) }
	return s
}

// get calls the API as the code does: Bearer key, path under /_nylas.
func get(t *testing.T, s *Store, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/_nylas"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer nyk_local")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func compose(t *testing.T, s *Store, c Compose) Message {
	t.Helper()
	m, err := s.Compose(c)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// nylasError checks Nylas's error shape: request_id and error{type, message}.
func nylasError(t *testing.T, rec *httptest.ResponseRecorder, out map[string]any, status int, typ, message string) {
	t.Helper()
	e, _ := out["error"].(map[string]any)
	if rec.Code != status || e["type"] != typ || e["message"] != message || out["request_id"] == "" || out["request_id"] == nil {
		t.Fatalf("got %d %s, want %d %s %q", rec.Code, rec.Body.String(), status, typ, message)
	}
}

func TestAPI(t *testing.T) {
	s := newStore(t, Grant{ID: "grant-ops", Email: "Ops@Charter.test", Name: "Charter Ops"})
	in := compose(t, s, Compose{
		From: `"Jane Flyer" <jane@flyer.test>`, To: []string{inbox}, Cc: []string{"sam@flyer.test, al@flyer.test"},
		Subject: "Quote TEB-MIA", Body: "Need a jet <Friday>\n\n2 pax",
		Attachments: []NewAttachment{{Filename: "itinerary.pdf", Content: []byte("%PDF-1.4 itinerary")}},
	})

	t.Run("answers 401 in Nylas's shape without a Bearer key", func(t *testing.T) {
		for _, auth := range []string{"", "Bearer ", "Basic abc"} {
			req := httptest.NewRequest(http.MethodGet, "/_nylas/v3/grants/grant-ops", nil)
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			nylasError(t, rec, out, http.StatusUnauthorized, "api.authentication_error", "Unauthorized")
		}
	})

	t.Run("returns a grant by id or email, and grant.not_found for others", func(t *testing.T) {
		for _, ref := range []string{"grant-ops", "ops%40charter.test"} {
			_, out := get(t, s, "GET", "/v3/grants/"+ref, "")
			data, _ := out["data"].(map[string]any)
			if data["id"] != "grant-ops" || data["email"] != inbox || data["provider"] != "google" || data["grant_status"] != "valid" || out["request_id"] == nil {
				t.Fatalf("%s: %v", ref, out)
			}
		}
		rec, out := get(t, s, "GET", "/v3/grants/nobody/messages/"+in.ID, "")
		nylasError(t, rec, out, http.StatusNotFound, "grant.not_found", "Grant not found.")
	})

	t.Run("returns a message in the envelope the processor reads", func(t *testing.T) {
		rec, out := get(t, s, "GET", "/v3/grants/grant-ops/messages/"+in.ID, "")
		var got struct {
			RequestID string  `json:"request_id"`
			Data      Message `json:"data"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		m := got.Data
		if got.RequestID == "" || m.Object != "message" || m.ID != in.ID || m.GrantID != "grant-ops" || m.ThreadID == "" || m.Subject != "Quote TEB-MIA" {
			t.Fatalf("%v", out)
		}
		if len(m.From) != 1 || m.From[0] != (Participant{Name: "Jane Flyer", Email: "jane@flyer.test"}) || len(m.To) != 1 || m.To[0].Email != inbox {
			t.Fatalf("from %v to %v", m.From, m.To)
		}
		if len(m.Cc) != 2 || m.Cc[1].Email != "al@flyer.test" || m.Date != 1790000000 || !m.Unread || m.Starred {
			t.Fatalf("%+v", m)
		}
		if !slices.Equal(m.Folders, []string{"INBOX"}) {
			t.Fatalf("folders %v", m.Folders)
		}
		// Plain text becomes escaped HTML; the snippet is the text.
		if m.Body != "<div dir=\"ltr\">Need a jet &lt;Friday&gt;<br>\n<br>\n2 pax</div>\n" || m.Snippet != "Need a jet <Friday> 2 pax" {
			t.Fatalf("body %q snippet %q", m.Body, m.Snippet)
		}
		// Empty lists are [], which the processor's schema expects.
		data := out["data"].(map[string]any)
		if _, ok := data["bcc"].([]any); !ok {
			t.Fatalf("bcc is %v, want []", data["bcc"])
		}
		a := m.Attachments
		if len(a) != 1 || a[0].Filename != "itinerary.pdf" || a[0].ContentType != "application/pdf" || a[0].Size != 18 || a[0].IsInline || a[0].GrantID != "grant-ops" {
			t.Fatalf("attachments %+v", a)
		}
	})

	t.Run("answers api.not_found_error for a missing message or one in another grant", func(t *testing.T) {
		other := compose(t, s, Compose{From: "x@flyer.test", To: []string{"other@charter.test"}, Subject: "elsewhere"})
		for _, path := range []string{"/v3/grants/grant-ops/messages/nope", "/v3/grants/grant-ops/messages/" + other.ID} {
			rec, out := get(t, s, "GET", path, "")
			nylasError(t, rec, out, http.StatusNotFound, "api.not_found_error", "Resource not found.")
		}
	})

	t.Run("downloads an attachment's bytes with its content type", func(t *testing.T) {
		att := in.Attachments[0]
		rec, _ := get(t, s, "GET", "/v3/grants/grant-ops/attachments/"+att.ID+"/download?message_id="+in.ID, "")
		if rec.Code != 200 || rec.Body.String() != "%PDF-1.4 itinerary" || rec.Header().Get("Content-Type") != "application/pdf" {
			t.Fatalf("%d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		_, meta := get(t, s, "GET", "/v3/grants/grant-ops/attachments/"+att.ID+"?message_id="+in.ID, "")
		if data, _ := meta["data"].(map[string]any); data["id"] != att.ID || data["filename"] != "itinerary.pdf" || data["size"] != float64(18) {
			t.Fatalf("%v", meta)
		}
		rec, out := get(t, s, "GET", "/v3/grants/grant-ops/attachments/"+att.ID+"/download", "")
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "The message_id parameter is required.")
	})

	t.Run("pages folders with page_token and next_cursor", func(t *testing.T) {
		var ids []string
		attrs := map[string]string{}
		token := ""
		for pages := 0; ; pages++ {
			if pages > 5 {
				t.Fatal("next_cursor never ran out")
			}
			path := "/v3/grants/grant-ops/folders?limit=2"
			if token != "" {
				path += "&page_token=" + token
			}
			_, out := get(t, s, "GET", path, "")
			for _, f := range out["data"].([]any) {
				f := f.(map[string]any)
				ids = append(ids, f["id"].(string))
				attrs[f["id"].(string)] = f["attributes"].([]any)[0].(string)
				if f["system_folder"] != true || f["grant_id"] != "grant-ops" {
					t.Fatalf("folder %v", f)
				}
			}
			next, _ := out["next_cursor"].(string)
			if next == "" {
				break
			}
			token = next
		}
		if strings.Join(ids, ",") != "INBOX,SENT,DRAFT,TRASH,SPAM" || attrs["SENT"] != `\Sent` || attrs["INBOX"] != `\Inbox` {
			t.Fatalf("folders %v %v", ids, attrs)
		}
		rec, out := get(t, s, "GET", "/v3/grants/grant-ops/folders?page_token=bm9wZQ", "")
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", "Invalid page_token")
	})

	reply := compose(t, s, Compose{InReplyTo: in.ID, Body: "Also a stop in ORL"})
	sent := compose(t, s, Compose{InReplyTo: in.ID, Folder: "SENT", Body: "Here is your quote"})

	t.Run("files a follow-up in the thread, from the other side", func(t *testing.T) {
		if reply.ThreadID != in.ThreadID || reply.ID == in.ID || reply.Subject != "Re: Quote TEB-MIA" || reply.From[0].Email != "jane@flyer.test" || reply.To[0].Email != inbox || !reply.Unread {
			t.Fatalf("%+v", reply)
		}
	})

	t.Run("files the mailbox's own reply in SENT, read, from the mailbox", func(t *testing.T) {
		if sent.ThreadID != in.ThreadID || !slices.Equal(sent.Folders, []string{"SENT"}) || sent.Unread || sent.From[0] != (Participant{Name: "Charter Ops", Email: inbox}) || sent.To[0].Email != "jane@flyer.test" {
			t.Fatalf("%+v", sent)
		}
	})

	t.Run("filters and pages the message list", func(t *testing.T) {
		ids := func(query string) string {
			_, out := get(t, s, "GET", "/v3/grants/grant-ops/messages"+query, "")
			var got []string
			for _, m := range out["data"].([]any) {
				got = append(got, m.(map[string]any)["id"].(string))
			}
			return strings.Join(got, ",")
		}
		cases := []struct{ query, want string }{
			{"", sent.ID + "," + reply.ID + "," + in.ID},
			{"?in=SENT", sent.ID},
			{"?unread=true&from=jane@flyer.test", reply.ID + "," + in.ID},
			{"?thread_id=" + in.ThreadID + "&has_attachment=true", in.ID},
			{"?any_email=al@flyer.test", in.ID},
			{"?subject=Quote%20TEB-MIA", in.ID},
		}
		for _, c := range cases {
			if got := ids(c.query); got != c.want {
				t.Errorf("%q: %s, want %s", c.query, got, c.want)
			}
		}
		_, first := get(t, s, "GET", "/v3/grants/grant-ops/messages?limit=2", "")
		next, _ := first["next_cursor"].(string)
		if len(first["data"].([]any)) != 2 || next == "" || ids("?limit=2&page_token="+next) != in.ID {
			t.Fatalf("paging: %v", first)
		}
	})

	t.Run("builds threads from their messages", func(t *testing.T) {
		_, out := get(t, s, "GET", "/v3/grants/grant-ops/threads/"+in.ThreadID, "")
		th := out["data"].(map[string]any)
		ids, _ := json.Marshal(th["message_ids"])
		if string(ids) != `["`+in.ID+`","`+reply.ID+`","`+sent.ID+`"]` || th["subject"] != "Quote TEB-MIA" || th["has_attachments"] != true || th["unread"] != true {
			t.Fatalf("%v", th)
		}
	})

	t.Run("updates flags on PUT and reports the change", func(t *testing.T) {
		var updated []Message
		s.OnUpdate = func(m Message) { updated = append(updated, m) }
		defer func() { s.OnUpdate = nil }()
		_, out := get(t, s, "PUT", "/v3/grants/grant-ops/messages/"+in.ID, `{"unread":false,"starred":true}`)
		data := out["data"].(map[string]any)
		if data["unread"] != false || data["starred"] != true || len(updated) != 1 || updated[0].Unread {
			t.Fatalf("%v %v", out, updated)
		}
		rec, out := get(t, s, "PUT", "/v3/grants/grant-ops/messages/"+in.ID, `{"folders":["NOPE"]}`)
		nylasError(t, rec, out, http.StatusBadRequest, "api.invalid_request_error", `no folder "NOPE"`)
		// Deleting moves to the trash.
		get(t, s, "DELETE", "/v3/grants/grant-ops/messages/"+reply.ID, "")
		if m, _ := s.Message(reply.ID); !slices.Equal(m.Folders, []string{"TRASH"}) || len(updated) != 2 {
			t.Fatalf("after delete %v", m.Folders)
		}
	})
}

func TestCompose(t *testing.T) {
	t.Run("creates a grant on first use for an unknown inbox, and reuses it", func(t *testing.T) {
		s := newStore(t)
		first := compose(t, s, Compose{From: "a@x.test", To: []string{"New Inbox <New@Charter.test>"}, Subject: "1"})
		second := compose(t, s, Compose{From: "b@x.test", To: []string{"someone@else.test", "new@charter.test"}, Subject: "2"})
		g, ok := s.Grant("new@charter.test")
		if !ok || first.GrantID != g.ID || second.GrantID != g.ID || g.Provider != "google" || len(s.Grants()) != 1 || len(g.ID) != 36 {
			t.Fatalf("grants %+v; first %s second %s", s.Grants(), first.GrantID, second.GrantID)
		}
		// The mailbox's own mail is filed under the sender's grant.
		out := compose(t, s, Compose{From: "new@charter.test", To: []string{"c@x.test"}, Folder: "SENT"})
		if out.GrantID != g.ID || out.Folders[0] != "SENT" {
			t.Fatalf("%+v", out)
		}
	})

	t.Run("refuses what it cannot file", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g1", Email: inbox})
		cases := []struct {
			name string
			c    Compose
			want string
		}{
			{"no sender", Compose{To: []string{inbox}}, "from is required"},
			{"no recipient", Compose{From: "a@x.test", Grant: "g1"}, "to is required"},
			{"a bad address", Compose{From: "not an address", To: []string{inbox}}, "from:"},
			{"an unknown folder", Compose{From: "a@x.test", To: []string{inbox}, Folder: "Archive"}, `has no folder "Archive"`},
			{"a reply to nothing", Compose{InReplyTo: "nope"}, "no message nope"},
			{"an unknown grant id", Compose{Grant: "g9", From: "a@x.test", To: []string{inbox}}, "no grant g9"},
			{"a nameless attachment", Compose{From: "a@x.test", To: []string{inbox}, Attachments: []NewAttachment{{Content: []byte("x")}}}, "needs a filename"},
		}
		for _, c := range cases {
			if _, err := s.Compose(c.c); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want %q", c.name, err, c.want)
			}
		}
		if len(s.Messages("")) != 0 {
			t.Fatal("stored a refused message")
		}
	})

	t.Run("keeps an HTML body and takes the snippet from its text", func(t *testing.T) {
		s := newStore(t)
		m := compose(t, s, Compose{From: "a@x.test", To: []string{inbox}, HTML: true, Body: `<style>p{color:red}</style><p>Hello&nbsp;<b>there</b></p>`})
		if m.Body != `<style>p{color:red}</style><p>Hello&nbsp;<b>there</b></p>` || m.Snippet != "Hello there" {
			t.Fatalf("body %q snippet %q", m.Body, m.Snippet)
		}
	})

	t.Run("gives Microsoft and IMAP mailboxes opaque folder ids found by attribute", func(t *testing.T) {
		s := newStore(t, Grant{ID: "g-ms", Email: "ops@ms.test", Provider: "microsoft"})
		m := compose(t, s, Compose{Grant: "g-ms", To: []string{"x@y.test"}, Folder: "sent"})
		g, _ := s.Grant("g-ms")
		f, ok := FindFolder(g, `\Sent`)
		if !ok || f.Name != "Sent Items" || f.ID == "SENT" || len(f.ID) != 24 || m.Folders[0] != f.ID || m.From[0].Email != "ops@ms.test" {
			t.Fatalf("folder %+v message folders %v", f, m.Folders)
		}
		if s.Source("g-ms") != "/microsoft/emails/realtime" {
			t.Fatal(s.Source("g-ms"))
		}
	})
}

func TestNotify(t *testing.T) {
	s := newStore(t, Grant{ID: "g1", Email: inbox})
	s.ApplicationID = "app-1"
	m := compose(t, s, Compose{From: "a@x.test", To: []string{inbox}, Subject: "Hi", Body: "text", Attachments: []NewAttachment{{Filename: "a.txt", Content: []byte("a")}}})

	for _, c := range []struct {
		event    string
		withBody bool
	}{{"message.created", true}, {"message.updated", true}, {"message.created.truncated", false}} {
		n := s.Notify(c.event, m, time.Unix(1790000100, 0))
		raw, _ := json.Marshal(n)
		var got map[string]any
		_ = json.Unmarshal(raw, &got)
		data := got["data"].(map[string]any)
		object := data["object"].(map[string]any)
		_, hasBody := object["body"]
		if got["specversion"] != "1.0" || got["type"] != c.event || got["source"] != "/google/emails/realtime" || got["time"] != float64(1790000100) ||
			got["webhook_delivery_attempt"] != float64(1) || got["id"] == "" || data["application_id"] != "app-1" {
			t.Errorf("%s: envelope %s", c.event, raw)
		}
		if object["object"] != "message" || object["id"] != m.ID || object["grant_id"] != "g1" || object["thread_id"] != m.ThreadID || object["snippet"] != "text" ||
			len(object["attachments"].([]any)) != 1 || hasBody != c.withBody {
			t.Errorf("%s: object %s", c.event, raw)
		}
	}
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	before, _ := New(dir, []Grant{{ID: "g1", Email: inbox, Name: "Old name"}})
	m, err := before.Compose(Compose{From: "a@x.test", To: []string{inbox}, Attachments: []NewAttachment{{Filename: "a.txt", Content: []byte("kept")}}})
	if err != nil {
		t.Fatal(err)
	}
	created, _ := before.Compose(Compose{From: "a@x.test", To: []string{"made@charter.test"}})
	before.AddDelivery(m.ID, Delivery{Event: "message.created", Status: 200})
	raw, _ := json.Marshal(before.Snapshot())

	after, _ := New(dir, []Grant{{ID: "g1", Email: inbox, Name: "New name"}})
	if err := after.Restore(raw); err != nil {
		t.Fatal(err)
	}
	g, _ := after.Grant("g1")
	if g.Name != "New name" {
		t.Errorf("configured grant %+v lost to the saved one", g)
	}
	if _, ok := after.Grant(created.GrantID); !ok || len(after.Messages("")) != 2 || len(after.Deliveries(m.ID)) != 1 {
		t.Fatalf("restored %+v", after.Snapshot())
	}
	if _, content, err := after.AttachmentContent(m.ID, m.Attachments[0].ID); err != nil || string(content) != "kept" {
		t.Fatalf("attachment %q %v", content, err)
	}

	after.Reset()
	entries, _ := os.ReadDir(dir)
	if len(after.Messages("")) != 0 || len(after.Grants()) != 1 || len(entries) != 0 {
		t.Fatalf("after reset: %d messages, grants %+v, %d files", len(after.Messages("")), after.Grants(), len(entries))
	}
}

// The attachment file is named by id, not filename, so a crafted name
// cannot write outside the store.
func TestAttachmentNamesStayInTheStore(t *testing.T) {
	dir := t.TempDir()
	s, _ := New(filepath.Join(dir, "store"), nil)
	m, err := s.Compose(Compose{From: "a@x.test", To: []string{inbox}, Attachments: []NewAttachment{{Filename: "../../escape.txt", Content: []byte("x")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape.txt")); err == nil {
		t.Fatal("wrote outside the store")
	}
	_, raw, _ := s.AttachmentContent(m.ID, m.Attachments[0].ID)
	if string(raw) != "x" {
		t.Fatalf("content %q", raw)
	}
}
