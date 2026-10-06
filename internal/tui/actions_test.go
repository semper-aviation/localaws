package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

const secondInvocation = `{"id": "5f1c2a9e-0000-4000-8000-000000000002", "function": "stripe-webhook-callback-sandbox",
  "status": "ok", "durationMs": 42, "request": "{}", "logs": ["INFO the second one"]}`

func onePost(t *testing.T, f *fakeServer, path, want string) {
	t.Helper()
	posts := f.sent("POST", path)
	if len(posts) != 1 {
		t.Fatalf("%d POSTs to %s, want 1", len(posts), path)
	}
	jsonEqual(t, posts[0].body, want)
}

func noPost(t *testing.T, f *fakeServer, path string) {
	t.Helper()
	if n := len(f.sent("POST", path)); n != 0 {
		t.Fatalf("%d POSTs to %s, want none", n, path)
	}
}

func TestPurgeAsksFirstThenPostsTheQueue(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "3", "j", "x")
	mustShow(t, m, "Purge every message in goodwin-hubspot-book-trip-dlq-sandbox?")
	noPost(t, f, "/_localaws/api/sqs/purge")

	press(t, m, "y")
	onePost(t, f, "/_localaws/api/sqs/purge", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
	mustShow(t, m, "purged goodwin-hubspot-book-trip-dlq-sandbox")
}

func TestPurgeCanBeCancelled(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "3", "x", "n")
	noPost(t, f, "/_localaws/api/sqs/purge")
	mustNotShow(t, m, "Purge every message")
}

func TestRedriveOnlyFromADeadLetterQueue(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/sqs/redrive", `{"moved": 2, "to": "goodwin-hubspot-book-trip-sandbox"}`)
	m := start(t, f)
	press(t, m, "3", "d")
	mustShow(t, m, "goodwin-hubspot-book-trip-sandbox is not a dead-letter queue")
	noPost(t, f, "/_localaws/api/sqs/redrive")

	press(t, m, "j", "d")
	onePost(t, f, "/_localaws/api/sqs/redrive", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
	mustShow(t, m, "moved 2 messages to goodwin-hubspot-book-trip-sandbox")
}

func TestSendToAFIFOQueueFillsGroupAndDedupIDs(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/sqs/send", `{"messageId": "msg-1"}`)
	m := start(t, f)
	press(t, m, "3", "G", "s")
	mustShow(t, m, "Message group ID", "Deduplication ID", "ctrl+s send")
	press(t, m, "ctrl+s")
	posts := f.sent("POST", "/_localaws/api/sqs/send")
	if len(posts) != 1 || !strings.Contains(posts[0].body, `"groupId":"localaws"`) || !strings.Contains(posts[0].body, `"dedupId":"`) ||
		!strings.Contains(posts[0].body, `"body":"{}"`) {
		t.Fatalf("posts = %+v", posts)
	}
	mustShow(t, m, "sent msg-1 to goodwin-zapier-integration-delivery-sandbox.fifo")
}

func TestInvokeSendsTheEditedEventAndOpensTheInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/invoke", `{"requestId": "77777777-0000-4000-8000-000000000009", "failed": false}`)
	f.answer("GET /_localaws/api/invocations/77777777-0000-4000-8000-000000000009", `{"id": "77777777-0000-4000-8000-000000000009",
		"function": "payment-update-notifications-sandbox", "status": "ok", "request": "{\"hello\":\"world\"}", "logs": ["INFO invoked by hand"]}`)
	m := start(t, f)
	press(t, m, "2", "i")
	mustShow(t, m, "Invoke payment-update-notifications-sandbox", "ctrl+s invoke")

	press(t, m, "backspace", "backspace", `{"hello":"world"}`, "ctrl+s")
	onePost(t, f, "/_localaws/api/invoke", `{"function": "payment-update-notifications-sandbox", "payload": {"hello": "world"}, "async": false}`)
	if m.current().view.name() != "Invocations" || m.detail == nil {
		t.Fatalf("after invoking, tab %s with detail %v", m.current().view.name(), m.detail)
	}
	mustShow(t, m, "INFO invoked by hand", `"hello": "world"`, "invoked payment-update-notifications-sandbox (ok)")
}

func TestInvokeRejectsAnEventThatIsNotJSON(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "2", "i", "backspace", "x", "ctrl+s")
	mustShow(t, m, "the event is not valid JSON")
	noPost(t, f, "/_localaws/api/invoke")
	press(t, m, "esc")
	mustNotShow(t, m, "Invoke payment-update-notifications-sandbox")
}

