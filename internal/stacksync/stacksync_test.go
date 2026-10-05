package stacksync

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/logx"
)

func TestToColumn(t *testing.T) {
	null := "NULL"
	cases := []struct {
		name  string
		kind  kind
		in    string
		want  string // NULL for nil
		error bool
	}{
		{"text keeps an empty string", kindText, "", "", false},
		{"text keeps spaces", kindText, " a ", " a ", false},
		{"an empty number is NULL", kindNumber, "", null, false},
		{"a number", kindNumber, "42000.50", "42000.50", false},
		{"not a number", kindNumber, "lots", "", true},
		{"an integer", kindInteger, "3", "3", false},
		{"an integer written as a float", kindInteger, "3.0", "3", false},
		{"a fraction is not an integer", kindInteger, "2.5", "", true},
		{"a bigint beyond float precision", kindInteger, "41000000000000001", "41000000000000001", false},
		{"an empty date is NULL", kindDate, "", null, false},
		{"a date", kindDate, "2024-06-13", "2024-06-13", false},
		{"a date as midnight epoch milliseconds", kindDate, "1718236800000", "2024-06-13", false},
		{"a datetime's UTC date", kindDate, "2024-06-13T23:30:00-04:00", "2024-06-14", false},
		{"not a date", kindDate, "soon", "", true},
		{"a timestamp in epoch milliseconds", kindTimestamp, "1718289000000", "2024-06-13T14:30:00Z", false},
		{"an ISO timestamp", kindTimestamp, "2024-06-13T14:30:00.000Z", "2024-06-13T14:30:00Z", false},
		{"a timestamp with no zone is UTC", kindTimestamp, "2024-06-13T14:30:00", "2024-06-13T14:30:00Z", false},
		{"an empty timestamp is NULL", kindTimestamp, "", null, false},
		{"a boolean", kindBool, "TRUE", "true", false},
		{"not a boolean", kindBool, "yes", "", true},
		{"JSON", kindJSON, `{"a":1}`, `{"a":1}`, false},
		{"a string in a JSON column", kindJSON, "plain", `"plain"`, false},
		{"an empty uuid is NULL", kindOther, "", null, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := toColumn(c.kind, c.in)
			if c.error {
				if err == nil {
					t.Fatalf("toColumn(%q) = %v, want an error", c.in, deref(got))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if deref(got) != c.want {
				t.Errorf("toColumn(%q) = %s, want %s", c.in, deref(got), c.want)
			}
		})
	}
}

func deref(s *string) string {
	if s == nil {
		return "NULL"
	}
	return *s
}

func TestToProperty(t *testing.T) {
	row, err := decodeRow(`{"amount": 42000.50, "pax": 3, "closedate": "2024-06-13", "verified": true, "meta": {"a": 1}, "big": 41000000000000001}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"amount": "42000.50", "pax": "3", "closedate": "2024-06-13", "verified": "true", "meta": `{"a":1}`, "big": "41000000000000001", "missing": ""}
	for col, w := range want {
		if got := toProperty(row[col]); got != w {
			t.Errorf("%s = %q, want %q", col, got, w)
		}
	}
}

// The tests below run the sync against a real Postgres: each gets its own
// database on the server LOCALAWS_TEST_POSTGRES_URL points at (a
// superuser), e.g. postgres://postgres:localaws@127.0.0.1:5441/postgres
// for `docker run -p 127.0.0.1:5441:5432 -e POSTGRES_PASSWORD=localaws postgres:16`.

// schemaSQL is a miniature of a StackSync-managed database: its change log
// and trigger function as StackSync installs them, and mirror tables shaped
// like the real ones (a uuid key with a default, no key on id, a column
// filled by a default).
const schemaSQL = `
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

CREATE FUNCTION public.hs_companies_external_id_generate() RETURNS character varying
    LANGUAGE plpgsql
    AS $$
DECLARE
  new_id VARCHAR(6);
BEGIN
  LOOP
    new_id := lpad(floor(random() * 1000000)::text, 6, '0');
    IF NOT EXISTS (SELECT 1 FROM hs_companies WHERE external_id = new_id) THEN
      RETURN new_id;
    END IF;
  END LOOP;
END;
$$;

CREATE TABLE public.hs_companies (
    id bigint,
    type character varying,
    domain character varying,
    name character varying,
    annual_revenue numeric,
    stacksync_record_id_pdq1hn uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
    external_id character varying(6) DEFAULT public.hs_companies_external_id_generate() NOT NULL,
    verified_broker character varying DEFAULT 'false'::character varying
);
CREATE TABLE public.hs_deals (
    id bigint,
    dealname character varying,
    dealstage character varying,
    amount numeric,
    closedate date,
    departure_time timestamp without time zone,
    confirmed_at timestamp with time zone,
    metadata json,
    internal_note text,
    stacksync_record_id_hirjvh uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY
);
CREATE TABLE public.hs_flight_legs (
    id bigint,
    leg_number numeric,
    departure_date date,
    pax integer,
    stop_icao text,
    stop_duration numeric(5,2),
    operator_trip_id character varying,
    stacksync_record_id_yigqmq uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY
);
CREATE TABLE public.hs_associations_deal_flight_legs (
    deal_id bigint,
    flight_legs_id bigint,
    association_type_id bigint,
    association_label character varying,
    stacksync_record_id_n3gumx uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY
);
CREATE TABLE public.hs_associations_company_flight_legs (
    company_id bigint,
    flight_legs_id bigint,
    association_type_id bigint,
    association_label character varying,
    stacksync_record_id_e9de2a uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY
);
`

// triggerSQL is StackSync's trigger function for one table, as the real
// schema has it, and the row and TRUNCATE triggers that call it.
func triggerSQL(table, uuidCol string) string {
	fn := "stacksync_logging_trigger_" + table
	return fmt.Sprintf(`
CREATE FUNCTION public.%[1]s() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    AS $$
            BEGIN
                IF TG_OP = 'INSERT'
                THEN
                    INSERT INTO "stacksync_logging"."change_history_7888b8ce" (
                        table_name, schema_name, operation, new_val, primary_key
                    ) VALUES (
                        TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, json_strip_nulls(row_to_json(NEW)), NEW."%[3]s"
                    )
                    ON CONFLICT (primary_key, table_name, schema_name)
                    DO UPDATE SET
                        new_val = EXCLUDED.new_val,
                        operation = EXCLUDED.operation,
                        timestamp = now()
                    ;
                RETURN NEW;
                ELSIF  TG_OP = 'UPDATE'
                THEN
                    INSERT INTO "stacksync_logging"."change_history_7888b8ce" (
                        table_name, schema_name, operation, new_val, primary_key
                    ) VALUES (
                        TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, json_strip_nulls(row_to_json(NEW)), NEW."%[3]s"
                    )
                    ON CONFLICT (primary_key, table_name, schema_name)
                    DO UPDATE SET
                        new_val = EXCLUDED.new_val,
                        operation = EXCLUDED.operation,
                        timestamp = now()
                    ;
                RETURN NEW;
                ELSIF TG_OP = 'DELETE'
                THEN
                    INSERT INTO "stacksync_logging"."change_history_7888b8ce" (
                            table_name, schema_name, operation, primary_key
                    ) VALUES (
                        TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, OLD."%[3]s"
                    )
                    ON CONFLICT (primary_key, table_name, schema_name)
                    DO UPDATE SET
                        new_val = NULL,
                        operation = EXCLUDED.operation,
                        timestamp = now()
                    ;
                RETURN OLD;
                ELSIF TG_OP = 'TRUNCATE'
                THEN
                    INSERT INTO "stacksync_logging"."change_history_7888b8ce" (
                        table_name, schema_name, operation, primary_key
                    ) VALUES (
                        TG_RELNAME, TG_TABLE_SCHEMA, TG_OP, '__TRUNCATE_OP__'
                    )
                    ON CONFLICT (primary_key, table_name, schema_name)
                    DO UPDATE SET
                        operation = EXCLUDED.operation,
                        timestamp = now()
                    ;
                RETURN NULL;
                END IF;
            END;
            $$;
CREATE TRIGGER %[2]s_stacksync AFTER INSERT OR DELETE OR UPDATE ON public.%[2]s FOR EACH ROW EXECUTE FUNCTION public.%[1]s();
CREATE TRIGGER truncated_%[2]s_stacksync AFTER TRUNCATE ON public.%[2]s FOR EACH STATEMENT EXECUTE FUNCTION public.%[1]s();
`, fn, table, uuidCol)
}

var mirrorTables = map[string]string{
	"hs_companies":                        "stacksync_record_id_pdq1hn",
	"hs_deals":                            "stacksync_record_id_hirjvh",
	"hs_flight_legs":                      "stacksync_record_id_yigqmq",
	"hs_associations_deal_flight_legs":    "stacksync_record_id_n3gumx",
	"hs_associations_company_flight_legs": "stacksync_record_id_e9de2a",
}

const (
	legs     = "p51409086_flight_legs"
	logTable = "stacksync_logging.change_history_7888b8ce"
)

// crmConfig gives flight legs and companies HubSpot's per-direction ids: a
// leg's operator company is 253, the company's leg 254.
var crmConfig = hubspot.Config{
	Properties: map[string]hubspot.Property{
		"deals/dealstage": {Label: "Deal Stage", Type: "enumeration", Options: []hubspot.Option{{Value: "closedwon"}, {Value: "quoted"}}},
	},
	AssociationTypes: map[string]hubspot.PairTypes{
		legs + "/deals":     {DefaultTypeID: 186, InverseDefaultTypeID: 185},
		legs + "/companies": {DefaultTypeID: 251, InverseDefaultTypeID: 252, Labels: []hubspot.LabelType{{TypeID: 253, InverseTypeID: 254, Label: "Operator"}}},
	},
}

func syncConfig(url string) Config {
	return Config{
		URL:          url,
		PollInterval: 20 * time.Millisecond,
		Objects: []ObjectTable{
			{Table: "hs_companies", Type: "company"},
			{Table: "hs_deals", Type: "deals", Skip: []string{"internal_note"}},
			{Table: "public.hs_flight_legs", Type: legs, Properties: map[string]string{"operator_trip_id": "operator_trip_number"}},
		},
		Associations: []AssociationTable{
			{Table: "hs_associations_deal_flight_legs", From: "deal", To: legs, FromColumn: "deal_id", ToColumn: "flight_legs_id"},
			{Table: "hs_associations_company_flight_legs", From: "companies", To: legs, FromColumn: "company_id", ToColumn: "flight_legs_id"},
			// Used by the code but missing from the local schema.
			{Table: "hs_associations_flight_legs_guests", From: legs, To: "p51409086_guests", FromColumn: "flight_legs_id", ToColumn: "guests_id"},
		},
	}
}

type harness struct {
	t     *testing.T
	cfg   *Config // nil: syncConfig
	url   string
	db    *pgx.Conn
	api   *hubspot.API
	state *State
	sync  *Syncer
	stop  func()
}

func adminURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("LOCALAWS_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("LOCALAWS_TEST_POSTGRES_URL is not set")
	}
	return raw
}

var dbCounter struct {
	sync.Mutex
	n int
}

// newDatabase makes a database with the miniature schema, dropped when the
// test ends.
func newDatabase(t *testing.T) string {
	t.Helper()
	admin := adminURL(t)
	dbCounter.Lock()
	dbCounter.n++
	name := fmt.Sprintf("localaws_stacksync_%d_%d", os.Getpid(), dbCounter.n)
	dbCounter.Unlock()
	exec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(t, admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	schema := schemaSQL
	for table, uuidCol := range mirrorTables {
		schema += triggerSQL(table, uuidCol)
	}
	exec(t, u.String(), schema)
	return u.String()
}

func exec(t *testing.T, rawURL, sql string) {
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

// newHarness starts a sync on a new database and a new CRM.
func newHarness(t *testing.T) *harness {
	t.Helper()
	logx.SetQuiet(true)
	h := &harness{t: t, url: newDatabase(t), api: hubspot.New(crmConfig), state: NewState()}
	h.connect()
	h.start()
	return h
}

func (h *harness) connect() {
	conn, err := pgx.Connect(context.Background(), h.url)
	if err != nil {
		h.t.Fatal(err)
	}
	h.db = conn
	h.t.Cleanup(func() { conn.Close(context.Background()) })
}

// start runs a syncer over h's CRM and state until stop.
func (h *harness) start() {
	cfg := syncConfig(h.url)
	if h.cfg != nil {
		cfg = *h.cfg
	}
	h.sync = New(cfg, h.api, h.state)
	h.run()
}

// run runs h.sync until stop.
func (h *harness) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.sync.Run(ctx)
	}()
	var once sync.Once
	h.stop = func() { once.Do(func() { cancel(); <-done }) }
	h.t.Cleanup(h.stop)
	h.eventually("the sync connects", func() bool { return h.sync.Status(0).Connected })
}

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatalf("%s: %v", sql, err)
	}
}

// value is the first column of the query's one row as text ("NULL" for
// NULL, "none" for no row).
func (h *harness) value(sql string, args ...any) string {
	h.t.Helper()
	var v *string
	err := h.db.QueryRow(context.Background(), sql, args...).Scan(&v)
	if err == pgx.ErrNoRows {
		return "none"
	}
	if err != nil {
		h.t.Fatalf("%s: %v", sql, err)
	}
	return deref(v)
}

func (h *harness) logged() string {
	return h.value(`SELECT coalesce(string_agg(table_name || ' ' || operation, ', ' ORDER BY table_name), '') FROM ` + logTable)
}

func (h *harness) eventually(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			st := h.sync.Status(20)
			raw, _ := json.MarshalIndent(st, "", "  ")
			h.t.Fatalf("timed out waiting until %s; change log: [%s]; sync status: %s", what, h.logged(), raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settled waits for the sync to finish what it has: nothing queued for
// the database and nothing left in the change log.
func (h *harness) settled() {
	h.t.Helper()
	h.eventually("the sync has settled", func() bool {
		return h.state.queued() == 0 && h.value(`SELECT count(*)::text FROM `+logTable) == "0"
	})
	time.Sleep(60 * time.Millisecond) // a few more polls, for anything that would echo
}

func (h *harness) call(method, path, body string) int {
	h.t.Helper()
	req := httptest.NewRequest(method, "/_hubspot"+path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.api.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		h.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec.Code
}

func (h *harness) object(typ, id string) hubspot.Object {
	h.t.Helper()
	obj, ok := h.api.Lookup(typ, id)
	if !ok {
		h.t.Fatalf("HubSpot has no %s %s", typ, id)
	}
	return obj
}

func TestHubSpotToDatabase(t *testing.T) {
	h := newHarness(t)
	put := func(typ, id string, props map[string]any) {
		if _, err := h.api.As("test").Put(typ, id, props); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a new object is inserted with its values converted to the columns", func(t *testing.T) {
		put("deals", "1001", map[string]any{
			"dealname": "Teterboro to Palm Beach", "amount": "", "closedate": "1718236800000",
			"departure_time": "2024-06-13T14:30:00.000Z", "confirmed_at": "1718289000000", "metadata": `{"seats":8}`,
			"hs_priority": "high", // no column: not mirrored
		})
		h.eventually("the deal's row exists", func() bool { return h.value(`SELECT count(*)::text FROM hs_deals WHERE id = 1001`) == "1" })
		got := h.value(`SELECT concat_ws(' | ', dealname, coalesce(amount::text, 'NULL'), closedate, departure_time, confirmed_at AT TIME ZONE 'UTC', metadata::text) FROM hs_deals WHERE id = 1001`)
		if want := `Teterboro to Palm Beach | NULL | 2024-06-13 | 2024-06-13 14:30:00 | 2024-06-13 14:30:00 | {"seats":8}`; got != want {
			t.Errorf("row = %s, want %s", got, want)
		}
	})

	t.Run("the defaults fill the columns HubSpot has no value for", func(t *testing.T) {
		put("companies", "2001", map[string]any{"name": "Jet Excellence", "domain": "jetexcellence.com"})
		h.eventually("the company's row exists", func() bool { return h.value(`SELECT count(*)::text FROM hs_companies WHERE id = 2001`) == "1" })
		if got := h.value(`SELECT verified_broker || ' ' || length(external_id) FROM hs_companies WHERE id = 2001`); got != "false 6" {
			t.Errorf("verified_broker, length(external_id) = %s, want the defaults", got)
		}
	})

	t.Run("the sync's own writes are not sent back", func(t *testing.T) {
		before := h.object("deals", "1001")
		h.settled()
		after := h.object("deals", "1001")
		if !after.UpdatedAt.Equal(before.UpdatedAt) || after.Properties["closedate"] != "1718236800000" {
			t.Errorf("the deal was written back to HubSpot: %+v", after)
		}
		if got := h.value(`SELECT count(*)::text FROM hs_deals`); got != "1" {
			t.Errorf("hs_deals has %s rows, want 1", got)
		}
	})

	t.Run("an update writes only the properties it set", func(t *testing.T) {
		// internal_note is skipped: HubSpot never has it, so it must survive.
		h.exec(`UPDATE hs_deals SET internal_note = 'keep me' WHERE id = 1001`)
		h.settled()
		h.call("PATCH", "/crm/v3/objects/deals/1001", `{"properties":{"dealname":"Teterboro to West Palm"}}`)
		h.eventually("the name changes", func() bool {
			return h.value(`SELECT dealname FROM hs_deals WHERE id = 1001`) == "Teterboro to West Palm"
		})
		if got := h.value(`SELECT concat_ws(' | ', internal_note, closedate, metadata::text) FROM hs_deals WHERE id = 1001`); got != `keep me | 2024-06-13 | {"seats":8}` {
			t.Errorf("other columns = %s, want them untouched", got)
		}
		h.settled()
	})

	t.Run("clearing a number makes it NULL", func(t *testing.T) {
		put("deals", "1001", map[string]any{"amount": "42000.50"})
		h.eventually("the amount is set", func() bool { return h.value(`SELECT amount::text FROM hs_deals WHERE id = 1001`) == "42000.50" })
		put("deals", "1001", map[string]any{"amount": ""})
		h.eventually("the amount is NULL", func() bool { return h.value(`SELECT amount::text FROM hs_deals WHERE id = 1001`) == "NULL" })
	})

	t.Run("archiving an object deletes its row", func(t *testing.T) {
		h.call("DELETE", "/crm/v3/objects/deals/1001", "")
		h.eventually("the row is gone", func() bool { return h.value(`SELECT count(*)::text FROM hs_deals`) == "0" })
		h.settled()
		if obj := h.object("deals", "1001"); !obj.Archived {
			t.Errorf("the deal came back: %+v", obj)
		}
	})

	t.Run("a value the column cannot take is retried and reported", func(t *testing.T) {
		put(legs, "3002", map[string]any{"pax": "two"})
		h.eventually("the failure is reported", func() bool {
			for _, f := range h.sync.Status(0).Failing {
				if f.Direction == "toDatabase" && strings.Contains(f.Key, "3002") && strings.Contains(f.Error, `property pax (column pax, integer): "two" is not a whole number`) {
					return true
				}
			}
			return false
		})
		if got := h.value(`SELECT count(*)::text FROM hs_flight_legs WHERE id = 3002`); got != "0" {
			t.Fatalf("rows = %s, want none yet", got)
		}
		put(legs, "3002", map[string]any{"pax": "2"})
		h.eventually("the row is written once the value is fixed", func() bool {
			return h.value(`SELECT pax::text FROM hs_flight_legs WHERE id = 3002`) == "2"
		})
		if failing := h.sync.Status(0).Failing; len(failing) != 0 {
			t.Errorf("still failing: %+v", failing)
		}
	})
}

func TestDatabaseToHubSpot(t *testing.T) {
	h := newHarness(t)
	var companyID string

	t.Run("a row inserted with no id is created in HubSpot and given its id", func(t *testing.T) {
		h.exec(`INSERT INTO hs_companies (type, domain, name, verified_broker) VALUES ('Broker', 'skyline.example', 'Skyline Charter', 'true')`)
		h.eventually("the id is written back", func() bool {
			companyID = h.value(`SELECT id::text FROM hs_companies WHERE domain = 'skyline.example'`)
			return companyID != "NULL"
		})
		obj := h.object("companies", companyID)
		external := h.value(`SELECT external_id FROM hs_companies WHERE id = $1::bigint`, companyID)
		want := map[string]string{"type": "Broker", "domain": "skyline.example", "name": "Skyline Charter", "verified_broker": "true", "external_id": external}
		for k, v := range want {
			if obj.Properties[k] != v {
				t.Errorf("%s = %q, want %q", k, obj.Properties[k], v)
			}
		}
		for _, k := range []string{"id", "stacksync_record_id_pdq1hn", "annual_revenue"} {
			if _, ok := obj.Properties[k]; ok {
				t.Errorf("HubSpot got property %s", k)
			}
		}
		h.settled()
		if n := len(h.api.AllObjects("companies")); n != 1 {
			t.Errorf("%d companies, want 1", n)
		}
	})

	t.Run("an update is applied, and a NULL clears the property", func(t *testing.T) {
		h.exec(`UPDATE hs_companies SET verified_broker = 'false', type = NULL, annual_revenue = 1250000.00 WHERE id = $1::bigint`, companyID)
		h.eventually("HubSpot has the update", func() bool { return h.object("companies", companyID).Properties["verified_broker"] == "false" })
		obj := h.object("companies", companyID)
		if obj.Properties["type"] != "" || obj.Properties["annual_revenue"] != "1250000.00" {
			t.Errorf("type = %q, annual_revenue = %q", obj.Properties["type"], obj.Properties["annual_revenue"])
		}
		h.settled()
		if got := h.value(`SELECT coalesce(type, 'NULL') FROM hs_companies WHERE id = $1::bigint`, companyID); got != "NULL" {
			t.Errorf("type came back as %q", got)
		}
	})

	t.Run("a row with an id HubSpot does not have creates it with that id, renamed and skipped columns as configured", func(t *testing.T) {
		h.exec(`INSERT INTO hs_flight_legs (id, leg_number, departure_date, pax, stop_icao, stop_duration, operator_trip_id) VALUES (3001, 1, '2024-07-01', 4, 'KBED', 1.50, 'T-77')`)
		h.eventually("HubSpot has the leg", func() bool { _, ok := h.api.Lookup(legs, "3001"); return ok })
		obj := h.object(legs, "3001")
		want := map[string]string{"leg_number": "1", "departure_date": "2024-07-01", "pax": "4", "stop_icao": "KBED", "stop_duration": "1.50", "operator_trip_number": "T-77"}
		for k, v := range want {
			if obj.Properties[k] != v {
				t.Errorf("%s = %q, want %q", k, obj.Properties[k], v)
			}
		}
		if _, ok := obj.Properties["operator_trip_id"]; ok {
			t.Error("the renamed column went over under its own name too")
		}
		h.exec(`UPDATE hs_deals SET internal_note = 'x'`) // no rows; nothing to send
		h.exec(`INSERT INTO hs_deals (id, dealname, internal_note) VALUES (1002, 'Aspen', 'not for HubSpot')`)
		h.eventually("HubSpot has the deal", func() bool { _, ok := h.api.Lookup("deals", "1002"); return ok })
		if _, ok := h.object("deals", "1002").Properties["internal_note"]; ok {
			t.Error("a skipped column went to HubSpot")
		}
		h.settled()
	})

	t.Run("deleting a row archives the object", func(t *testing.T) {
		h.exec(`DELETE FROM hs_companies WHERE id = $1::bigint`, companyID)
		h.eventually("the company is archived", func() bool { return h.object("companies", companyID).Archived })
		h.settled()
	})

	t.Run("a value HubSpot refuses is retried and reported, then applied once fixed", func(t *testing.T) {
		h.exec(`INSERT INTO hs_deals (id, dealname, dealstage) VALUES (1003, 'Van Nuys', 'bogus')`)
		h.eventually("the failure is reported", func() bool {
			for _, f := range h.sync.Status(0).Failing {
				if f.Direction == "toHubSpot" && strings.HasPrefix(f.Key, "public.hs_deals/") && strings.Contains(f.Error, "bogus was not one of the allowed options") {
					return true
				}
			}
			return false
		})
		if got := h.value(`SELECT count(*)::text FROM ` + logTable); got != "1" {
			t.Fatalf("the failed change is no longer logged: %s", h.logged())
		}
		h.exec(`UPDATE hs_deals SET dealstage = 'closedwon' WHERE id = 1003`)
		h.eventually("HubSpot has the deal", func() bool {
			obj, ok := h.api.Lookup("deals", "1003")
			return ok && obj.Properties["dealstage"] == "closedwon"
		})
		h.settled()
		if failing := h.sync.Status(0).Failing; len(failing) != 0 {
			t.Errorf("still failing: %+v", failing)
		}
	})

	t.Run("a TRUNCATE is reported and skipped", func(t *testing.T) {
		h.exec(`TRUNCATE hs_deals`)
		h.settled()
		if obj := h.object("deals", "1002"); obj.Archived {
			t.Error("a TRUNCATE archived the deals")
		}
		found := slices.ContainsFunc(h.sync.Status(0).Recent, func(op Op) bool {
			return op.Action == "skip TRUNCATE" && op.Table == "public.hs_deals" && strings.Contains(op.Error, "truncated")
		})
		if !found {
			t.Errorf("no TRUNCATE in %+v", h.sync.Status(0).Recent)
		}
	})

	t.Run("a missing table is reported and the others still sync", func(t *testing.T) {
		st := h.sync.Status(0)
		i := slices.IndexFunc(st.Tables, func(ts TableStatus) bool { return ts.Table == "public.hs_associations_flight_legs_guests" })
		if i < 0 || st.Tables[i].Problem != "the table does not exist" {
			t.Errorf("tables = %+v", st.Tables)
		}
		if st.ChangeLog != logTable {
			t.Errorf("change log = %q, want the one found in stacksync_logging", st.ChangeLog)
		}
	})
}

func TestAssociations(t *testing.T) {
	h := newHarness(t)
	for _, sql := range []string{
		`INSERT INTO hs_companies (id, name) VALUES (2001, 'Jet Excellence')`,
		`INSERT INTO hs_flight_legs (id, leg_number) VALUES (3001, 1)`,
		`INSERT INTO hs_deals (id, dealname) VALUES (1001, 'Teterboro to Palm Beach')`,
	} {
		h.exec(sql)
	}
	h.settled()
	rows := func(table, where string) string {
		return h.value(`SELECT coalesce(string_agg(concat_ws(' ', ` + where + `), ', ' ORDER BY association_type_id), '') FROM ` + table)
	}
	companyLegs := func() string {
		return rows("hs_associations_company_flight_legs", "company_id, flight_legs_id, association_type_id, coalesce(association_label, '-')")
	}

	t.Run("a labelled association is stored with the ids read from the table's first object", func(t *testing.T) {
		h.call("PUT", "/crm/v4/objects/"+legs+"/3001/associations/companies/2001", `[{"associationCategory":"USER_DEFINED","associationTypeId":253}]`)
		// HubSpot gives the pair its unlabelled type too: 251 from the leg, 252 from the company.
		h.eventually("both rows are written", func() bool { return companyLegs() == "2001 3001 252 -, 2001 3001 254 Operator" })
		h.settled()
	})

	t.Run("removing the label removes its row", func(t *testing.T) {
		h.call("POST", "/crm/v4/associations/"+legs+"/companies/batch/labels/archive", `{"inputs":[{"from":{"id":"3001"},"to":{"id":"2001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":253}]}]}`)
		h.eventually("only the unlabelled row is left", func() bool { return companyLegs() == "2001 3001 252 -" })
		h.settled()
	})

	t.Run("archiving the association deletes its rows", func(t *testing.T) {
		h.call("DELETE", "/crm/v4/objects/"+legs+"/3001/associations/companies/2001", "")
		h.eventually("the rows are gone", func() bool { return companyLegs() == "" })
		h.settled()
	})

	t.Run("a default association made from the other side", func(t *testing.T) {
		h.call("PUT", "/crm/v4/objects/"+legs+"/3001/associations/default/deals/1001", "")
		h.eventually("the row has the deal's type id", func() bool {
			return rows("hs_associations_deal_flight_legs", "deal_id, flight_legs_id, association_type_id") == "1001 3001 185"
		})
		h.settled()
	})

	t.Run("archiving an object deletes its association rows", func(t *testing.T) {
		h.call("DELETE", "/crm/v3/objects/deals/1001", "")
		h.eventually("the rows are gone", func() bool {
			return rows("hs_associations_deal_flight_legs", "deal_id") == "" && h.value(`SELECT count(*)::text FROM hs_deals`) == "0"
		})
		h.settled()
	})

	t.Run("a row the app inserts associates the objects, with the type read back from the other side", func(t *testing.T) {
		h.exec(`INSERT INTO hs_associations_company_flight_legs (company_id, flight_legs_id, association_type_id) VALUES (2001, 3001, 254)`)
		h.eventually("HubSpot has the association", func() bool {
			types, _ := h.api.Linked(legs, "3001", "companies", "2001")
			return slices.ContainsFunc(types, func(at hubspot.AssociationType) bool { return at.TypeID == 253 })
		})
		// StackSync reads back what HubSpot made: the label, and the unlabelled type.
		h.eventually("the table matches HubSpot", func() bool { return companyLegs() == "2001 3001 252 -, 2001 3001 254 Operator" })
		h.settled()
	})

	t.Run("deleting the row removes its type", func(t *testing.T) {
		h.exec(`DELETE FROM hs_associations_company_flight_legs WHERE association_type_id = 254`)
		h.eventually("HubSpot has only the unlabelled type", func() bool {
			types, linked := h.api.Linked(legs, "3001", "companies", "2001")
			return linked && len(types) == 1 && types[0].TypeID == 251
		})
		h.settled()
		if got := companyLegs(); got != "2001 3001 252 -" {
			t.Errorf("rows = %s", got)
		}
	})
}

func TestAPendingDatabaseChangeSurvivesAHubSpotWriteToTheSameRow(t *testing.T) {
	logx.SetQuiet(true)
	url := newDatabase(t)
	api := hubspot.New(crmConfig)
	s := New(syncConfig(url), api, NewState())
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	sc, err := resolve(ctx, conn, s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: conn, api: api, state: s.state, sync: s}

	// The app's change is logged, not yet sent; then HubSpot changes the row.
	h.exec(`INSERT INTO hs_deals (id, dealname) VALUES (7001, 'from the app')`)
	if _, err := api.As("test").Put("deals", "7001", map[string]any{"amount": "5000"}); err != nil {
		t.Fatal(err)
	}
	if err := s.drainToDatabase(ctx, conn, sc); err != nil {
		t.Fatal(err)
	}
	if got := h.value(`SELECT concat_ws(' ', dealname, amount) FROM hs_deals WHERE id = 7001`); got != "from the app 5000" {
		t.Fatalf("row = %s", got)
	}
	if got := h.logged(); got != "hs_deals UPDATE" {
		t.Fatalf("change log = [%s], want the app's change kept", got)
	}
	if err := s.pollChangeLog(ctx, conn, sc); err != nil {
		t.Fatal(err)
	}
	if obj := h.object("deals", "7001"); obj.Properties["dealname"] != "from the app" || obj.Properties["amount"] != "5000" {
		t.Errorf("HubSpot has %v, want the app's name and HubSpot's amount", obj.Properties)
	}
	if got := h.logged(); got != "" {
		t.Errorf("change log = [%s], want it empty", got)
	}

	t.Run("a change-log row replaced since it was read is kept", func(t *testing.T) {
		h.exec(`UPDATE hs_deals SET dealname = 'first' WHERE id = 7001`)
		var r logRow
		if err := conn.QueryRow(ctx, `SELECT primary_key, schema_name, table_name, "timestamp" FROM `+logTable).Scan(&r.key, &r.schema, &r.table, &r.stamp); err != nil {
			t.Fatal(err)
		}
		h.exec(`UPDATE hs_deals SET dealname = 'second' WHERE id = 7001`)
		if err := markDone(ctx, conn, sc, r); err != nil {
			t.Fatal(err)
		}
		if got := h.value(`SELECT new_val->>'dealname' FROM ` + logTable); got != "second" {
			t.Errorf("logged = %s, want the newer change kept", got)
		}
	})
}

func TestAnObjectCreatedForARowIsNotCreatedAgainAfterAReconnect(t *testing.T) {
	logx.SetQuiet(true)
	url := newDatabase(t)
	api := hubspot.New(crmConfig)
	s := New(syncConfig(url), api, NewState())
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	sc, err := resolve(ctx, conn, s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: conn, api: api, state: s.state, sync: s}
	// The sync created the company, then lost the connection before it
	// wrote the id back to the row.
	h.exec(`INSERT INTO hs_companies (name) VALUES ('Skyline Charter')`)
	uuid := h.value(`SELECT stacksync_record_id_pdq1hn::text FROM hs_companies`)
	obj, err := s.hs.Create("companies", map[string]any{"name": "Skyline Charter"})
	if err != nil {
		t.Fatal(err)
	}
	s.state.setObjectID("public.hs_companies", uuid, obj.ID)

	if err := s.loadIDs(ctx, conn, sc); err != nil { // as a new session does
		t.Fatal(err)
	}
	if err := s.pollChangeLog(ctx, conn, sc); err != nil {
		t.Fatal(err)
	}
	if got := h.value(`SELECT id::text FROM hs_companies`); got != obj.ID {
		t.Errorf("row id = %s, want %s", got, obj.ID)
	}
	if n := len(api.AllObjects("companies")); n != 1 {
		t.Errorf("%d companies, want 1", n)
	}
}

func TestRestart(t *testing.T) {
	h := newHarness(t)
	h.exec(`INSERT INTO hs_companies (name) VALUES ('Skyline Charter')`)
	h.exec(`INSERT INTO hs_flight_legs (id, leg_number) VALUES (3001, 1)`)
	h.exec(`INSERT INTO hs_associations_company_flight_legs (company_id, flight_legs_id, association_type_id) SELECT id, 3001, 254 FROM hs_companies`)
	h.settled()
	companyID := h.value(`SELECT id::text FROM hs_companies`)
	h.stop()

	// While localaws is down the app deletes rows, which only their uuids
	// in the change log identify, and HubSpot changes are still waiting.
	h.exec(`DELETE FROM hs_associations_company_flight_legs WHERE association_type_id = 254`)
	h.exec(`DELETE FROM hs_companies`)
	if _, err := h.api.As("test").Put("deals", "1001", map[string]any{"dealname": "queued while down"}); err != nil {
		t.Fatal(err)
	}

	crm, _ := json.Marshal(h.api.Snapshot())
	saved, _ := json.Marshal(h.state.Snapshot())
	h.api, h.state = hubspot.New(crmConfig), NewState()
	if err := h.api.Restore(crm); err != nil {
		t.Fatal(err)
	}
	if err := h.state.Restore(saved); err != nil {
		t.Fatal(err)
	}
	h.start()

	h.eventually("the deleted company is archived", func() bool { return h.object("companies", companyID).Archived })
	h.eventually("the waiting deal is written", func() bool {
		return h.value(`SELECT dealname FROM hs_deals WHERE id = 1001`) == "queued while down"
	})
	h.settled()
	if _, linked := h.api.Linked(legs, "3001", "companies", companyID); linked {
		t.Error("the association is still there")
	}
}

func TestReconnect(t *testing.T) {
	saved := reconnectDelay
	reconnectDelay = 50 * time.Millisecond
	t.Cleanup(func() { reconnectDelay = saved })
	h := newHarness(t)
	h.db.Close(context.Background())
	name := strings.TrimPrefix(mustParse(t, h.url).Path, "/")
	exec(t, adminURL(t), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '`+name+`' AND pid <> pg_backend_pid()`)
	h.connect()
	h.exec(`INSERT INTO hs_flight_legs (id, leg_number) VALUES (3009, 2)`)
	h.eventually("the change after the reconnect reaches HubSpot", func() bool { _, ok := h.api.Lookup(legs, "3009"); return ok })
	if _, err := h.api.As("test").Put(legs, "3010", map[string]any{"leg_number": "3"}); err != nil {
		t.Fatal(err)
	}
	h.eventually("and HubSpot's reaches the database", func() bool {
		return h.value(`SELECT leg_number::text FROM hs_flight_legs WHERE id = 3010`) == "3"
	})
}

