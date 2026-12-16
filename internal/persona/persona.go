// Package persona is the slice of Persona's API that code calls: it reads a
// record after a webhook (GET /inquiries/{id} and /cases/{id}), filled from
// the inquiries and cases the simulator reported, so a flow that fetches the
// record it was told about sees the same person or business the webhook
// described; and it starts and resumes inquiries (POST /inquiries,
// /inquiries/{id}/resume, /inquiry-sessions/expire-all), so a KYC or KYB
// flow gets an inquiry the simulator can then complete.
//
// Records are JSON:API resources with Persona's default kebab-case keys
// (attributes.fields["name-first"].value); webhooks carry the same record in
// the webhook's key inflection (camelCase by default here).
package persona

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/semper-aviation/localaws/internal/outbox"
)

// Statuses an inquiry and a case can report
// (https://docs.withpersona.com/inquiry-model-lifecycle,
// https://docs.withpersona.com/cases).
var (
	InquiryStatuses = []string{"created", "pending", "completed", "approved", "declined", "expired", "failed", "needs_review"}
	CaseStatuses    = []string{"Open", "Waiting on UBOs", "Ready for Review", "Approved", "Declined"}
	Inflections     = []string{"camel", "kebab", "snake"}
)

// inquiryEvents names the event an inquiry sends on reaching each status
// (https://docs.withpersona.com/webhooks-event-types).
var inquiryEvents = map[string]string{
	"created": "inquiry.created", "pending": "inquiry.started", "completed": "inquiry.completed",
	"approved": "inquiry.approved", "declined": "inquiry.declined", "expired": "inquiry.expired",
	"failed": "inquiry.failed", "needs_review": "inquiry.marked-for-review",
}

// Field is one value the simulator fills in, with Persona's field type and
// the fake-but-valid value used when none is given.
type Field struct {
	Name, Label, Type, Default string
}

// PersonFields describe the person an inquiry verifies (and a business's
// control person).
var PersonFields = []Field{
	{"name-first", "First name", "string", "Alexander"},
	{"name-last", "Last name", "string", "Sample"},
	{"birthdate", "Birthdate", "date", "1977-07-17"},
	{"email-address", "Email", "string", "alexander.sample@example.com"},
	{"phone-number", "Phone", "string", "+15555550100"},
	{"address-street-1", "Street", "string", "600 California Street"},
	{"address-city", "City", "string", "San Francisco"},
	{"address-subdivision", "State", "string", "CA"},
	{"address-postal-code", "Postal code", "string", "94109"},
	{"social-security-number", "SSN", "string", "123-45-6789"},
}

// BusinessFields describe the business a case verifies.
var BusinessFields = []Field{
	{"business-name", "Business name", "string", "Sample Aviation LLC"},
	{"business-tax-identification-number", "EIN", "string", "12-3456789"},
	{"business-url", "Website", "string", "https://example.com"},
	{"business-physical-address-street-1", "Business street", "string", "402 North High Street"},
	{"business-physical-address-city", "Business city", "string", "Columbus"},
	{"business-physical-address-subdivision", "Business state", "string", "Ohio"},
	{"business-physical-address-postal-code", "Business postal code", "string", "43215"},
}

// Input is one simulated status change. An empty ID starts a new inquiry or
// case; a known one moves it on, keeping the values it already has.
type Input struct {
	Kind        string            `json:"kind"`
	Status      string            `json:"status"`
	ReferenceID string            `json:"referenceId"`
	ID          string            `json:"id"`
	UpdatedAt   string            `json:"updatedAt"`
	Inflection  string            `json:"inflection"`
	Fields      map[string]string `json:"fields"`
}

// Summary is a stored inquiry or case, for pickers.
type Summary struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	ReferenceID string `json:"referenceId"`
	UpdatedAt   string `json:"updatedAt"`
}

// API keeps inquiries and cases and serves them.
type API struct {
	mu        sync.Mutex
	inquiries map[string]map[string]any
	cases     map[string]map[string]any
	order     []string
	OnChange  func()
}

// New returns an empty Persona.
func New() *API {
	return &API{inquiries: map[string]map[string]any{}, cases: map[string]map[string]any{}}
}

const stampFormat = "2006-01-02T15:04:05.000Z"