func TestReplayRunsTheEventAgainAndJumpsToTheNewInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000001/replay",
		`{"requestId": "5f1c2a9e-0000-4000-8000-000000000002", "failed": false}`)
	f.answer("GET /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000002", secondInvocation)
	m := start(t, f)
	press(t, m, "R")
	mustShow(t, m, "replayed 5f1c2a9e as 5f1c2a9e-0000-4000-8000-000000000002 (ok)", "INFO the second one")
	press(t, m, "esc")
	if r, _ := m.current().grid.selected(); r.id != "5f1c2a9e-0000-4000-8000-000000000002" {
		t.Fatalf("selected %q after the jump", r.id)
	}
}

func TestFunctionFilterCyclesThroughTheListedFunctions(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	lastQuery := func() string {
		gets := f.sent("GET", "/_localaws/api/invocations")
		return gets[len(gets)-1].query
	}
	press(t, m, "f")
	if q := lastQuery(); q != "function=payment-update-notifications-sandbox&limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "function payment-update-notifications-sandbox")
	press(t, m, "f")
	if q := lastQuery(); q != "function=stripe-webhook-callback-sandbox&limit=200" {
		t.Fatalf("query = %q", q)
	}
	press(t, m, "f")
	if q := lastQuery(); q != "limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "all functions")
}

func TestRunNowFiresTheSchedulesFunctionAndOpensTheInvocation(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/schedules/run", `{"requestIds": ["5f1c2a9e-0000-4000-8000-000000000002"]}`)
	f.answer("GET /_localaws/api/invocations/5f1c2a9e-0000-4000-8000-000000000002", secondInvocation)
	m := start(t, f)
	press(t, m, "4", "j", "x")
	mustShow(t, m, "email-classifier-s3 is an event-pattern rule")
	noPost(t, f, "/_localaws/api/schedules/run")

	press(t, m, "k", "enter")
	onePost(t, f, "/_localaws/api/schedules/run", `{"function": "invoice-snapshot-sandbox"}`)
	if m.current().view.name() != "Invocations" {
		t.Fatalf("tab %s after run now", m.current().view.name())
	}
	mustShow(t, m, "INFO the second one", "ran invoice-snapshot-sandbox: 1 invocation")
}