func mustParse(t *testing.T, raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestImportAndExport(t *testing.T) {
	logx.SetQuiet(true)
	dbURL := newDatabase(t)
	// Rows restored from elsewhere: no change log for them.
	exec(t, dbURL, `SET session_replication_role = replica;
		INSERT INTO hs_companies (id, name, type) VALUES (5001, 'Jet Excellence', 'Operator');
		INSERT INTO hs_flight_legs (id, leg_number, departure_date) VALUES (5002, 1, '2024-08-01');
		INSERT INTO hs_associations_company_flight_legs (company_id, flight_legs_id, association_type_id, association_label) VALUES (5001, 5002, 254, 'Operator');`)
	api := hubspot.New(crmConfig)
	// Made before the sync was watching.
	if _, err := api.As("test").Put("deals", "6001", map[string]any{"dealname": "only in HubSpot"}); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, url: dbURL, api: api, state: NewState()}
	h.connect()
	h.start()

	imported, err := h.sync.Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if imported["public.hs_companies"] != 1 || imported["public.hs_flight_legs"] != 1 || imported["public.hs_associations_company_flight_legs"] != 1 {
		t.Errorf("imported %v", imported)
	}
	if obj := h.object("companies", "5001"); obj.Properties["name"] != "Jet Excellence" || obj.Properties["type"] != "Operator" {
		t.Errorf("company = %v", obj.Properties)
	}
	if obj := h.object(legs, "5002"); obj.Properties["departure_date"] != "2024-08-01" {
		t.Errorf("leg = %v", obj.Properties)
	}
	types, _ := h.api.Linked(legs, "5002", "companies", "5001")
	if !slices.ContainsFunc(types, func(at hubspot.AssociationType) bool { return at.TypeID == 253 }) {
		t.Errorf("leg → company types = %v, want the operator label", types)
	}

	if n := h.sync.Export(); n < 4 {
		t.Errorf("export queued %d, want the deal, company, leg and their association", n)
	}
	h.eventually("the HubSpot-only deal is written", func() bool {
		return h.value(`SELECT dealname FROM hs_deals WHERE id = 6001`) == "only in HubSpot"
	})
	h.settled()
	if got := h.value(`SELECT string_agg(association_type_id::text, ',' ORDER BY association_type_id) FROM hs_associations_company_flight_legs`); got != "252,254" {
		t.Errorf("association rows = %s, want the import's row kept and HubSpot's unlabelled type added", got)
	}
}