// EventInput reads an event name (inquiry.completed, case.status-updated)
// into the kind and status it reports.
func EventInput(event string) (kind, status string) {
	for s, name := range inquiryEvents {
		if name == event {
			return "inquiry", s
		}
	}
	if strings.HasPrefix(event, "case.") {
		return "case", ""
	}
	return "", ""
}

// Simulate records a status change and returns the signed-to-be webhook
// body and its event name.
func (a *API) Simulate(in Input) ([]byte, string, error) {
	if in.Kind == "" {
		switch {
		case strings.HasPrefix(in.ID, "inq_"):
			in.Kind = "inquiry"
		case strings.HasPrefix(in.ID, "case_"):
			in.Kind = "case"
		}
	}
	if in.Inflection == "" {
		in.Inflection = "camel"
	}
	if !slices.Contains(Inflections, in.Inflection) {
		return nil, "", fmt.Errorf("inflection %q is not one of %s", in.Inflection, strings.Join(Inflections, ", "))
	}
	updated := time.Now().UTC()
	if in.UpdatedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, in.UpdatedAt)
		if err != nil {
			return nil, "", fmt.Errorf("updatedAt %q is not an RFC 3339 time (2025-09-10T16:13:13Z)", in.UpdatedAt)
		}
		updated = t.UTC()
	}
	a.mu.Lock()
	var (
		data     map[string]any
		included []any
		event    string
		err      error
	)
	switch in.Kind {
	case "inquiry":
		if in.Status == "" {
			in.Status = "completed"
		}
		data, event, err = a.inquiryLocked(in, updated)
		included = []any{}
	case "case":
		if in.Status == "" {
			in.Status = "Open"
		}
		data, included, event, err = a.caseLocked(in, updated)
	default:
		err = fmt.Errorf("kind must be inquiry or case, not %q", in.Kind)
	}
	a.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	if a.OnChange != nil {
		a.OnChange()
	}
	body := map[string]any{"data": map[string]any{
		"type": "event",
		"id":   "evt_" + outbox.NewID(14),
		"attributes": inflect(map[string]any{
			"name":        event,
			"payload":     map[string]any{"data": data, "included": included},
			"created-at":  time.Now().UTC().Format(stampFormat),
			"redacted-at": nil,
		}, in.Inflection),
	}}
	raw, err := json.Marshal(body)
	return raw, event, err
}

func (a *API) inquiryLocked(in Input, updated time.Time) (map[string]any, string, error) {
	if !slices.Contains(InquiryStatuses, in.Status) {
		return nil, "", fmt.Errorf("an inquiry's status is one of %s, not %q", strings.Join(InquiryStatuses, ", "), in.Status)
	}
	inquiry, err := a.upsertInquiryLocked(in.ID, in.ReferenceID, in.Status, updated, PersonFields, in.Fields)
	if err != nil {
		return nil, "", err
	}
	return clone(inquiry), inquiryEvents[in.Status], nil
}

// upsertInquiryLocked creates or moves on an inquiry with fields from spec,
// taking values, else what it has, else the defaults.
func (a *API) upsertInquiryLocked(id, referenceID, status string, updated time.Time, spec []Field, values map[string]string) (map[string]any, error) {
	inquiry, exists := a.inquiries[id]
	if id != "" && !exists && !strings.HasPrefix(id, "inq_") {
		return nil, fmt.Errorf("an inquiry id starts inq_, not %q", id)
	}
	if !exists {
		if id == "" {
			id = "inq_" + randomID()
		}
		inquiry = newInquiry(id, updated)
		a.inquiries[id] = inquiry
		a.order = append(a.order, id)
	}
	attrs := inquiry["attributes"].(map[string]any)
	if referenceID != "" {
		attrs["reference-id"] = referenceID
	}
	setFields(attrs, spec, values)
	setInquiryStatus(attrs, status, updated)
	return inquiry, nil
}