func TestStripeWebhookDefaultsTheEventFromTheStatus(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/webhooks/send", `{"function": "stripe-webhook-callback-sandbox", "status": 200,
		"response": "{\"received\":true}", "event": "payment_intent.amount_capturable_updated"}`)
	m := start(t, f)
	gotoTab(t, m, "Stripe")
	press(t, m, "w")
	mustShow(t, m, "payment_intent.amount_capturable_updated")
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/webhooks/send",
		`{"provider": "stripe", "event": "payment_intent.amount_capturable_updated", "ref": "pi_123"}`)
	if m.detail == nil {
		t.Fatal("the webhook's answer is not shown")
	}
	mustShow(t, m, `"received": true`, "stripe payment_intent.amount_capturable_updated → 200")
}

func TestWebhookKeyFollowsTheConfiguredWebhookFunctions(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "2", "w")
	mustShow(t, m, "payment-update-notifications-sandbox does not receive any provider's webhooks")

	press(t, m, "j", "w")
	mustShow(t, m, "Send a signed stripe webhook")
}

func TestSMSStatusCallbackReportsOnTheSelectedSMS(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/webhooks/send", `{"function": "twilio-webhook-callback-sandbox", "status": 200, "response": "", "event": "delivered"}`)
	m := start(t, f)
	press(t, m, "5", "t")
	mustShow(t, m, "t reports on an SMS; this is mail")

	press(t, m, "down", "t", "enter")
	onePost(t, f, "/_localaws/api/webhooks/send", `{"provider": "twilio", "event": "delivered", "ref": "SM0123456789"}`)
}

func TestKindKeyRefetchesTheOutbox(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "5", "k")
	gets := f.sent("GET", "/_localaws/api/outbox")
	if q := gets[len(gets)-1].query; q != "kind=mail&limit=200" {
		t.Fatalf("query = %q", q)
	}
	mustShow(t, m, "mail (1)")
	press(t, m, "?")
	mustShow(t, m, "k next kind")
	mustNotShow(t, m, "↑/k")
}

func TestReplayModeKeySetsTheNextMode(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	gotoTab(t, m, "Replay")
	press(t, m, "m")
	onePost(t, f, "/_localaws/api/replay/mode", `{"var": "FLIGHTAWARE_API_URL", "mode": "replay"}`)
}

func TestHookStatusMustBeAnHTTPStatus(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	gotoTab(t, m, "Hooks")
	press(t, m, "s", "abc", "enter")
	mustShow(t, m, "a status is a number from 100 to 599")
	noPost(t, f, "/_localaws/api/hooks/respond")

	press(t, m, "backspace", "backspace", "backspace", "503", "enter")
	onePost(t, f, "/_localaws/api/hooks/respond", `{"name": "zapier", "status": 503}`)
	mustShow(t, m, "zapier now answers 503")
}

func TestResetPicksAComponentAndConfirms(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	press(t, m, "X")
	mustShow(t, m, "Reset which component?", "all", "invocations", "sqs")
	press(t, m, "j", "enter")
	mustShow(t, m, "Reset invocations?")
	noPost(t, f, "/_localaws/api/reset")
	press(t, m, "y")
	onePost(t, f, "/_localaws/api/reset", `{"component": "invocations"}`)
}

func TestAWebhookFormWithoutFieldsIsSafe(t *testing.T) {
	f := newFakeServer(t)
	m := start(t, f)
	// A provider the TUI has no fields for: every key a form handles.
	m.openModal(webhookForm("acme"))
	press(t, m, "tab", "shift+tab", "x", "backspace", "ctrl+s")
	m.openModal(webhookForm("acme"))
	press(t, m, "enter")
	if n := len(f.sent("POST", "/_localaws/api/webhooks/send")); n != 2 {
		t.Fatalf("%d webhooks sent, want 2", n)
	}
}

func TestWebhookKeyDoesNotOfferAProviderItCannotSend(t *testing.T) {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/status", strings.Replace(statusJSON,
		`"webhooks": {"stripe": "stripe-webhook-callback-sandbox"}`, `"webhooks": {"acme": "stripe-webhook-callback-sandbox"}`, 1))
	m := start(t, f)
	press(t, m, "2", "j", "w")
	mustShow(t, m, "the TUI cannot send acme webhooks")
	if m.modal != nil {
		t.Fatal("a form opened for acme")
	}
}

func TestAnotherCheckoutsServerIsReadOnly(t *testing.T) {
	f := newFakeServer(t)
	c := newClient(f.URL)
	c.dataDir = "/this/checkout/.data" // the fake server's state is in /tmp/localaws
	m := newModel(c)
	send(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	drive(t, m, m.Init())
	mustShow(t, m, "another checkout's server (state in /tmp/localaws): read-only", "payment-update-notifications-sandbox")

	press(t, m, "3", "j", "x", "y")
	noPost(t, f, "/_localaws/api/sqs/purge")
	mustShow(t, m, "it belongs to another checkout")

	c.dataDir = "/tmp/localaws"
	press(t, m, "x", "y")
	onePost(t, f, "/_localaws/api/sqs/purge", `{"queue": "goodwin-hubspot-book-trip-dlq-sandbox"}`)
}

const (
	hubspotDealsJSON = `[{"id": "41000000001", "type": "deals", "properties": {"dealname": "TEB to PBI", "amount": "10"},
	  "createdAt": "2026-10-03T09:00:00Z", "updatedAt": "2026-10-03T09:00:00Z", "archived": false}]`
	hubspotSchemaJSON = `{"types": ["companies", "contacts", "deals", "p_legs"],
	  "properties": {"deals": [{"name": "dealstage", "label": "Deal stage", "type": "enumeration", "fieldType": "select",
	    "options": [{"value": "quoted", "label": "Quoted"}, {"value": "booked", "label": "Booked"}]}]},
	  "associationTypes": [
	    {"typeId": 289, "label": "Operator"},
	    {"typeId": 341, "fromType": "deals", "toType": "companies", "default": true, "inverseTypeId": 342},
	    {"typeId": 5, "fromType": "deals", "toType": "companies", "label": "Primary", "inverseTypeId": 6},
	    {"typeId": 3, "fromType": "deals", "toType": "contacts", "default": true, "inverseTypeId": 4}]}`
	hubspotLinksJSON = `[{"type": "companies", "id": "2", "name": "Jet Excellence", "exists": true,
	    "types": [{"typeId": 341, "default": true, "inverseTypeId": 342}, {"typeId": 5, "label": "Primary", "inverseTypeId": 6}]},
	  {"type": "contacts", "id": "9", "exists": false, "types": [{"typeId": 3, "default": true, "inverseTypeId": 4}]}]`
)

// hubspotServer is the fake server holding one deal, associated with a
// company and a contact the local HubSpot lacks.
func hubspotServer(t *testing.T) *fakeServer {
	f := newFakeServer(t)
	f.answer("GET /_localaws/api/hubspot/objects", hubspotDealsJSON)
	f.answer("GET /_localaws/api/hubspot/schema", hubspotSchemaJSON)
	f.answer("GET /_localaws/api/hubspot/objects/deals/41000000001", `{"object": `+strings.Trim(hubspotDealsJSON, "[]")+`, "links": `+hubspotLinksJSON+`}`)
	f.answer("GET /_localaws/api/hubspot/objects/deals/41000000001/associations", hubspotLinksJSON)
	return f
}

func TestHubSpotRecordShowsAssociationsBothWays(t *testing.T) {
	m := start(t, hubspotServer(t))
	gotoTab(t, m, "HubSpot")
	press(t, m, "enter")
	mustShow(t, m, "dealname", "TEB to PBI", "Associations (2)",
		"→ companies 2  Jet Excellence  341 unlabelled / 342 · 5 Primary / 6",
		"→ contacts 9  (not in the local HubSpot)  3 unlabelled / 4")
}

func TestHubSpotNewRecordOffersTypesAndConfiguredProperties(t *testing.T) {
	f := hubspotServer(t)
	created := `{"id": "123", "type": "deals", "properties": {"dealstage": "quoted"}}`
	f.answer("POST /_localaws/api/hubspot/objects", created)
	f.answer("GET /_localaws/api/hubspot/objects/deals/123", `{"object": `+created+`, "links": []}`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "n")
	mustShow(t, m, "New HubSpot record of which type?", "p_legs", "another type…", "› deals")

	press(t, m, "enter")
	mustShow(t, m, "New deals", "# dealstage: Deal stage, one of quoted (Quoted) | booked (Booked)", "dealstage=")
	// The editor has the cursor, after "dealstage=".
	press(t, m, "quoted", "shift+tab", "123", "ctrl+s")
	onePost(t, f, "/_localaws/api/hubspot/objects", `{"type": "deals", "id": "123", "properties": {"dealstage": "quoted"}}`)
	if m.detail == nil || m.detail.title != "deals  123" {
		t.Fatalf("the new record is not open: %+v", m.detail)
	}
	mustShow(t, m, "created deals 123", "quoted")
}

func TestHubSpotNewRecordOfATypeTypedIn(t *testing.T) {
	f := hubspotServer(t)
	f.answer("POST /_localaws/api/hubspot/objects", `{"id": "41000000002", "type": "p_trips", "properties": {}}`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "n", "j", "j", "enter") // past deals to "another type…"
	mustShow(t, m, "Object type")
	press(t, m, "enter")
	mustShow(t, m, "give the object type")
	press(t, m, "p_trips", "enter", "ctrl+s")
	onePost(t, f, "/_localaws/api/hubspot/objects", `{"type": "p_trips", "id": "", "properties": {}}`)
	mustShow(t, m, "created p_trips 41000000002")
}

func TestHubSpotEditSendsOnlyTheChanges(t *testing.T) {
	f := hubspotServer(t)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "e")
	mustShow(t, m, "Edit deals 41000000001", "amount=10", "dealname=TEB to PBI", "dealstage=")
	press(t, m, "ctrl+s")
	mustShow(t, m, "nothing changed")
	if n := len(f.sent("PATCH", "/_localaws/api/hubspot/objects/deals/41000000001")); n != 0 {
		t.Fatalf("%d PATCHes for no change", n)
	}

	// Drop the amount line and change the name.
	m.modal.(*form).area.SetValue("dealname=TEB to APF\ndealstage=\n")
	press(t, m, "ctrl+s")
	patches := f.sent("PATCH", "/_localaws/api/hubspot/objects/deals/41000000001")
	if len(patches) != 1 {
		t.Fatalf("%d PATCHes, want 1", len(patches))
	}
	jsonEqual(t, patches[0].body, `{"properties": {"dealname": "TEB to APF", "amount": ""}}`)
	mustShow(t, m, "updated deals 41000000001: set dealname; cleared amount")
}

func TestHubSpotPropertyChanges(t *testing.T) {
	before := map[string]string{"dealname": "A", "amount": "10", "notes": ""}
	cases := []struct {
		name, text, want string
	}{
		{"unchanged", "amount=10\ndealname=A", `{}`},
		{"a changed value", "amount=12\ndealname=A", `{"amount": "12"}`},
		{"an emptied value clears it", "amount=\ndealname=A", `{"amount": ""}`},
		{"a removed line clears it", "dealname=A", `{"amount": ""}`},
		{"a new property, and hints are skipped", "# stage: one of a | b\namount=10\ndealname=A\ndealstage=a", `{"dealstage": "a"}`},
		{"an empty hint line is no change", "amount=10\ndealname=A\ndealstage=", `{}`},
		{"a value keeps its = signs", "amount=10\ndealname=A=B", `{"dealname": "A=B"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			after, err := parseProperties(c.text)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(propertyChanges(before, after))
			jsonEqual(t, string(got), c.want)
		})
	}
	if _, err := parseProperties("dealname=A\nno equals sign"); err == nil || err.Error() != `line 2 is not name=value: "no equals sign"` {
		t.Fatalf("err = %v", err)
	}
}