func TestConfigProblemsAreReported(t *testing.T) {
	logx.SetQuiet(true)
	url := newDatabase(t)
	cfg := syncConfig(url)
	cfg.Objects[0].Properties = map[string]string{"nickname": "hs_nickname"}
	cfg.Objects[1].Skip = []string{"internal_notes"}
	cfg.Associations[0].TypeColumn = "type_id"
	cfg.ChangeLog = "stacksync_logging.change_history_missing"
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	sc, err := resolve(context.Background(), conn, cfg)
	if err != nil {
		t.Fatal(err)
	}
	problems := map[string]string{}
	for _, tb := range sc.tables {
		problems[tb.qualified()] = tb.problem
	}
	want := map[string]string{
		"public.hs_companies":                     "properties.nickname name no column (it has id, type, domain, name, annual_revenue, stacksync_record_id_pdq1hn, external_id, verified_broker)",
		"public.hs_deals":                         "skip internal_notes name no column",
		"public.hs_flight_legs":                   "",
		"public.hs_associations_deal_flight_legs": "its typeColumn type_id is not a column",
	}
	for table, w := range want {
		if got := problems[table]; (w == "" && got != "") || !strings.HasPrefix(got, w) {
			t.Errorf("%s: problem %q, want %q", table, got, w)
		}
	}
	if sc.log != nil || sc.logProblem != "the change log stacksync_logging.change_history_missing does not exist" {
		t.Errorf("change log %v, problem %q", sc.log, sc.logProblem)
	}
}

