package persona

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// event is a simulated webhook body, decoded.
type event struct {
	Data struct {
		Type       string `json:"type"`
		ID         string `json:"id"`
		Attributes struct {
			Name      string `json:"name"`
			CreatedAt string `json:"createdAt"`
			Payload   struct {
				Data     map[string]any   `json:"data"`
				Included []map[string]any `json:"included"`
			} `json:"payload"`
		} `json:"attributes"`
	} `json:"data"`
}

func simulate(t *testing.T, a *API, in Input) (event, string, string) {
	t.Helper()
	raw, name, err := a.Simulate(in)
	if err != nil {
		t.Fatal(err)
	}
	var e event
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return e, name, string(raw)
}

// get fetches a record from the API as the account-provisioning code does.
func get(t *testing.T, a *API, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer persona_sandbox_x")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func at(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// kebabKeys lists keys holding a dash, anywhere under v.
func kebabKeys(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if strings.Contains(k, "-") {
				out = append(out, k)
			}
			out = append(out, kebabKeys(child)...)
		}
	case []any:
		for _, child := range x {
			out = append(out, kebabKeys(child)...)
		}
	}
	return out
}

func TestInquiries(t *testing.T) {
	t.Run("a completed inquiry's webhook carries camelCase keys and the API serves the same person", func(t *testing.T) {
		a := New()
		e, name, raw := simulate(t, a, Input{Kind: "inquiry", Status: "completed", ReferenceID: "usr123", UpdatedAt: "2026-10-05T12:00:00Z", Fields: map[string]string{"name-first": "Jane"}})

		if name != "inquiry.completed" || e.Data.Type != "event" || !strings.HasPrefix(e.Data.ID, "evt_") || e.Data.Attributes.Name != "inquiry.completed" || e.Data.Attributes.CreatedAt == "" {
			t.Fatalf("event %s", raw)
		}
		data := e.Data.Attributes.Payload.Data
		id, _ := data["id"].(string)
		if data["type"] != "inquiry" || !strings.HasPrefix(id, "inq_") || len(id) != 32 {
			t.Fatalf("payload.data %v", data)
		}
		attrs := data["attributes"]
		want := map[string]any{"status": "completed", "referenceId": "usr123", "updatedAt": "2026-10-05T12:00:00.000Z", "nameFirst": "Jane", "nameLast": "Sample"}
		for k, v := range want {
			if at(attrs, k) != v {
				t.Errorf("attributes.%s = %v, want %v", k, at(attrs, k), v)
			}
		}
		if at(attrs, "fields", "nameFirst", "value") != "Jane" || at(attrs, "completedAt") != "2026-10-05T12:00:00.000Z" {
			t.Fatalf("attributes %v", attrs)
		}
		var whole any
		_ = json.Unmarshal([]byte(raw), &whole)
		if keys := kebabKeys(whole); len(keys) > 0 {
			t.Fatalf("kebab-case keys in a camel webhook: %v", keys)
		}

		code, out := get(t, a, "/_persona/inquiries/"+id)
		if code != 200 || at(out, "data", "id") != id {
			t.Fatalf("%d %v", code, out)
		}
		fields := at(out, "data", "attributes", "fields")
		for name, value := range map[string]string{"name-first": "Jane", "name-last": "Sample", "birthdate": "1977-07-17", "social-security-number": "123-45-6789", "address-subdivision": "CA", "address-postal-code": "94109"} {
			if at(fields, name, "value") != value {
				t.Errorf("fields[%s].value = %v, want %s", name, at(fields, name, "value"), value)
			}
		}
		if at(out, "data", "attributes", "reference-id") != "usr123" {
			t.Fatalf("reference-id %v", at(out, "data", "attributes", "reference-id"))
		}
		if included, ok := out["included"].([]any); !ok || len(included) != 0 {
			t.Fatalf("included %v", out["included"])
		}
	})

	t.Run("moving an inquiry on keeps its values and sets the decision time", func(t *testing.T) {
		a := New()
		first, _, _ := simulate(t, a, Input{Kind: "inquiry", Status: "completed", ReferenceID: "usr1", Fields: map[string]string{"name-last": "Doe"}})
		id := first.Data.Attributes.Payload.Data["id"].(string)

		e, name, _ := simulate(t, a, Input{ID: id, Status: "approved"})

		attrs := e.Data.Attributes.Payload.Data["attributes"]
		if name != "inquiry.approved" || at(attrs, "status") != "approved" || at(attrs, "referenceId") != "usr1" || at(attrs, "nameLast") != "Doe" || at(attrs, "decisionedAt") == nil {
			t.Fatalf("%s %v", name, attrs)
		}
		if got := a.List(); len(got) != 1 || got[0].Status != "approved" || got[0].ReferenceID != "usr1" {
			t.Fatalf("list %+v", got)
		}
	})

	names := []struct{ status, event string }{
		{"created", "inquiry.created"}, {"pending", "inquiry.started"}, {"completed", "inquiry.completed"},
		{"approved", "inquiry.approved"}, {"declined", "inquiry.declined"}, {"expired", "inquiry.expired"},
		{"failed", "inquiry.failed"}, {"needs_review", "inquiry.marked-for-review"},
	}
	for _, c := range names {
		t.Run("an inquiry "+c.status+" sends "+c.event, func(t *testing.T) {
			_, name, _ := simulate(t, New(), Input{Kind: "inquiry", Status: c.status, ReferenceID: "usr1"})
			if name != c.event {
				t.Fatalf("event %s", name)
			}
			if kind, status := EventInput(c.event); kind != "inquiry" || status != c.status {
				t.Fatalf("EventInput(%s) = %s %s", c.event, kind, status)
			}
		})
	}

	t.Run("a kebab webhook keeps Persona's default keys", func(t *testing.T) {
		e, _, raw := simulate(t, New(), Input{Kind: "inquiry", Status: "completed", ReferenceID: "usr1", Inflection: "kebab"})
		if at(e.Data.Attributes.Payload.Data, "attributes", "reference-id") != "usr1" || !strings.Contains(raw, `"created-at"`) {
			t.Fatalf("event %s", raw)
		}
	})
}