func TestHubSpotArchiveAsksFirst(t *testing.T) {
	f := hubspotServer(t)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "x")
	mustShow(t, m, "Archive deals 41000000001? Its associations are removed too.")
	if n := len(f.sent("DELETE", "/_localaws/api/hubspot/objects/deals/41000000001")); n != 0 {
		t.Fatal("archived before the answer")
	}
	press(t, m, "y")
	if n := len(f.sent("DELETE", "/_localaws/api/hubspot/objects/deals/41000000001")); n != 1 {
		t.Fatalf("%d DELETEs, want 1", n)
	}
	mustShow(t, m, "archived deals 41000000001")
}

func TestHubSpotAssociateFindsTheRecordAndOffersTheTypes(t *testing.T) {
	f := hubspotServer(t)
	f.answer("POST /_localaws/api/hubspot/associations", hubspotLinksJSON)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "a")
	mustShow(t, m, "Associate deals 41000000001 with which type?")
	press(t, m, "enter") // companies
	mustShow(t, m, "Associate deals 41000000001 with a companies record", "Find")

	f.answer("GET /_localaws/api/hubspot/objects", `[{"id": "2", "type": "companies", "properties": {"name": "Jet Excellence"}},
	  {"id": "3", "type": "companies", "properties": {"name": "Jet Aviation"}}, {"id": "4", "type": "companies", "properties": {"name": "Jet Gone"}, "archived": true}]`)
	press(t, m, "Jet", "enter")
	searched := false
	for _, get := range f.sent("GET", "/_localaws/api/hubspot/objects") {
		searched = searched || get.query == "q=Jet&type=companies"
	}
	if !searched {
		t.Fatalf("no search for Jet among %+v", f.sent("GET", "/_localaws/api/hubspot/objects"))
	}
	mustShow(t, m, "Which companies? (2 found)", "2  Jet Excellence", "3  Jet Aviation")
	mustNotShow(t, m, "Jet Gone")

	press(t, m, "enter")
	mustShow(t, m, "Association type from deals to companies", "unlabelled (the pair's default type)", "5 Primary", "289 Operator  (any objects)", "another type id or label…")
	mustNotShow(t, m, "341")
	if view := m.View(); strings.Index(view, "5 Primary") > strings.Index(view, "289 Operator") {
		t.Fatal("a label configured without its pair comes before the pair's own")
	}
	press(t, m, "j", "enter")
	onePost(t, f, "/_localaws/api/hubspot/associations",
		`{"fromType": "deals", "fromId": "41000000001", "toType": "companies", "toId": "2", "types": ["5"]}`)
	mustShow(t, m, "associated deals 41000000001 → companies 2 (341 unlabelled / 342 · 5 Primary / 6)")
}