// discoverySQL adds tables discovery must tell apart to the miniature
// schema: a HubSpot-only object and association (no trigger), a table whose
// trigger is disabled, an association table with its type columns first,
// metadata, a custom object with no type, a table that is not StackSync's
// and one the config lists itself.
var discoverySQL = `
CREATE TABLE public.hs_emails (id bigint, hs_email_subject varchar, stacksync_record_id_2qaiv8 uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_associations_emails_company (emails_id bigint, company_id bigint, association_type_id bigint, association_label varchar, stacksync_record_id_trvtyp uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_associations_contact_guests (contact_id bigint, guests_id bigint, association_type_id bigint, association_label varchar, stacksync_record_id_ray4l3 uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_aircraft (id bigint, tail_number varchar, stacksync_record_id_7df3ac uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_associations_deal_payment_records (association_label varchar, association_type_id bigint, deal_id bigint, payment_records_id bigint, stacksync_record_id_3vrss7 uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_owners (id bigint, email varchar, stacksync_record_id_nhri2v uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_pipelines (object_type varchar, id varchar, label varchar, stacksync_record_id_doqvtx uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_impact_events (id bigint, airport_icao varchar, stacksync_record_id_o4xjv7 uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_guests (id bigint, first_name varchar, stacksync_record_id_6db9bf uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.hs_sync_cursor (id bigint, cursor text);
CREATE TABLE public.hs_contacts (id bigint, email varchar, stacksync_record_id_4102e3 uuid DEFAULT gen_random_uuid() NOT NULL);
CREATE TABLE public.not_hs_deals (id bigint, stacksync_record_id_x uuid);
` + triggerSQL("hs_associations_emails_company", "stacksync_record_id_trvtyp") +
	triggerSQL("hs_associations_contact_guests", "stacksync_record_id_ray4l3") +
	triggerSQL("hs_aircraft", "stacksync_record_id_7df3ac") +
	triggerSQL("hs_associations_deal_payment_records", "stacksync_record_id_3vrss7") +
	triggerSQL("hs_pipelines", "stacksync_record_id_doqvtx") +
	triggerSQL("hs_contacts", "stacksync_record_id_4102e3") + `
ALTER TABLE public.hs_aircraft DISABLE TRIGGER USER;
`