func TestCases(t *testing.T) {
	t.Run("a new open case is case.created and carries the business inquiry in included", func(t *testing.T) {
		a := New()
		e, name, raw := simulate(t, a, Input{Kind: "case", Status: "Open", ReferenceID: "cmp42", Fields: map[string]string{"business-name": "Jet Co"}})

		if name != "case.created" {
			t.Fatalf("event %s", name)
		}
		data := e.Data.Attributes.Payload.Data
		if data["type"] != "case" || !strings.HasPrefix(data["id"].(string), "case_") || at(data, "attributes", "status") != "Open" {
			t.Fatalf("payload.data %v", data)
		}
		included := e.Data.Attributes.Payload.Included
		if len(included) != 2 || included[0]["type"] != "inquiry" || at(included[0], "attributes", "referenceId") != "cmp42" {
			t.Fatalf("included %s", raw)
		}
		if at(included[0], "attributes", "fields", "businessName", "value") != "Jet Co" || at(included[1], "attributes", "fields", "association", "value") != "Control Person" {
			t.Fatalf("included %s", raw)
		}
	})

	t.Run("a case moving on is case.status-updated, and the API serves it with its inquiries", func(t *testing.T) {
		a := New()
		first, _, _ := simulate(t, a, Input{Kind: "case", Status: "Open", ReferenceID: "cmp42"})
		id := first.Data.Attributes.Payload.Data["id"].(string)

		e, name, _ := simulate(t, a, Input{ID: id, Status: "Approved", UpdatedAt: "2026-10-05T12:00:00Z"})

		attrs := e.Data.Attributes.Payload.Data["attributes"]
		if name != "case.status-updated" || at(attrs, "status") != "Approved" || at(attrs, "updatedAt") != "2026-10-05T12:00:00.000Z" || at(attrs, "resolvedAt") == nil {
			t.Fatalf("%s %v", name, attrs)
		}
		if at(e.Data.Attributes.Payload.Included[0], "attributes", "referenceId") != "cmp42" {
			t.Fatalf("the business inquiry lost its reference id: %v", e.Data.Attributes.Payload.Included[0])
		}
		code, out := get(t, a, "/_persona/api/v1/cases/"+id)
		if code != 200 || at(out, "data", "attributes", "status") != "Approved" {
			t.Fatalf("%d %v", code, out)
		}
		included, _ := out["included"].([]any)
		if len(included) != 2 {
			t.Fatalf("included %v", out["included"])
		}
		business, person := included[0], included[1]
		if at(business, "attributes", "reference-id") != "cmp42" || at(business, "attributes", "fields", "business-tax-identification-number", "value") != "12-3456789" ||
			at(business, "attributes", "fields", "business-physical-address-subdivision", "value") != "Ohio" || at(business, "attributes", "fields", "form-filler-is-also-control-person", "value") != false {
			t.Fatalf("business inquiry %v", business)
		}
		if at(person, "attributes", "reference-id") != nil || at(person, "attributes", "fields", "social-security-number", "value") != "123-45-6789" {
			t.Fatalf("control person inquiry %v", person)
		}
		if l := a.List(); len(l) != 1 || l[0].Kind != "case" || l[0].ReferenceID != "cmp42" {
			t.Fatalf("list %+v", l)
		}
	})

	refusals := []struct {
		name string
		in   Input
		want string
	}{
		{"an unknown inquiry status", Input{Kind: "inquiry", Status: "done"}, "an inquiry's status is one of"},
		{"an unknown case status", Input{Kind: "case", Status: "approved", ReferenceID: "cmp1"}, "a case's status is one of"},
		{"a case with no reference id", Input{Kind: "case", Status: "Open"}, "referenceId is required"},
		{"an updatedAt that is not a time", Input{Kind: "inquiry", UpdatedAt: "yesterday"}, "not an RFC 3339 time"},
		{"an unknown kind", Input{Kind: "account"}, "kind must be inquiry or case"},
		{"an id that is not an inquiry's", Input{Kind: "inquiry", ID: "case_1"}, "an inquiry id starts inq_"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			a := New()
			if _, _, err := a.Simulate(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if len(a.List()) != 0 {
				t.Fatalf("kept %+v", a.List())
			}
		})
	}
}