func TestHubSpotAssociateByAnExactIDWithTheDefaultType(t *testing.T) {
	f := hubspotServer(t)
	f.answer("POST /_localaws/api/hubspot/associations", hubspotLinksJSON)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "a", "j", "enter") // contacts
	f.answer("GET /_localaws/api/hubspot/objects", `[{"id": "90", "type": "contacts", "properties": {}}, {"id": "9", "type": "contacts", "properties": {"email": "a@b.test"}}]`)
	press(t, m, "9", "enter")
	mustShow(t, m, "Association type from deals to contacts")
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/hubspot/associations",
		`{"fromType": "deals", "fromId": "41000000001", "toType": "contacts", "toId": "9", "types": []}`)
}

func TestHubSpotAssociateFindingNothingSaysSo(t *testing.T) {
	f := hubspotServer(t)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "a", "enter")
	f.answer("GET /_localaws/api/hubspot/objects", `[]`)
	press(t, m, "nobody", "enter")
	mustShow(t, m, `no live companies record matches "nobody"`)
	noPost(t, f, "/_localaws/api/hubspot/associations")
}

func TestHubSpotUnassociateALabelOrTheWholeAssociation(t *testing.T) {
	f := hubspotServer(t)
	f.answer("POST /_localaws/api/hubspot/associations/remove", `[]`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "u")
	mustShow(t, m, "Unassociate deals 41000000001 from…", "companies 2  Jet Excellence")
	press(t, m, "enter")
	mustShow(t, m, "Remove what between deals 41000000001 and companies 2?", "the whole association", "type 5 Primary")
	press(t, m, "j", "enter")
	onePost(t, f, "/_localaws/api/hubspot/associations/remove",
		`{"fromType": "deals", "fromId": "41000000001", "toType": "companies", "toId": "2", "types": ["5"]}`)
	mustShow(t, m, "removed type 5 Primary between deals 41000000001 and companies 2")

	// The contact has only the unlabelled type: no second question.
	press(t, m, "u", "j", "enter")
	posts := f.sent("POST", "/_localaws/api/hubspot/associations/remove")
	if len(posts) != 2 {
		t.Fatalf("%d removals, want 2", len(posts))
	}
	jsonEqual(t, posts[1].body, `{"fromType": "deals", "fromId": "41000000001", "toType": "contacts", "toId": "9", "types": []}`)
}