func (a *API) caseLocked(in Input, updated time.Time) (map[string]any, []any, string, error) {
	if !slices.Contains(CaseStatuses, in.Status) {
		return nil, nil, "", fmt.Errorf("a case's status is one of %s, not %q", strings.Join(CaseStatuses, ", "), in.Status)
	}
	kase, exists := a.cases[in.ID]
	if in.ID != "" && !exists && !strings.HasPrefix(in.ID, "case_") {
		return nil, nil, "", fmt.Errorf("a case id starts case_, not %q", in.ID)
	}
	referenceID := in.ReferenceID
	if exists && referenceID == "" {
		referenceID, _ = businessInquiryOf(a, kase)["attributes"].(map[string]any)["reference-id"].(string)
	}
	if referenceID == "" {
		// The business is identified by the business inquiry's reference id.
		return nil, nil, "", errors.New("referenceId is required for a case: the id your app gave the business's inquiry")
	}
	event := "case.status-updated"
	if !exists {
		id := in.ID
		if id == "" {
			id = "case_" + randomID()
		}
		kase = newCase(id, updated)
		a.cases[id] = kase
		a.order = append(a.order, id)
		if in.Status == "Open" {
			event = "case.created"
		}
	}
	attrs := kase["attributes"].(map[string]any)
	inquiryIDs := relatedIDs(kase)
	businessID, personID := "", ""
	if len(inquiryIDs) == 2 {
		businessID, personID = inquiryIDs[0], inquiryIDs[1]
	}
	business, err := a.upsertInquiryLocked(businessID, referenceID, "completed", updated, append(slices.Clone(BusinessFields), formFillerFields(in.Fields)...), in.Fields)
	if err != nil {
		return nil, nil, "", err
	}
	bf := business["attributes"].(map[string]any)["fields"].(map[string]any)
	bf["kyb-case-id"] = map[string]any{"type": "string", "value": kase["id"]}
	person, err := a.upsertInquiryLocked(personID, "", "completed", updated, append(slices.Clone(PersonFields), Field{"association", "", "string", "Control Person"}), in.Fields)
	if err != nil {
		return nil, nil, "", err
	}
	kase["relationships"].(map[string]any)["inquiries"] = map[string]any{"data": []any{
		map[string]any{"type": "inquiry", "id": business["id"]}, map[string]any{"type": "inquiry", "id": person["id"]},
	}}
	// The case shows the business's fields, as a KYB template's case does.
	caseFields := map[string]any{}
	for _, f := range BusinessFields {
		caseFields[f.Name] = bf[f.Name]
	}
	attrs["fields"] = caseFields
	attrs["status"], attrs["updated-at"] = in.Status, updated.Format(stampFormat)
	attrs["resolved-at"], attrs["resolution"] = nil, nil
	if in.Status == "Approved" || in.Status == "Declined" {
		attrs["resolved-at"], attrs["resolution"] = updated.Format(stampFormat), strings.ToLower(in.Status)
	}
	return clone(kase), []any{clone(business), clone(person)}, event, nil
}

// formFillerFields say the person filling in the KYB form is not the
// control person or an owner, so the control person's own inquiry is used.
func formFillerFields(values map[string]string) []Field {
	first, last := PersonFields[0].Default, PersonFields[1].Default
	if v := values["name-first"]; v != "" {
		first = v
	}
	if v := values["name-last"]; v != "" {
		last = v
	}
	return []Field{
		{"form-filler-name-first", "", "string", first},
		{"form-filler-name-last", "", "string", last},
		{"form-filler-job-title", "", "string", "CEO"},
		{"form-filler-is-also-control-person", "", "boolean", "false"},
		{"form-filler-is-also-owner", "", "boolean", "false"},
		{"form-filler-percentage-ownership", "", "number", "0"},
	}
}

func businessInquiryOf(a *API, kase map[string]any) map[string]any {
	if ids := relatedIDs(kase); len(ids) > 0 {
		if inq, ok := a.inquiries[ids[0]]; ok {
			return inq
		}
	}
	return map[string]any{"attributes": map[string]any{}}
}

func relatedIDs(kase map[string]any) []string {
	rel, _ := kase["relationships"].(map[string]any)
	inq, _ := rel["inquiries"].(map[string]any)
	data, _ := inq["data"].([]any)
	var out []string
	for _, d := range data {
		if m, ok := d.(map[string]any); ok {
			out = append(out, fmt.Sprint(m["id"]))
		}
	}
	return out
}