func discoveryConfig(url string) Config {
	return Config{
		URL:          url,
		PollInterval: 20 * time.Millisecond,
		Discover: &Discovery{
			Prefix: "hs_",
			Types:  map[string]string{"flight_legs": legs, "aircraft": "p1_fleet", "guests": "p1_guests", "payment_records": "p1_payments"},
			Properties: map[string]map[string]string{
				"hs_flight_legs": {"operator_trip_id": "operator_trip_number"},
				"hs_flight_leg":  {"pax": "passengers"}, // a typo
			},
			Skip: []string{"hs_guests", "public.hs_nothing"},
		},
		// Listed, so discovery leaves it alone though its trigger says both.
		Objects: []ObjectTable{{Table: "hs_contacts", Type: "contacts", Direction: ToDatabase}},
	}
}

func TestDiscovery(t *testing.T) {
	logx.SetQuiet(true)
	url := newDatabase(t)
	exec(t, url, discoverySQL)
	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	sc, err := resolve(context.Background(), conn, discoveryConfig(url))
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ kind, objectType, direction, source, why string }
	got := map[string]row{}
	for _, tb := range sc.tables {
		r := row{"object", tb.objectType, string(tb.direction), tb.source, cmp.Or(tb.problem, tb.reason)}
		if tb.isAssociation() {
			r.kind, r.objectType = "association", tb.assoc.From+"/"+tb.assoc.To+" "+tb.assoc.FromColumn+","+tb.assoc.ToColumn
		}
		got[tb.qualified()] = r
	}
	for _, s := range sc.skipped {
		got[s.Table] = row{s.Kind, s.ObjectType, s.Direction, s.Source, cmp.Or(s.Problem, s.Reason)}
	}
	const (
		both      = "both: a trigger writes the change log"
		noTrigger = "toDatabase: no change-log trigger"
	)
	want := map[string]row{
		"public.hs_companies":                        {"object", "companies", "both", "discovered", both},
		"public.hs_deals":                            {"object", "deals", "both", "discovered", both},
		"public.hs_flight_legs":                      {"object", legs, "both", "discovered", both},
		"public.hs_emails":                           {"object", "emails", "toDatabase", "discovered", noTrigger},
		"public.hs_aircraft":                         {"object", "p1_fleet", "toDatabase", "discovered", noTrigger},
		"public.hs_contacts":                         {"object", "contacts", "toDatabase", "config", ""},
		"public.hs_associations_deal_flight_legs":    {"association", "deals/" + legs + " deal_id,flight_legs_id", "both", "discovered", both},
		"public.hs_associations_company_flight_legs": {"association", "companies/" + legs + " company_id,flight_legs_id", "both", "discovered", both},
		"public.hs_associations_emails_company":      {"association", "emails/companies emails_id,company_id", "both", "discovered", both},
		"public.hs_associations_contact_guests":      {"association", "contacts/p1_guests contact_id,guests_id", "both", "discovered", both},
		// The type and label columns come first; the sides are still the <x>_id columns.
		"public.hs_associations_deal_payment_records": {"association", "deals/p1_payments deal_id,payment_records_id", "both", "discovered", both},
		"public.hs_owners":                            {"metadata", "", "skipped", "discovered", "HubSpot owners are not CRM objects: seed the table (add it to hubspot.sync.types to sync it anyway)"},
		"public.hs_pipelines":                         {"metadata", "", "skipped", "discovered", "HubSpot pipelines are not CRM objects: seed the table (add it to hubspot.sync.types to sync it anyway)"},
		"public.hs_impact_events":                     {"object", "", "skipped", "discovered", `no object type for "impact_events": add it to hubspot.sync.types`},
		"public.hs_guests":                            {"object", "", "skipped", "discovered", "listed in hubspot.sync.skip"},
		"public.hs_sync_cursor":                       {"object", "", "skipped", "discovered", "no stacksync_record_id_* column, so not a StackSync table"},
		"public.hs_flight_leg":                        {"", "", "skipped", "config", "hubspot.sync.properties names it, but it is not a discovered object table"},
		"public.hs_nothing":                           {"", "", "skipped", "config", "hubspot.sync.skip names it, but there is no such table starting hs_"},
	}
	for table, w := range want {
		if g, ok := got[table]; !ok {
			t.Errorf("%s: not reported, want %+v", table, w)
		} else if g != w {
			t.Errorf("%s:\n got %+v\nwant %+v", table, g, w)
		}
	}
	for table := range got {
		if _, ok := want[table]; !ok {
			t.Errorf("%s: reported, but it should not be (only tables with the prefix)", table)
		}
	}
	if legsTable := sc.table("public.hs_flight_legs"); legsTable.colToProp["operator_trip_id"] != "operator_trip_number" {
		t.Errorf("hs_flight_legs properties = %v, want operator_trip_id renamed", legsTable.colToProp)
	}

	t.Run("with no change log every table is toDatabase, saying why", func(t *testing.T) {
		exec(t, url, `ALTER TABLE stacksync_logging.change_history_7888b8ce RENAME TO history`)
		defer exec(t, url, `ALTER TABLE stacksync_logging.history RENAME TO change_history_7888b8ce`)
		sc, err := resolve(context.Background(), conn, discoveryConfig(url))
		if err != nil {
			t.Fatal(err)
		}
		deals := sc.table("public.hs_deals")
		if deals.direction != ToDatabase || deals.reason != "toDatabase: no change log (found 0 stacksync_logging.change_history_* tables; set hubspot.sync.changeLog)" {
			t.Errorf("hs_deals: %s, %q", deals.direction, deals.reason)
		}
	})
}