func TestHubSpotFollowOpensTheAssociatedRecord(t *testing.T) {
	f := hubspotServer(t)
	f.answer("GET /_localaws/api/hubspot/objects/companies/2", `{"object": {"id": "2", "type": "companies", "properties": {"name": "Jet Excellence"}},
	  "links": [{"type": "deals", "id": "41000000001", "name": "TEB to PBI", "exists": true, "types": [{"typeId": 342, "default": true, "inverseTypeId": 341}]}]}`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "enter", "f")
	mustShow(t, m, "Follow which association of deals 41000000001?")
	press(t, m, "j", "enter")
	mustShow(t, m, "contacts 9 is not in the local HubSpot")

	press(t, m, "f", "enter")
	if m.detail == nil || m.detail.title != "companies  2" {
		t.Fatalf("detail = %+v", m.detail)
	}
	mustShow(t, m, "Jet Excellence", "→ deals 41000000001  TEB to PBI  342 unlabelled / 341")
	// The keys act on the record followed to.
	press(t, m, "x")
	mustShow(t, m, "Archive companies 2?")
}

const hubspotSyncJSON = `{"enabled": true, "connected": true, "changeLog": "stacksync_logging.change_history_7888b8ce", "pollIntervalMs": 500, "queuedToDatabase": 2,
  "tables": [
    {"table": "public.hs_deals", "kind": "object", "objectType": "deals", "direction": "both", "uuidColumn": "stacksync_record_id_hirjvh"},
    {"table": "public.hs_associations_flight_legs_guests", "kind": "association", "objectType": "p_legs/p_guests", "direction": "both", "problem": "no table public.hs_associations_flight_legs_guests"}],
  "failing": [{"direction": "toDatabase", "key": "deals/501", "error": "column \"leg_count\" is of type integer", "attempts": 3,
    "since": "2026-10-05T09:00:00Z", "nextRetry": "2026-10-05T09:00:08Z"}],
  "recent": [
    {"time": "2026-10-05T09:00:02Z", "direction": "toHubSpot", "table": "public.hs_deals", "action": "update", "object": "deals 502"},
    {"time": "2026-10-05T09:00:01Z", "direction": "toDatabase", "table": "public.hs_deals", "action": "insert", "object": "deals 503"}]}`