func TestAPI(t *testing.T) {
	a := New()
	e, _, _ := simulate(t, a, Input{Kind: "inquiry", Status: "completed", ReferenceID: "usr1"})
	id := e.Data.Attributes.Payload.Data["id"].(string)

	t.Run("refuses a request without a bearer token", func(t *testing.T) {
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_persona/inquiries/"+id, nil))
		if rec.Code != 401 || !strings.Contains(rec.Body.String(), "Must be authenticated") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	})

	t.Run("answers 404 for an unknown record", func(t *testing.T) {
		code, out := get(t, a, "/_persona/inquiries/inq_missing")
		if code != 404 || at(out["errors"].([]any)[0], "title") != "Record not found" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("keeps its records across a restart", func(t *testing.T) {
		raw, _ := json.Marshal(a.Snapshot())
		restored := New()
		if err := restored.Restore(raw); err != nil {
			t.Fatal(err)
		}
		if code, out := get(t, restored, "/_persona/inquiries/"+id); code != 200 || at(out, "data", "attributes", "reference-id") != "usr1" {
			t.Fatalf("%d %v", code, out)
		}
	})
}

func post(t *testing.T, a *API, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer persona_sandbox_x")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// The KYC and KYB services start an inquiry, resume it later, and expire its
// sessions first; the simulator then completes the same inquiry.
func TestCreateAndResumeInquiry(t *testing.T) {
	a := New()
	code, out := post(t, a, "/_persona/api/v1/inquiries", `{"data":{"attributes":{"inquiry-template-id":"itmpl_kyc","fields":{"name-first":"Morgan"}}},"meta":{"auto-create-account-reference-id":"usr_1"}}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	id, _ := at(out, "data", "id").(string)
	if !strings.HasPrefix(id, "inq_") {
		t.Fatalf("id %q", id)
	}
	if got := at(out, "data", "attributes", "reference-id"); got != "usr_1" {
		t.Errorf("reference-id %v", got)
	}
	if got := at(out, "data", "attributes", "status"); got != "created" {
		t.Errorf("status %v", got)
	}
	if got := at(out, "data", "attributes", "fields", "name-first", "value"); got != "Morgan" {
		t.Errorf("field %v", got)
	}
	if got := at(out, "data", "relationships", "inquiry-template", "data", "id"); got != "itmpl_kyc" {
		t.Errorf("template %v", got)
	}
	if code, _ := get(t, a, "/_persona/api/v1/inquiries/"+id); code != http.StatusOK {
		t.Errorf("get after create: %d", code)
	}
	if code, _ := post(t, a, "/_persona/api/v1/inquiry-sessions/expire-all", `{"meta":{"inquiry-ids":["`+id+`"]}}`); code != http.StatusOK {
		t.Errorf("expire-all: %d", code)
	}
	code, out = post(t, a, "/_persona/api/v1/inquiries/"+id+"/resume", "")
	if token, _ := at(out, "meta", "session-token").(string); code != http.StatusOK || token == "" {
		t.Fatalf("resume: %d %v", code, out)
	}
	simulate(t, a, Input{ID: id, Status: "completed"})
	if code, _ := post(t, a, "/_persona/api/v1/inquiries/"+id+"/resume", ""); code != http.StatusConflict {
		t.Errorf("resume a completed inquiry: %d, want 409", code)
	}
	if code, _ := post(t, a, "/_persona/api/v1/inquiries/inq_missing/resume", ""); code != http.StatusNotFound {
		t.Errorf("resume a missing inquiry: %d, want 404", code)
	}
}
