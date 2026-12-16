package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/s3"
	"github.com/semper-aviation/localaws/internal/stacksync"
)

// newTestServer builds a server on a scratch data directory.
func newManifestServer(t *testing.T, local *config.Local, manifest *config.Manifest) *Server {
	t.Helper()
	logx.SetQuiet(true)
	if local.DataDir == "" {
		local.DataDir = t.TempDir()
	}
	if local.Port == 0 {
		local.Port = 4670
	}
	s, err := New(local, manifest, Options{NoPostgres: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.State.Close()
		s.Lambda.Shutdown()
	})
	return s
}

func serve(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:4566"
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	s.ServeHTTP(w, r)
	return w
}

func TestTheDashboardGetsEmptyListsNotNull(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox"})

	if got := strings.TrimSpace(serve(t, s, http.MethodGet, "/_localaws/api/invocations", "").Body.String()); got != "[]" {
		t.Errorf("invocations = %s, want []", got)
	}
	if got := strings.TrimSpace(serve(t, s, http.MethodGet, "/_localaws/api/invocations?function=nobody", "").Body.String()); got != "[]" {
		t.Errorf("a function with no runs = %s, want []", got)
	}
	var status map[string]json.RawMessage
	if err := json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/status", "").Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"functions", "rules", "buckets", "hooks"} {
		if got := string(status[key]); got != "[]" {
			t.Errorf("status.%s = %s, want []", key, got)
		}
	}
}