// Discovered tables sync both ways, including a HubSpot change made before
// the sync has connected and so before it knows which types it syncs.
func TestDiscoveredTablesSync(t *testing.T) {
	logx.SetQuiet(true)
	h := &harness{t: t, url: newDatabase(t), api: hubspot.New(crmConfig), state: NewState()}
	cfg := discoveryConfig(h.url)
	cfg.Objects = nil
	h.cfg = &cfg
	h.connect()
	h.sync = New(cfg, h.api, h.state)
	if _, err := h.api.As("test").Put("deals", "7001", map[string]any{"dealname": "made before the sync connected"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.As("test").Put("tickets", "1", map[string]any{"subject": "no table syncs tickets"}); err != nil {
		t.Fatal(err)
	}
	h.run()
	h.eventually("the early deal is written", func() bool {
		return h.value(`SELECT dealname FROM hs_deals WHERE id = 7001`) == "made before the sync connected"
	})

	if _, err := h.api.As("test").Put(legs, "7002", map[string]any{"operator_trip_number": "OT-1"}); err != nil {
		t.Fatal(err)
	}
	h.eventually("the leg is written with the renamed property", func() bool {
		return h.value(`SELECT operator_trip_id FROM hs_flight_legs WHERE id = 7002`) == "OT-1"
	})
	h.call("PUT", "/crm/v4/objects/deals/7001/associations/default/"+legs+"/7002", "")
	h.eventually("the association row is written", func() bool {
		return h.value(`SELECT count(*)::text FROM hs_associations_deal_flight_legs WHERE deal_id = 7001 AND flight_legs_id = 7002`) == "1"
	})

	h.exec(`INSERT INTO hs_companies (name, domain) VALUES ('Found by convention', 'convention.test')`)
	h.eventually("the company reaches HubSpot and its id the row", func() bool {
		return h.value(`SELECT count(*)::text FROM hs_companies WHERE name = 'Found by convention' AND id IS NOT NULL`) == "1"
	})
	h.settled()
	st := h.sync.Status(0)
	if len(st.Failing) > 0 || st.Discover != "hs_" {
		t.Errorf("failing %+v, discover %q", st.Failing, st.Discover)
	}
}