func newInquiry(id string, at time.Time) map[string]any {
	created := at.Format(stampFormat)
	attrs := map[string]any{
		"status": "created", "reference-id": nil, "note": nil, "behaviors": map[string]any{}, "tags": []any{},
		"creator": "localaws", "reviewer-comment": nil, "created-at": created, "updated-at": created,
		"started-at": nil, "expires-at": nil, "completed-at": nil, "failed-at": nil, "marked-for-review-at": nil,
		"decisioned-at": nil, "expired-at": nil, "redacted-at": nil, "previous-step-name": nil, "next-step-name": "start",
		"name-middle": nil, "address-street-2": nil, "identification-number": nil, "fields": map[string]any{},
	}
	return map[string]any{
		"type": "inquiry", "id": id, "attributes": attrs,
		"relationships": map[string]any{
			"account":          map[string]any{"data": map[string]any{"type": "account", "id": "act_" + randomID()}},
			"template":         map[string]any{"data": nil},
			"inquiry-template": map[string]any{"data": map[string]any{"type": "inquiry-template", "id": "itmpl_localaws"}},
			"reports":          map[string]any{"data": []any{}},
			"verifications":    map[string]any{"data": []any{}},
			"sessions":         map[string]any{"data": []any{}},
			"documents":        map[string]any{"data": []any{}},
			"selfies":          map[string]any{"data": []any{}},
		},
	}
}

func newCase(id string, at time.Time) map[string]any {
	created := at.Format(stampFormat)
	return map[string]any{
		"type": "case", "id": id,
		"attributes": map[string]any{
			"status": "Open", "name": "KYB-" + strings.ToUpper(randomID()[:6]), "resolution": nil,
			"created-at": created, "updated-at": created, "assigned-at": nil, "resolved-at": nil, "redacted-at": nil,
			"sla-expires-at": nil, "creator-id": "wfr_localaws", "creator-type": "workflow-run", "assignee-id": nil,
			"assigner-id": nil, "assigner-type": nil, "resolver-id": nil, "resolver-type": nil, "tags": []any{}, "fields": map[string]any{},
		},
		"relationships": map[string]any{
			"inquiries": map[string]any{"data": []any{}}, "accounts": map[string]any{"data": []any{}},
			"reports": map[string]any{"data": []any{}}, "verifications": map[string]any{"data": []any{}}, "txns": map[string]any{"data": []any{}},
		},
	}
}

// setFields fills attributes.fields (and, for the person fields, the
// attributes Persona mirrors them to) from values, else what they hold, else
// the defaults.
func setFields(attrs map[string]any, spec []Field, values map[string]string) {
	fields := attrs["fields"].(map[string]any)
	for _, f := range spec {
		v := values[f.Name]
		if v == "" {
			if _, has := fields[f.Name]; has {
				continue
			}
			v = f.Default
		}
		value := typed(f.Type, v)
		fields[f.Name] = map[string]any{"type": f.Type, "value": value}
		if slices.ContainsFunc(PersonFields, func(p Field) bool { return p.Name == f.Name }) {
			attrs[f.Name] = value
		}
	}
	if abbr, ok := attrs["address-subdivision"].(string); ok {
		attrs["address-subdivision-abbr"] = abbr
	}
	if zip, ok := attrs["address-postal-code"].(string); ok {
		attrs["address-postal-code-abbr"] = zip
	}
}

func typed(kind, v string) any {
	switch kind {
	case "boolean":
		return v == "true"
	case "number":
		var n float64
		_, _ = fmt.Sscan(v, &n)
		return n
	}
	return v
}

// setInquiryStatus sets the status and the timestamps Persona sets on the
// way to it.
func setInquiryStatus(attrs map[string]any, status string, at time.Time) {
	now := at.Format(stampFormat)
	attrs["status"], attrs["updated-at"] = status, now
	setOnce := func(key string) {
		if attrs[key] == nil {
			attrs[key] = now
		}
	}
	if status != "created" {
		setOnce("started-at")
	}
	switch status {
	case "completed":
		setOnce("completed-at")
	case "approved", "declined":
		setOnce("completed-at")
		attrs["decisioned-at"] = now
	case "failed":
		attrs["failed-at"] = now
	case "expired":
		attrs["expired-at"] = now
	case "needs_review":
		setOnce("completed-at")
		attrs["marked-for-review-at"] = now
	}
	attrs["next-step-name"] = map[bool]string{true: "start", false: "success"}[status == "created" || status == "pending"]
}