func TestFunctionOverridesResolveLikeOtherFunctionReferences(t *testing.T) {
	manifest := &config.Manifest{Environment: "sandbox", Functions: []config.Function{
		{Name: "payment-notifications-sandbox", Handler: "dist/payment.handler"},
		{Name: "stripe-webhook-sandbox", Handler: "dist/stripe.handler"},
	}}
	value := "whsec_localaws"

	t.Run("a name without the environment suffix", func(t *testing.T) {
		s := newManifestServer(t, &config.Local{FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications": {Disabled: true},
			"stripe-webhook":        {Env: map[string]*string{"STRIPE_WEBHOOK_SECRET": &value}},
		}}, manifest)
		if spec, _ := s.Lambda.Spec("payment-notifications-sandbox"); !spec.Disabled {
			t.Error("payment-notifications is not disabled")
		}
		if spec, _ := s.Lambda.Spec("stripe-webhook-sandbox"); !slices.Contains(spec.Env, "STRIPE_WEBHOOK_SECRET=whsec_localaws") {
			t.Error("stripe-webhook did not get its env override")
		}
	})

	t.Run("the full deployed name", func(t *testing.T) {
		s := newManifestServer(t, &config.Local{FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications-sandbox": {Disabled: true},
		}}, manifest)
		if spec, _ := s.Lambda.Spec("payment-notifications-sandbox"); !spec.Disabled {
			t.Error("payment-notifications-sandbox is not disabled")
		}
	})

	t.Run("a key that names no function is an error", func(t *testing.T) {
		_, err := New(&config.Local{DataDir: t.TempDir(), FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notification": {Disabled: true},
		}}, manifest, Options{NoPostgres: true})
		if err == nil || !strings.Contains(err.Error(), "functionOverrides.payment-notification names no function") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("two keys for one function are an error", func(t *testing.T) {
		_, err := New(&config.Local{DataDir: t.TempDir(), FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications":         {Disabled: true},
			"payment-notifications-sandbox": {},
		}}, manifest, Options{NoPostgres: true})
		if err == nil || !strings.Contains(err.Error(), "are the same function") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestResetEmptiesS3(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox", Buckets: []config.Bucket{{Name: "declared"}}})
	for _, bucket := range []string{"declared", "made-by-the-code"} {
		if err := s.S3.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		if _, err := s.S3.Put(bucket, s3.Meta{Key: "a/b.txt"}, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}

	if w := serve(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "s3"}`); w.Code != http.StatusOK {
		t.Fatalf("reset s3: %d %s", w.Code, w.Body)
	}
	buckets, _ := s.S3.Buckets()
	if !slices.Equal(buckets, []string{"declared"}) {
		t.Errorf("buckets after reset = %v, want the manifest's", buckets)
	}
	if keys, _ := s.S3.Keys("declared"); len(keys) != 0 {
		t.Errorf("declared still holds %v", keys)
	}

	if w := serve(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "bogus"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "have checkout, dineup, fragment, hooks, hubspot, increase, invocations, nylas, opensearch, outbox, persona, plaid, replay, s3, sqs, stacksync, stripe, traces") {
		t.Errorf("reset bogus: %d %s, want 400 naming every component", w.Code, w.Body)
	}
}

func TestComponentsListsWhatResetEmpties(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox"})
	// ResetOffline knows the components by this list; it must match what
	// a running server resets.
	if got := s.components(); !slices.Equal(got, Components) {
		t.Fatalf("components = %v, Components = %v", got, Components)
	}
}

func newHubSpotServer(t *testing.T) *Server {
	t.Helper()
	return newManifestServer(t, &config.Local{HubSpot: config.HubSpot{
		Properties: map[string]config.HubSpotProperty{
			"deals/dealstage": {Label: "Deal stage", Type: "enumeration", FieldType: "select", Options: []config.HubSpotOption{{Value: "quoted", Label: "Quoted"}, {Value: "booked", Label: "Booked"}}},
		},
		AssociationTypes:  map[string]config.HubSpotAssociationType{"p_legs/deals": {DefaultTypeID: 186, InverseDefaultTypeID: 185}},
		AssociationLabels: map[int]string{289: "Operator", 290: "Operator"},
	}}, &config.Manifest{Environment: "sandbox"})
}

// mustServe serves a request and fails unless it answers want.
func mustServe(t *testing.T, s *Server, method, path, body string, want int) string {
	t.Helper()
	w := serve(t, s, method, path, body)
	if w.Code != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
	}
	return w.Body.String()
}

// compactJSON re-encodes a JSON answer without indentation.
func compactJSON(t *testing.T, raw string, v any) string {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

func TestHubSpotSchemaOffersWhatFormsNeed(t *testing.T) {
	s := newHubSpotServer(t)
	var schema struct {
		Types      []string `json:"types"`
		Properties map[string][]struct {
			Name    string `json:"name"`
			Options []struct {
				Value string `json:"value"`
			} `json:"options"`
		} `json:"properties"`
		AssociationTypes []struct {
			TypeID   int    `json:"typeId"`
			FromType string `json:"fromType"`
			ToType   string `json:"toType"`
			Label    string `json:"label"`
			Default  bool   `json:"default"`
			Inverse  int    `json:"inverseTypeId"`
		} `json:"associationTypes"`
	}
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/hubspot/schema", "", http.StatusOK), &schema)
	for _, typ := range []string{"contacts", "companies", "deals", "p_legs"} {
		if !slices.Contains(schema.Types, typ) {
			t.Errorf("types %v lack %s", schema.Types, typ)
		}
	}
	if stage := schema.Properties["deals"]; len(stage) != 1 || stage[0].Name != "dealstage" || len(stage[0].Options) != 2 || stage[0].Options[1].Value != "booked" {
		t.Errorf("deal properties = %+v", stage)
	}
	var legToDeal, operator bool
	for _, a := range schema.AssociationTypes {
		legToDeal = legToDeal || (a.TypeID == 186 && a.FromType == "p_legs" && a.ToType == "deals" && a.Default && a.Inverse == 185)
		operator = operator || (a.TypeID == 289 && a.Label == "Operator" && a.FromType == "")
	}
	if !legToDeal || !operator {
		t.Errorf("association types = %+v", schema.AssociationTypes)
	}
}

func TestHubSpotObjectEdits(t *testing.T) {
	const objects = "/_localaws/api/hubspot/objects"

	t.Run("create takes an optional id and checks values", func(t *testing.T) {
		s := newHubSpotServer(t)
		var created hubspot.Object
		compactJSON(t, mustServe(t, s, http.MethodPost, objects, `{"type": "deal", "id": "123", "properties": {"dealname": "TEB to PBI", "dealstage": "quoted"}}`, http.StatusCreated), &created)
		if created.Type != "deals" || created.ID != "123" || created.Properties["dealname"] != "TEB to PBI" {
			t.Fatalf("created %+v", created)
		}
		if body := mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "id": "123"}`, http.StatusConflict); !strings.Contains(body, "deals 123 already exists") {
			t.Errorf("a taken id: %s", body)
		}
		if body := mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "properties": {"dealstage": "lost"}}`, http.StatusBadRequest); !strings.Contains(body, "lost was not one of the allowed options: [quoted, booked]") {
			t.Errorf("a bad option: %s", body)
		}
		if body := mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "id": "abc"}`, http.StatusBadRequest); !strings.Contains(body, "ids are numbers") {
			t.Errorf("a bad id: %s", body)
		}
		var next hubspot.Object
		compactJSON(t, mustServe(t, s, http.MethodPost, objects, `{"type": "contacts", "properties": {"email": "jane@example.test"}}`, http.StatusCreated), &next)
		if next.ID != "41000000001" {
			t.Errorf("an object created without an id got %s, want HubSpot's next, 41000000001", next.ID)
		}
		if body := mustServe(t, s, http.MethodPost, objects, `{"type": "contacts", "properties": {"email": "JANE@example.test"}}`, http.StatusConflict); !strings.Contains(body, "Contact already exists. Existing ID: 41000000001") {
			t.Errorf("a second contact with the email: %s", body)
		}
	})

	t.Run("list searches ids and property values", func(t *testing.T) {
		s := newHubSpotServer(t)
		mustServe(t, s, http.MethodPost, objects, `{"type": "contacts", "id": "7", "properties": {"firstname": "Jane", "email": "jane@example.test"}}`, http.StatusCreated)
		mustServe(t, s, http.MethodPost, objects, `{"type": "contacts", "id": "8", "properties": {"firstname": "Ann", "email": "ann@example.test"}}`, http.StatusCreated)
		for q, want := range map[string]string{"JANE": "7", "ann@": "8", "8": "8"} {
			var got []hubspot.Object
			compactJSON(t, mustServe(t, s, http.MethodGet, objects+"?type=contacts&q="+q, "", http.StatusOK), &got)
			if len(got) != 1 || got[0].ID != want {
				t.Errorf("q=%s found %+v, want %s", q, got, want)
			}
		}
		if body := mustServe(t, s, http.MethodGet, objects+"?type=contacts&q=nobody", "", http.StatusOK); strings.TrimSpace(body) != "[]" {
			t.Errorf("no match = %s, want []", body)
		}
	})

	t.Run("patch sets and clears properties and never makes an object up", func(t *testing.T) {
		s := newHubSpotServer(t)
		mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "id": "5", "properties": {"dealname": "A", "amount": "10"}}`, http.StatusCreated)
		var updated hubspot.Object
		compactJSON(t, mustServe(t, s, http.MethodPatch, objects+"/deals/5", `{"properties": {"dealname": "B", "amount": ""}}`, http.StatusOK), &updated)
		if updated.Properties["dealname"] != "B" || updated.Properties["amount"] != "" {
			t.Fatalf("updated %+v", updated.Properties)
		}
		if body := mustServe(t, s, http.MethodPatch, objects+"/deals/5", `{"properties": {"dealstage": "lost"}}`, http.StatusBadRequest); !strings.Contains(body, "not one of the allowed options") {
			t.Errorf("a bad option: %s", body)
		}
		mustServe(t, s, http.MethodPatch, objects+"/deals/6", `{"properties": {"dealname": "C"}}`, http.StatusNotFound)
		if _, _, ok := s.HubSpot.Get("deals", "6"); ok {
			t.Error("patching a missing deal created it")
		}
	})

	t.Run("delete archives a live object once", func(t *testing.T) {
		s := newHubSpotServer(t)
		mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "id": "5"}`, http.StatusCreated)
		var archived hubspot.Object
		compactJSON(t, mustServe(t, s, http.MethodDelete, objects+"/deals/5", "", http.StatusOK), &archived)
		if !archived.Archived {
			t.Fatalf("after delete %+v", archived)
		}
		mustServe(t, s, http.MethodDelete, objects+"/deals/5", "", http.StatusNotFound)
		mustServe(t, s, http.MethodPatch, objects+"/deals/5", `{"properties": {"dealname": "C"}}`, http.StatusNotFound)
	})

	t.Run("edits are saved like the code's API calls", func(t *testing.T) {
		s := newHubSpotServer(t)
		mustServe(t, s, http.MethodPost, objects, `{"type": "deals", "id": "5", "properties": {"dealname": "A"}}`, http.StatusCreated)
		s.State.Close() // flushes the hubspot component
		restored := hubspot.New(hubspot.Config{})
		raw, err := os.ReadFile(filepath.Join(s.Local.DataDir, "state", "hubspot.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := restored.Restore(raw); err != nil {
			t.Fatal(err)
		}
		if obj, _, ok := restored.Get("deals", "5"); !ok || obj.Properties["dealname"] != "A" {
			t.Fatalf("saved state has %+v", obj)
		}
	})
}