func TestHubSpotSyncViewShowsTablesFailuresAndBothDirections(t *testing.T) {
	f := hubspotServer(t)
	f.answer("GET /_localaws/api/hubspot/sync", hubspotSyncJSON)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "s")
	if m.detail == nil || m.detail.title != "HubSpot sync" {
		t.Fatalf("detail = %+v", m.detail)
	}
	if gets := f.sent("GET", "/_localaws/api/hubspot/sync"); len(gets) == 0 || gets[0].query != "limit=40" {
		t.Fatalf("GETs = %+v", gets)
	}
	mustShow(t, m, "connected", "Queued for the database", "✓ public.hs_deals", "✗ public.hs_associations_flight_legs_guests",
		"no table public.hs_associations_flight_legs_guests", "Failing (1)", "deals/501  3 attempt(s)", `column "leg_count" is of type integer`,
		"Last writes HubSpot → database", "insert       public.hs_deals", "deals 503",
		"Last writes database → HubSpot", "update       public.hs_deals", "deals 502")
	// The record keys do not act on the sync view; s closes it.
	press(t, m, "x")
	mustNotShow(t, m, "Archive")
	press(t, m, "s")
	if m.detail != nil {
		t.Fatal("s left the sync view open")
	}
}

func TestHubSpotSyncImportAndExportAskFirst(t *testing.T) {
	f := hubspotServer(t)
	f.answer("GET /_localaws/api/hubspot/sync", hubspotSyncJSON)
	f.answer("POST /_localaws/api/hubspot/sync/import", `{"imported": {"public.hs_deals": 3, "public.hs_companies": 1}}`)
	f.answer("POST /_localaws/api/hubspot/sync/export", `{"queued": 7}`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")

	press(t, m, "s", "I")
	mustShow(t, m, "Load every row with a HubSpot id from the mirror tables into the local HubSpot?")
	press(t, m, "n")
	noPost(t, f, "/_localaws/api/hubspot/sync/import")
	press(t, m, "I", "y")
	onePost(t, f, "/_localaws/api/hubspot/sync/import", `{}`)
	mustShow(t, m, "imported public.hs_companies 1, public.hs_deals 3")

	press(t, m, "esc", "E", "y") // from the list too
	onePost(t, f, "/_localaws/api/hubspot/sync/export", `{}`)
	mustShow(t, m, "7 object(s) and association(s) queued for the database")
}

func TestHubSpotSyncViewSaysWhyTheSyncIsOff(t *testing.T) {
	f := hubspotServer(t)
	f.answer("GET /_localaws/api/hubspot/sync", `{"enabled": false, "reason": "localaws.json has no hubspot.sync section", "tables": [], "failing": [], "recent": []}`)
	m := start(t, f)
	gotoTab(t, m, "HubSpot")
	press(t, m, "s")
	mustShow(t, m, "off: localaws.json has no hubspot.sync section", "Add a hubspot.sync section")
}

func TestAPaymentArrivesInFragment(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/fragment/payins", `{"id": "transaction_2", "external_id": "sandbox_inbound_wire_transfer_2", "unallocated_amount": "250000"}`)
	m := start(t, f)
	gotoTab(t, m, "Fragment")
	press(t, m, "p")
	mustShow(t, m, "A payment arrives")
	press(t, m, "shared_flyer_sweep_9", "tab", "backspace", "backspace", "backspace", "backspace", "backspace", "backspace", "backspace", "2500", "enter")
	onePost(t, f, "/_localaws/api/fragment/payins", `{"account": "shared_flyer_sweep_9", "amount": 250000, "method": "Wire"}`)
	mustShow(t, m, "recorded sandbox_inbound_wire_transfer_2")
}

func TestMoneyArrivesAtIncrease(t *testing.T) {
	f := newFakeServer(t)
	f.answer("POST /_localaws/api/increase/inbound", `{"transfer": {"id": "sandbox_inbound_wire_transfer_2"}}`)
	m := start(t, f)
	gotoTab(t, m, "Increase")
	press(t, m, "p")
	mustShow(t, m, "Money arrives at Increase")
	// The selected account row fills the form.
	press(t, m, "enter")
	onePost(t, f, "/_localaws/api/increase/inbound", `{"accountId": "sandbox_account_reserve", "amount": 100000, "method": "wire", "sender": "ACME HOLDINGS LLC"}`)
	mustShow(t, m, "money arrived at sandbox_account_reserve")
}