// inflect renames keys from kebab-case to the webhook's inflection, all the
// way down, as Persona does for a webhook's key inflection setting.
func inflect(v any, inflection string) any {
	if inflection == "kebab" {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, child := range x {
			out[inflectKey(k, inflection)] = inflect(child, inflection)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, child := range x {
			out[i] = inflect(child, inflection)
		}
		return out
	}
	return v
}

func inflectKey(k, inflection string) string {
	if inflection == "snake" {
		return strings.ReplaceAll(k, "-", "_")
	}
	var b strings.Builder
	upper := false
	for _, r := range k {
		if r == '-' {
			upper = true
			continue
		}
		if upper {
			r = unicode.ToUpper(r)
			upper = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// List summarises the stored inquiries and cases, newest first; a case's
// own inquiries are left out.
func (a *API) List() []Summary {
	a.mu.Lock()
	defer a.mu.Unlock()
	inCase := map[string]bool{}
	for _, c := range a.cases {
		for _, id := range relatedIDs(c) {
			inCase[id] = true
		}
	}
	var out []Summary
	for i := len(a.order) - 1; i >= 0; i-- {
		id := a.order[i]
		if c, ok := a.cases[id]; ok {
			attrs := c["attributes"].(map[string]any)
			ref, _ := businessInquiryOf(a, c)["attributes"].(map[string]any)["reference-id"].(string)
			out = append(out, Summary{ID: id, Kind: "case", Status: fmt.Sprint(attrs["status"]), ReferenceID: ref, UpdatedAt: fmt.Sprint(attrs["updated-at"])})
		} else if inq, ok := a.inquiries[id]; ok && !inCase[id] {
			attrs := inq["attributes"].(map[string]any)
			ref, _ := attrs["reference-id"].(string)
			out = append(out, Summary{ID: id, Kind: "inquiry", Status: fmt.Sprint(attrs["status"]), ReferenceID: ref, UpdatedAt: fmt.Sprint(attrs["updated-at"])})
		}
	}
	return out
}

// ServeHTTP answers (under /_persona, with or without Persona's /api/v1):
//
//	GET  /inquiries/{id}, /cases/{id}   the record, with a case's related inquiries in included
//	POST /inquiries                     a new inquiry (status created) from the template, fields and
//	                                    meta.auto-create-account-reference-id the body names
//	POST /inquiries/{id}/resume         the inquiry and a new meta.session-token while it is created or
//	                                    pending; 409 once it has moved on, as Persona answers
//	POST /inquiry-sessions/expire-all   200: the fake keeps no sessions
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/_persona"), "/api/v1")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeErrors(w, http.StatusUnauthorized, "Must be authenticated to access this endpoint", "")
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if r.Method == http.MethodPost {
		switch {
		case len(parts) == 1 && parts[0] == "inquiries":
			a.createInquiry(w, r)
			return
		case len(parts) == 3 && parts[0] == "inquiries" && parts[2] == "resume":
			a.resumeInquiry(w, parts[1])
			return
		case len(parts) == 2 && parts[0] == "inquiry-sessions" && parts[1] == "expire-all":
			writeJSON(w, http.StatusOK, map[string]any{"data": []any{}})
			return
		}
	}
	kind, id := parts[0], ""
	if len(parts) == 2 {
		id = parts[1]
	}
	if r.Method != http.MethodGet || id == "" || (kind != "inquiries" && kind != "cases") {
		writeErrors(w, http.StatusNotFound, "Not found",
			"localaws serves GET /inquiries/{id}, GET /cases/{id}, POST /inquiries, POST /inquiries/{id}/resume and POST /inquiry-sessions/expire-all")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var data map[string]any
	included := []any{}
	if kind == "inquiries" {
		data = a.inquiries[id]
	} else if data = a.cases[id]; data != nil {
		for _, inqID := range relatedIDs(data) {
			if inq, ok := a.inquiries[inqID]; ok {
				included = append(included, inq)
			}
		}
	}
	if data == nil {
		name := map[string]string{"inquiries": "Inquiry", "cases": "Case"}[kind]
		writeErrors(w, http.StatusNotFound, "Record not found", fmt.Sprintf("Could not find %s with id %s", name, id))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "included": included})
}

// createInquiry starts an inquiry as Persona's POST /inquiries does: status
// created, the template and fields the body gives, the account reference
// from meta.auto-create-account-reference-id (what the webhook later names).
func (a *API) createInquiry(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Data struct {
			Attributes struct {
				TemplateID  string         `json:"inquiry-template-id"`
				ReferenceID string         `json:"reference-id"`
				Fields      map[string]any `json:"fields"`
			} `json:"attributes"`
		} `json:"data"`
		Meta struct {
			AccountReferenceID string `json:"auto-create-account-reference-id"`
		} `json:"meta"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeErrors(w, http.StatusBadRequest, "Bad request", "the body is not JSON")
		return
	}
	attrs := body.Data.Attributes
	referenceID := body.Meta.AccountReferenceID
	if referenceID == "" {
		referenceID = attrs.ReferenceID
	}
	now := time.Now().UTC()
	a.mu.Lock()
	id := "inq_" + randomID()
	inquiry := newInquiry(id, now)
	a.inquiries[id] = inquiry
	a.order = append(a.order, id)
	ia := inquiry["attributes"].(map[string]any)
	if referenceID != "" {
		ia["reference-id"] = referenceID
	}
	fields := ia["fields"].(map[string]any)
	for k, v := range attrs.Fields {
		fields[k] = map[string]any{"type": "string", "value": v}
	}
	if attrs.TemplateID != "" {
		inquiry["relationships"].(map[string]any)["inquiry-template"] = map[string]any{"data": map[string]any{"type": "inquiry-template", "id": attrs.TemplateID}}
	}
	out := clone(inquiry)
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": out, "included": []any{}, "meta": map[string]any{"session-token": sessionToken()}})
}

// resumeInquiry gives an open inquiry a new session; one that has moved on
// (completed, approved, declined, needs review, ...) cannot be resumed.
func (a *API) resumeInquiry(w http.ResponseWriter, id string) {
	a.mu.Lock()
	inquiry, ok := a.inquiries[id]
	var out map[string]any
	status := ""
	if ok {
		status, _ = inquiry["attributes"].(map[string]any)["status"].(string)
		out = clone(inquiry)
	}
	a.mu.Unlock()
	switch {
	case !ok:
		writeErrors(w, http.StatusNotFound, "Record not found", fmt.Sprintf("Could not find Inquiry with id %s", id))
	case status != "created" && status != "pending":
		writeErrors(w, http.StatusConflict, "Conflict", fmt.Sprintf("Inquiry %s is %s and cannot be resumed", id, status))
	default:
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "meta": map[string]any{"session-token": sessionToken()}})
	}
}

// sessionToken looks like Persona's inquiry session tokens; nothing checks it.
func sessionToken() string { return "localaws-session-" + randomID() }

func writeErrors(w http.ResponseWriter, status int, title, details string) {
	e := map[string]any{"title": title}
	if details != "" {
		e["details"] = details
	}
	writeJSON(w, status, map[string]any{"errors": []any{e}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type snapshot struct {
	Inquiries map[string]map[string]any `json:"inquiries"`
	Cases     map[string]map[string]any `json:"cases"`
	Order     []string                  `json:"order"`
}

// Snapshot persists every inquiry and case.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(snapshot{a.inquiries, a.cases, a.order})
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.Inquiries != nil {
		a.inquiries = s.Inquiries
	}
	if s.Cases != nil {
		a.cases = s.Cases
	}
	a.order = s.Order
	return nil
}

// Reset forgets every inquiry and case.
func (a *API) Reset() {
	a.mu.Lock()
	a.inquiries, a.cases, a.order = map[string]map[string]any{}, map[string]map[string]any{}, nil
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
}

// clone deep-copies a record through JSON, so an event never shares maps
// with the stored record.
func clone(v map[string]any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// randomID is a 28-character suffix in Persona's alphabet (inq_…, case_…).
func randomID() string {
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	raw := make([]byte, 28)
	_, _ = rand.Read(raw)
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(raw)
}