func TestHubSpotAssociationEdits(t *testing.T) {
	s := newHubSpotServer(t)
	for _, body := range []string{
		`{"type": "deals", "id": "1", "properties": {"dealname": "TEB to PBI"}}`,
		`{"type": "companies", "id": "2", "properties": {"name": "Jet Excellence"}}`,
		`{"type": "p_legs", "id": "3", "properties": {"leg_number": "1"}}`,
	} {
		mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/objects", body, http.StatusCreated)
	}
	post := func(path, body string, want int) string {
		t.Helper()
		return mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/associations"+path, body, want)
	}
	var links any

	// A label resolves for the pair; the unlabelled type comes with it.
	if got := compactJSON(t, post("", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2", "types": ["Primary"]}`, http.StatusOK), &links); got !=
		`[{"exists":true,"id":"2","name":"Jet Excellence","type":"companies","types":[{"category":"HUBSPOT_DEFINED","default":true,"inverseTypeId":342,"typeId":341},{"category":"HUBSPOT_DEFINED","inverseLabel":"Primary","inverseTypeId":6,"label":"Primary","typeId":5}]}]` {
		t.Fatalf("after associating by label: %s", got)
	}
	// Adding a type keeps the ones there; ids come as numbers too.
	post("", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2", "types": [289]}`, http.StatusOK)
	// Read from the company the types are the inverse ones.
	if got := compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/hubspot/objects/companies/2/associations", "", http.StatusOK), &links); got !=
		`[{"exists":true,"id":"1","name":"TEB to PBI","type":"deals","types":[{"category":"HUBSPOT_DEFINED","default":true,"inverseTypeId":341,"typeId":342},{"category":"HUBSPOT_DEFINED","inverseLabel":"Primary","inverseTypeId":5,"label":"Primary","typeId":6},{"category":"USER_DEFINED","label":"Operator","typeId":289}]}]` {
		t.Fatalf("from the company: %s", got)
	}
	// No types makes the pair's unlabelled association; the record view shows both.
	post("", `{"fromType": "p_legs", "fromId": "3", "toType": "deals", "toId": "1"}`, http.StatusOK)
	var record struct {
		Links []hubspot.Link `json:"links"`
	}
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/hubspot/objects/deals/1", "", http.StatusOK), &record)
	if len(record.Links) != 2 || record.Links[1].Type != "p_legs" || record.Links[1].Types[0].TypeID != 185 || record.Links[1].Types[0].InverseTypeID != 186 {
		t.Fatalf("the deal's links: %+v", record.Links)
	}

	for _, c := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"an id from another pair", `{"fromType": "deals", "fromId": "1", "toType": "p_legs", "toId": "3", "types": [186]}`, http.StatusBadRequest,
			"association type 186 links p_legs to deals, not deals to p_legs; read from deals it is 185"},
		{"a label two types share", `{"fromType": "p_legs", "fromId": "3", "toType": "companies", "toId": "2", "types": ["Operator"]}`, http.StatusBadRequest,
			`more than one association type is labelled "Operator" (289, 290); give its id`},
		{"an unknown label", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2", "types": ["Broker"]}`, http.StatusBadRequest,
			`no association type from deals to companies is labelled "Broker"`},
		{"a missing target", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "99"}`, http.StatusNotFound, "no live companies 99"},
	} {
		var e struct{ Error string }
		compactJSON(t, post("", c.body, c.status), &e)
		if !strings.Contains(e.Error, c.want) {
			t.Errorf("%s: %s", c.name, e.Error)
		}
	}

	// Removing a label keeps the association; removing it outright drops it.
	post("/remove", `{"fromType": "companies", "fromId": "2", "toType": "deals", "toId": "1", "types": ["Primary", "289"]}`, http.StatusOK)
	if got := compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/hubspot/objects/deals/1/associations", "", http.StatusOK), &links); !strings.Contains(got, `"typeId":341`) || strings.Contains(got, `"typeId":5`) || strings.Contains(got, `289`) {
		t.Fatalf("after removing the labels: %s", got)
	}
	if body := post("/remove", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2", "types": [5]}`, http.StatusNotFound); !strings.Contains(body, "have no association type 5") {
		t.Errorf("removing a label they lack: %s", body)
	}
	post("/remove", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2"}`, http.StatusOK)
	if body := post("/remove", `{"fromType": "deals", "fromId": "1", "toType": "companies", "toId": "2"}`, http.StatusNotFound); !strings.Contains(body, "deals 1 is not associated with companies 2") {
		t.Errorf("removing it twice: %s", body)
	}
}

func TestHubSpotEditsReachTheSyncAsOutsideChanges(t *testing.T) {
	s := newHubSpotServer(t)
	var (
		mu      sync.Mutex
		changes []string
	)
	s.HubSpot.Observe(func(c hubspot.Change) {
		mu.Lock()
		defer mu.Unlock()
		changes = append(changes, strings.TrimSpace(fmt.Sprintf("%s %s %s %s %s %v %q", c.Kind, c.ObjectType, c.ObjectID, c.ToType, c.ToID, c.Properties, c.Origin)))
	})
	// A sync over the deals, not running: what it would write is queued.
	syncer := stacksync.New(stacksync.Config{Objects: []stacksync.ObjectTable{{Table: "hs_deals", Type: "deals"}}}, s.HubSpot, stacksync.NewState())

	mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/objects", `{"type": "deals", "id": "5", "properties": {"dealname": "A"}}`, http.StatusCreated)
	mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/objects", `{"type": "p_legs", "id": "3"}`, http.StatusCreated)
	mustServe(t, s, http.MethodPatch, "/_localaws/api/hubspot/objects/deals/5", `{"properties": {"amount": "10"}}`, http.StatusOK)
	mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/associations", `{"fromType": "deals", "fromId": "5", "toType": "p_legs", "toId": "3"}`, http.StatusOK)
	mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/associations/remove", `{"fromType": "deals", "fromId": "5", "toType": "p_legs", "toId": "3"}`, http.StatusOK)
	mustServe(t, s, http.MethodDelete, "/_localaws/api/hubspot/objects/deals/5", "", http.StatusOK)

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		`object.created deals 5   [dealname] ""`,
		`object.created p_legs 3   [] ""`,
		`object.updated deals 5   [amount] ""`,
		`association.created deals 5 p_legs 3 [] ""`,
		`association.removed deals 5 p_legs 3 [] ""`,
		`object.archived deals 5   [] ""`,
	}
	if !slices.Equal(changes, want) {
		t.Fatalf("changes:\n%s\nwant:\n%s", strings.Join(changes, "\n"), strings.Join(want, "\n"))
	}
	// The deal's edits are one queued write (its row); the legs are not synced.
	if q := syncer.Status(0).Queued; q != 1 {
		t.Fatalf("queued to the database: %d, want 1", q)
	}
}

// syncSchemaSQL is a StackSync-managed hs_deals: the change log, and the
// trigger StackSync installs, as hubspot-sync-facts and the real schema
// have them.
const syncSchemaSQL = `
CREATE SCHEMA stacksync_logging;
CREATE TABLE stacksync_logging.change_history_7888b8ce (
    id uuid DEFAULT gen_random_uuid(),
    primary_key text NOT NULL,
    "timestamp" timestamp with time zone DEFAULT now(),
    schema_name text NOT NULL,
    table_name text NOT NULL,
    operation text,
    new_val json,
    is_processed boolean,
    CONSTRAINT pk_change_history_7888b8ce PRIMARY KEY (primary_key, table_name, schema_name)
);
CREATE TABLE public.hs_deals (
    id bigint,
    dealname character varying,
    dealstage character varying,
    amount numeric,
    closedate date,
    stacksync_record_id_hirjvh uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY
);
CREATE FUNCTION public.stacksync_logging_trigger_hs_deals() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    AS $$
BEGIN
    IF TG_OP = 'INSERT' OR TG_OP = 'UPDATE' THEN
        INSERT INTO stacksync_logging.change_history_7888b8ce (table_name, schema_name, operation, new_val, primary_key)
        VALUES (TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, json_strip_nulls(row_to_json(NEW)), NEW.stacksync_record_id_hirjvh)
        ON CONFLICT (primary_key, table_name, schema_name)
        DO UPDATE SET new_val = EXCLUDED.new_val, operation = EXCLUDED.operation, timestamp = now();
        RETURN NEW;
    ELSIF TG_OP = 'DELETE' THEN
        INSERT INTO stacksync_logging.change_history_7888b8ce (table_name, schema_name, operation, primary_key)
        VALUES (TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, OLD.stacksync_record_id_hirjvh)
        ON CONFLICT (primary_key, table_name, schema_name)
        DO UPDATE SET new_val = NULL, operation = EXCLUDED.operation, timestamp = now();
        RETURN OLD;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER hs_deals_stacksync AFTER INSERT OR DELETE OR UPDATE ON public.hs_deals FOR EACH ROW EXECUTE FUNCTION public.stacksync_logging_trigger_hs_deals();
`

// syncDatabase makes a database with syncSchemaSQL on the server
// LOCALAWS_TEST_POSTGRES_URL points at (a superuser), dropped afterwards.
func syncDatabase(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("LOCALAWS_TEST_POSTGRES_URL")
	if admin == "" {
		t.Skip("LOCALAWS_TEST_POSTGRES_URL is not set")
	}
	run := func(rawURL, sql string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, rawURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	name := fmt.Sprintf("localaws_server_sync_%d", os.Getpid())
	run(admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	run(admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { run(admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	run(u.String(), syncSchemaSQL)
	return u.String()
}

// TestDashboardHubSpotEditsReachTheMirrorTables runs the server's sync on a
// real Postgres: an edit through the internal API (the dashboard's, TUI's
// and CLI's) reaches hs_deals, and a write to hs_deals reaches the fake.
func TestDashboardHubSpotEditsReachTheMirrorTables(t *testing.T) {
	dbURL := syncDatabase(t)
	logx.SetQuiet(true)
	// The hosts config.Load allows by default: CI reaches Postgres as localhost.
	pg := config.Postgres{URL: dbURL, AllowedHosts: []string{"localhost", "127.0.0.1", "::1"}}
	local := &config.Local{DataDir: t.TempDir(), Port: 4670, Postgres: pg, HubSpot: config.HubSpot{
		Sync: &config.HubSpotSync{PollIntervalMs: 20, Objects: map[string]config.HubSpotSyncObject{"hs_deals": {Type: "deals"}}},
	}}
	s, err := New(local, &config.Manifest{Environment: "sandbox"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.State.Close(); s.Lambda.Shutdown() })
	if s.Sync == nil {
		t.Fatalf("the sync is off: %s", s.syncOff)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Sync.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	db, err := pgx.Connect(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	value := func(sql string) string {
		t.Helper()
		var v *string
		switch err := db.QueryRow(context.Background(), sql).Scan(&v); {
		case errors.Is(err, pgx.ErrNoRows):
			return "none"
		case err != nil:
			t.Fatalf("%s: %v", sql, err)
		case v == nil:
			return "NULL"
		}
		return *v
	}
	eventually := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				raw, _ := json.Marshal(s.Sync.Status(20))
				t.Fatalf("timed out waiting until %s; sync status %s", what, raw)
			}
		}
	}
	const row = `SELECT dealname || ' · ' || coalesce(amount::text, 'NULL') || ' · ' || coalesce(dealstage, 'NULL') FROM hs_deals WHERE id = 501`
	const logged = `SELECT count(*)::text FROM stacksync_logging.change_history_7888b8ce`
	eventually("the sync connects", func() bool { return s.Sync.Status(0).Connected })

	mustServe(t, s, http.MethodPost, "/_localaws/api/hubspot/objects", `{"type": "deals", "id": "501", "properties": {"dealname": "TEB to PBI", "amount": "42000"}}`, http.StatusCreated)
	eventually("the deal has a row", func() bool { return value(row) == "TEB to PBI · 42000 · NULL" })
	// The sync's own write is not logged back for HubSpot.
	eventually("the change log is empty", func() bool { return value(logged) == "0" })

	if _, err := db.Exec(context.Background(), `UPDATE hs_deals SET dealstage = 'closedwon' WHERE id = 501`); err != nil {
		t.Fatal(err)
	}
	eventually("the fake has the stage", func() bool {
		obj, ok := s.HubSpot.Lookup("deals", "501")
		return ok && obj.Properties["dealstage"] == "closedwon"
	})

	mustServe(t, s, http.MethodPatch, "/_localaws/api/hubspot/objects/deals/501", `{"properties": {"amount": ""}}`, http.StatusOK)
	eventually("the cleared amount is NULL", func() bool { return value(row) == "TEB to PBI · NULL · closedwon" })

	var st stacksync.Status
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/hubspot/sync?limit=20", "", http.StatusOK), &st)
	directions := map[string]bool{}
	for _, op := range st.Recent {
		directions[op.Direction] = true
	}
	if !st.Connected || len(st.Failing) != 0 || !directions["toDatabase"] || !directions["toHubSpot"] {
		t.Fatalf("status %+v", st)
	}

	mustServe(t, s, http.MethodDelete, "/_localaws/api/hubspot/objects/deals/501", "", http.StatusOK)
	eventually("the archived deal's row is gone", func() bool { return value(row) == "none" })
}

// TestTheDashboardDrawsEveryTab checks the script's tab list against its
// render map and the functions they name, and that node can parse it.
func TestTheDashboardDrawsEveryTab(t *testing.T) {
	page := string(dashboardHTML)
	script := page[strings.Index(page, "<script>")+len("<script>") : strings.LastIndex(page, "</script>")]
	tabsDecl := regexp.MustCompile(`const TABS = \[([^\]]*)\]`).FindStringSubmatch(script)
	renderDecl := regexp.MustCompile(`const render = \{([^}]*)\}\[tab\]`).FindStringSubmatch(script)
	if tabsDecl == nil || renderDecl == nil {
		t.Fatal("no TABS or render map in the dashboard's script")
	}
	var tabs []string
	for _, m := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(tabsDecl[1], -1) {
		tabs = append(tabs, m[1])
	}
	render := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+): (\w+)`).FindAllStringSubmatch(renderDecl[1], -1) {
		render[m[1]] = m[2]
	}
	if len(tabs) != len(render) {
		t.Errorf("TABS %v, render map %v", tabs, render)
	}
	for _, tab := range tabs {
		fn, ok := render[tab]
		if !ok {
			t.Errorf("tab %s has no render function", tab)
			continue
		}
		if !regexp.MustCompile(`(?m)^(async )?function ` + fn + `\(`).MatchString(script) {
			t.Errorf("tab %s renders with %s, which the script does not define", tab, fn)
		}
	}
	for _, want := range []string{"Inbox", "HubSpot", "Events", "Scenarios"} {
		if !slices.Contains(tabs, want) {
			t.Errorf("TABS %v lacks %s", tabs, want)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	file := filepath.Join(t.TempDir(), "dashboard.js")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, "--check", file).CombinedOutput(); err != nil {
		t.Fatalf("node --check: %v\n%s", err, out)
	}
}

func TestTheHubSpotSyncStatusSaysWhyItIsOff(t *testing.T) {
	cases := []struct {
		name  string
		local *config.Local
		want  string
	}{
		{"not configured", &config.Local{}, "localaws.json has no hubspot.sync section"},
		{"without the postgres bridge", &config.Local{HubSpot: config.HubSpot{Sync: &config.HubSpotSync{Objects: map[string]config.HubSpotSyncObject{"hs_deals": {Type: "deals"}}}}}, "the postgres bridge is off, and the sync uses its database"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newManifestServer(t, c.local, &config.Manifest{Environment: "sandbox"})
			var st struct {
				Enabled bool            `json:"enabled"`
				Reason  string          `json:"reason"`
				Tables  json.RawMessage `json:"tables"`
			}
			if err := json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/hubspot/sync", "").Body.Bytes(), &st); err != nil {
				t.Fatal(err)
			}
			if st.Enabled || st.Reason != c.want || string(st.Tables) != "[]" {
				t.Errorf("status = %+v, want off because %q", st, c.want)
			}
			if w := serve(t, s, http.MethodPost, "/_localaws/api/hubspot/sync/import", "{}"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), c.want) {
				t.Errorf("import: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestEventsAPI(t *testing.T) {
	// Plaid's receiver is an API route: a local server stands in for it.
	var received []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.URL.Path+" "+r.Header.Get("Plaid-Verification"))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(api.Close)
	s := newManifestServer(t, &config.Local{Webhooks: map[string]config.WebhookTarget{"plaid": {URL: api.URL + "/api/v1/plaid/webhooks/status"}}}, &config.Manifest{Environment: "sandbox"})

	t.Run("lists each configured provider with its actions and target", func(t *testing.T) {
		w := serve(t, s, http.MethodGet, "/_localaws/api/events", "")
		var catalog []struct {
			Provider string `json:"provider"`
			Target   string `json:"target"`
			Actions  []struct {
				Name string `json:"name"`
			} `json:"actions"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if len(catalog) != 1 || catalog[0].Provider != "plaid" || catalog[0].Target != api.URL+"/api/v1/plaid/webhooks/status" || catalog[0].Actions[0].Name != "transfer" {
			t.Fatalf("catalog %s", w.Body)
		}
	})

	t.Run("runs an action and answers what was sent and the receiver's answer", func(t *testing.T) {
		w := serve(t, s, http.MethodPost, "/_localaws/api/events/send", `{"provider":"plaid","action":"transfer","fields":{"transferId":"tr_1","eventType":"pending"}}`)
		var res struct {
			Summary string `json:"summary"`
			Results []struct {
				Status   int    `json:"status"`
				Response string `json:"response"`
				Event    string `json:"event"`
			} `json:"results"`
			Object struct {
				EventID   int    `json:"event_id"`
				EventType string `json:"event_type"`
			} `json:"object"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if len(res.Results) != 1 || res.Results[0].Status != 200 || res.Results[0].Event != "TRANSFER_EVENTS_UPDATE" || res.Object.EventID != 1 || res.Object.EventType != "pending" {
			t.Fatalf("result %s", w.Body)
		}
		if len(received) != 1 || !strings.HasPrefix(received[0], "/api/v1/plaid/webhooks/status ey") {
			t.Fatalf("received %v", received)
		}
	})

	t.Run("serves the queued event to the code through the Plaid fake", func(t *testing.T) {
		w := serve(t, s, http.MethodPost, "/_plaid/transfer/event/sync", `{"client_id":"c","secret":"s","after_id":0}`)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"transfer_id": "tr_1"`) && !strings.Contains(w.Body.String(), `"transfer_id":"tr_1"`) {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})

	refusals := []struct{ name, body, want string }{
		{"a provider localaws.json does not configure", `{"provider":"stripe","action":"refund"}`, "configures no webhooks.stripe"},
		{"an action the provider does not have", `{"provider":"plaid","action":"refund"}`, `plaid has no action \"refund\"`},
		{"a body that is not JSON", `{"provider":`, "unexpected end of JSON input"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			w := serve(t, s, http.MethodPost, "/_localaws/api/events/send", c.body)
			if w.Code != 400 || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("%d %s, want %q", w.Code, w.Body, c.want)
			}
		})
	}

	t.Run("the Persona fake is served under /_persona", func(t *testing.T) {
		w := serve(t, s, http.MethodGet, "/_persona/inquiries/inq_missing", "")
		if w.Code != 401 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

func TestExportedTracesReachTheTracesTab(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox"})
	body, err := os.ReadFile("../traces/testdata/export.pb.gz")
	if err != nil {
		t.Fatal(err)
	}
	// What the intercept preload sends for https://<host>.betterstackdata.com/v1/traces.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/_traces/v1/traces", bytes.NewReader(body))
	r.Host = "127.0.0.1:4566"
	r.Header.Set("Content-Type", "application/x-protobuf")
	r.Header.Set("Content-Encoding", "gzip")
	r.Header.Set("Authorization", "Bearer localaws_traces")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("export: %d %s", w.Code, w.Body)
	}
	var o struct {
		Kept   int
		Traces []struct{ TraceID, Name string }
	}
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/traces", "", http.StatusOK), &o)
	if o.Kept != 1 || len(o.Traces) != 1 || o.Traces[0].Name != "GET /api/v1/users/me" {
		t.Fatalf("traces: %+v", o)
	}
	var text struct{ Text string }
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/traces/"+o.Traces[0].TraceID+"?format=text", "", http.StatusOK), &text)
	for _, want := range []string{"GET /api/v1/users/me", "  pg.query:SELECT goodwin", "ERROR: Service Unavailable", "db.query.text", "service.name=goodwin-api"} {
		if !strings.Contains(text.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, text.Text)
		}
	}
	mustServe(t, s, http.MethodGet, "/_localaws/api/traces/00000000000000000000000000000001", "", http.StatusNotFound)
	mustServe(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "traces"}`, http.StatusOK)
	compactJSON(t, mustServe(t, s, http.MethodGet, "/_localaws/api/traces", "", http.StatusOK), &o)
	if o.Kept != 0 {
		t.Fatalf("after reset: %+v", o)
	}
}
