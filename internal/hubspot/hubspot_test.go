package hubspot

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

func call(t *testing.T, api *API, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "/_hubspot"+path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func ids(out map[string]any) []string {
	var got []string
	results, _ := out["results"].([]any)
	for _, r := range results {
		got = append(got, r.(map[string]any)["id"].(string))
	}
	return got
}

func newCRM(t *testing.T) *API { return newCRMWith(t, false) }

// newCRMWith returns a CRM holding deals 41000000001 to 41000000003.
func newCRMWith(t *testing.T, strict bool) *API {
	logx.SetQuiet(true)
	api := New(Config{
		Strict: strict,
		Properties: map[string]Property{
			"deal/dealstage": {Label: "Deal Stage", Type: "enumeration", Options: []Option{{Value: "closedwon", Label: "Booked"}, {Value: "quoted", Label: "Quoted"}}},
			"deal/amount":    {Label: "Amount", Type: "number"},
		},
		AssociationTypes:  map[string]PairTypes{"p51409086_flight_legs/deals": {DefaultTypeID: 186, InverseDefaultTypeID: 185}},
		AssociationLabels: map[int]string{289: "Operator", 253: "Operator"},
	})
	for _, deal := range []string{
		`{"properties":{"dealname":"Teterboro to Palm Beach","amount":"42000","dealstage":"closedwon"}}`,
		`{"properties":{"dealname":"Van Nuys to Aspen","amount":"18000","dealstage":"quoted"}}`,
		`{"properties":{"dealname":"Palm Beach to Teterboro","amount":"39000"}}`,
	} {
		if code, out := call(t, api, "POST", "/crm/v3/objects/deals", deal); code != http.StatusCreated {
			t.Fatalf("create %d %v", code, out)
		}
	}
	return api
}

func TestSearch(t *testing.T) {
	api := newCRM(t)
	cases := []struct {
		name, body string
		want       []string
	}{
		{"EQ ignores case on a string", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"EQ","value":"VAN NUYS TO ASPEN"}]}]}`, []string{"41000000002"}},
		{"EQ is case-sensitive on an enumeration", `{"filterGroups":[{"filters":[{"propertyName":"dealstage","operator":"EQ","value":"CLOSEDWON"}]}]}`, nil},
		{"IN on a string matches lowercase values", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"IN","values":["van nuys to aspen"]}]}]}`, []string{"41000000002"}},
		{"IN on a string never matches a value with capitals", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"IN","values":["Van Nuys to Aspen"]}]}]}`, nil},
		{"NOT_IN on a string compares lowercase values", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"NOT_IN","values":["van nuys to aspen","Teterboro to Palm Beach"]}]}]}`, []string{"41000000001", "41000000003"}},
		{"numeric GT", `{"filterGroups":[{"filters":[{"propertyName":"amount","operator":"GT","value":"20000"}]}]}`, []string{"41000000001", "41000000003"}},
		{"BETWEEN", `{"filterGroups":[{"filters":[{"propertyName":"amount","operator":"BETWEEN","value":"10000","highValue":"40000"}]}]}`, []string{"41000000002", "41000000003"}},
		{"IN", `{"filterGroups":[{"filters":[{"propertyName":"dealstage","operator":"IN","values":["quoted","lost"]}]}]}`, []string{"41000000002"}},
		{"NOT_HAS_PROPERTY", `{"filterGroups":[{"filters":[{"propertyName":"dealstage","operator":"NOT_HAS_PROPERTY"}]}]}`, []string{"41000000003"}},
		{"filter groups are ORed", `{"filterGroups":[{"filters":[{"propertyName":"dealstage","operator":"EQ","value":"quoted"}]},{"filters":[{"propertyName":"amount","operator":"EQ","value":"39000"}]}]}`, []string{"41000000002", "41000000003"}},
		{"CONTAINS_TOKEN wildcard", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"CONTAINS_TOKEN","value":"*palm*"}]}]}`, []string{"41000000001", "41000000003"}},
		{"sorted descending", `{"sorts":[{"propertyName":"amount","direction":"DESCENDING"}]}`, []string{"41000000001", "41000000003", "41000000002"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := call(t, api, "POST", "/crm/v3/objects/deals/search", c.body)
			if code != http.StatusOK || strings.Join(ids(out), ",") != strings.Join(c.want, ",") {
				t.Fatalf("%d %v, want %v", code, ids(out), c.want)
			}
		})
	}

	t.Run("pages with after", func(t *testing.T) {
		_, first := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"limit":2}`)
		next := first["paging"].(map[string]any)["next"].(map[string]any)
		_, second := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"limit":2,"after":"`+next["after"].(string)+`"}`)
		if first["total"] != float64(3) || len(ids(first)) != 2 || next["link"] != "?after=2" || strings.Join(ids(second), ",") != "41000000003" || second["paging"] != nil {
			t.Fatalf("first %v second %v", first, second)
		}
	})

	t.Run("returns the oldest first when there is no sort", func(t *testing.T) {
		api := newCRM(t)
		call(t, api, "PATCH", "/crm/v3/objects/deals/9876", `{"properties":{"dealname":"seeded later"}}`)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i, id := range []string{"41000000001", "41000000002", "41000000003", "9876"} {
			api.objects["deals"][id].CreatedAt = base.Add(time.Duration(i) * time.Second)
		}
		_, out := call(t, api, "POST", "/crm/v3/objects/deals/search", `{}`)
		_, byID := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"sorts":["hs_object_id"]}`)
		if strings.Join(ids(out), ",") != "41000000001,41000000002,41000000003,9876" || strings.Join(ids(byID), ",") != "9876,41000000001,41000000002,41000000003" {
			t.Fatalf("default %v; by id %v", ids(out), ids(byID))
		}
	})

	t.Run("compares dates as instants, whether written as ISO 8601 or epoch milliseconds", func(t *testing.T) {
		api := newCRM(t)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i, id := range []string{"41000000001", "41000000002", "41000000003"} {
			api.objects["deals"][id].CreatedAt = base.Add(time.Duration(i) * time.Hour)
		}
		call(t, api, "PATCH", "/crm/v3/objects/deals/41000000001", `{"properties":{"closedate":"1772323200000"}}`) // 2026-03-01
		call(t, api, "PATCH", "/crm/v3/objects/deals/41000000002", `{"properties":{"closedate":"2026-01-15"}}`)
		cases := []struct{ name, filter, want string }{
			{"createdate after an ISO datetime", `{"propertyName":"createdate","operator":"GTE","value":"2026-01-01T01:00:00Z"}`, "41000000002,41000000003"},
			{"createdate before an ISO date", `{"propertyName":"createdate","operator":"LT","value":"2026-01-01"}`, ""},
			{"an epoch-ms closedate after an ISO datetime", `{"propertyName":"closedate","operator":"GT","value":"2026-02-01T00:00:00.000Z"}`, "41000000001"},
			{"an ISO closedate before epoch ms", `{"propertyName":"closedate","operator":"LT","value":"1769904000000"}`, "41000000002"},
		}
		for _, c := range cases {
			_, out := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"filterGroups":[{"filters":[`+c.filter+`]}]}`)
			if got := strings.Join(ids(out), ","); got != c.want {
				t.Errorf("%s: %s, want %s", c.name, got, c.want)
			}
		}
	})

	t.Run("treats a negative after as the first page", func(t *testing.T) {
		code, out := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"after":"-2"}`)
		if code != http.StatusOK || len(ids(out)) != 3 {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("without properties returns each type's documented defaults", func(t *testing.T) {
		api := newCRM(t)
		call(t, api, "PATCH", "/crm/v3/objects/deals/41000000001", `{"properties":{"quote_request__":"QR-123456"}}`)
		_, out := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"filterGroups":[{"filters":[{"propertyName":"hs_object_id","operator":"EQ","value":"41000000001"}]}]}`)
		props := out["results"].([]any)[0].(map[string]any)["properties"].(map[string]any)
		if got := strings.Join(slices.Sorted(maps.Keys(props)), ","); got != "amount,closedate,createdate,dealname,dealstage,hs_lastmodifieddate,hs_object_id,pipeline" || props["closedate"] != nil {
			t.Fatalf("%s: %v", got, props)
		}
	})

	// groups is a search body whose filter groups hold these many filters.
	groups := func(sizes ...int) string {
		var out []string
		for _, n := range sizes {
			out = append(out, `{"filters":[`+strings.TrimSuffix(strings.Repeat(`{"propertyName":"amount","operator":"HAS_PROPERTY"},`, n), ",")+`]}`)
		}
		return `{"filterGroups":[` + strings.Join(out, ",") + `]}`
	}
	limits := []struct {
		name, body string
		code       int
	}{
		{"six filter groups", groups(1, 1, 1, 1, 1, 1), 400},
		{"seven filters in one group", groups(7), 400},
		{"nineteen filters in all", groups(5, 5, 5, 4), 400},
		{"an unknown operator", `{"filterGroups":[{"filters":[{"propertyName":"dealname","operator":"LIKE","value":"x"}]}]}`, 400},
		{"a limit over 200", `{"limit":201}`, 400},
		{"paging beyond 10,000 results", `{"after":"10000"}`, 400},
		{"a request over 3,000 characters", `{"query":"` + strings.Repeat("x", 3000) + `"}`, 400},
		{"five filter groups, as Goodwin's email lookup sends", groups(1, 1, 1, 1, 1), 200},
		{"eighteen filters", groups(6, 6, 6), 200},
		{"200 results from the last page before 10,000", `{"limit":200,"after":"9999"}`, 200},
	}
	for _, c := range limits {
		t.Run(fmt.Sprintf("answers %d to %s", c.code, c.name), func(t *testing.T) {
			if code, out := call(t, api, "POST", "/crm/v3/objects/deals/search", c.body); code != c.code || (code == 400 && out["category"] != "VALIDATION_ERROR") {
				t.Fatalf("%d %v", code, out)
			}
		})
	}
}

func TestObjects(t *testing.T) {
	t.Run("returns only requested properties plus the defaults", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "GET", "/crm/v3/objects/deals/41000000001?properties=dealname,closedate", "")
		props := out["properties"].(map[string]any)
		if code != 200 || props["dealname"] != "Teterboro to Palm Beach" || props["closedate"] != nil || props["hs_object_id"] != "41000000001" || props["amount"] != nil {
			t.Fatalf("%d %v", code, props)
		}
	})

	timestamps := []struct{ typ, body, want string }{
		{"deals", `{"properties":{"dealname":"x"}}`, "createdate,dealname,hs_lastmodifieddate,hs_object_id"},
		{"contacts", `{"properties":{"email":"flyer@example.com"}}`, "createdate,email,hs_object_id,lastmodifieddate"},
		{"p51409086_flight_legs", `{"properties":{"leg_number":"1"}}`, "hs_createdate,hs_lastmodifieddate,hs_object_id,leg_number"},
	}
	for _, c := range timestamps {
		t.Run(c.typ+" name their timestamps as HubSpot does", func(t *testing.T) {
			api := newCRM(t)
			_, out := call(t, api, "POST", "/crm/v3/objects/"+c.typ, c.body)
			if got := strings.Join(slices.Sorted(maps.Keys(out["properties"].(map[string]any))), ","); got != c.want {
				t.Fatalf("%s", got)
			}
		})
	}

	pages := []struct{ name, query string }{
		{"a negative after", "?after=-5"},
		{"a negative limit", "?limit=-1"},
		{"a zero limit", "?limit=0"},
	}
	for _, c := range pages {
		t.Run("lists a first page for "+c.name, func(t *testing.T) {
			code, out := call(t, newCRM(t), "GET", "/crm/v3/objects/deals"+c.query, "")
			if code != http.StatusOK || len(ids(out)) != 3 || out["paging"] != nil {
				t.Fatalf("%d %v", code, out)
			}
		})
	}

	t.Run("accepts ids sent as JSON numbers in a batch", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/deals/batch/update", `{"inputs":[{"id":41000000002,"properties":{"amount":"1"}}]}`)
		if code != http.StatusOK || strings.Join(ids(out), ",") != "41000000002" {
			t.Fatalf("update %d %v", code, out)
		}
		code, out = call(t, api, "POST", "/crm/v3/objects/deals/batch/read", `{"inputs":[{"id":41000000002}],"properties":["amount"]}`)
		if code != http.StatusOK || asJSON(out["results"].([]any)[0].(map[string]any)["properties"].(map[string]any)["amount"]) != `"1"` {
			t.Fatalf("read %d %v", code, out)
		}
	})

	t.Run("an archived object says when it was archived", func(t *testing.T) {
		api := newCRM(t)
		_, live := call(t, api, "GET", "/crm/v3/objects/deals/41000000001", "")
		call(t, api, "DELETE", "/crm/v3/objects/deals/41000000001", "")
		code, out := call(t, api, "GET", "/crm/v3/objects/deals/41000000001?archived=true", "")
		archivedAt, _ := out["archivedAt"].(string)
		if _, hasIt := live["archivedAt"]; hasIt || code != 200 || out["archived"] != true || !strings.HasSuffix(archivedAt, "Z") || archivedAt != out["updatedAt"] {
			t.Fatalf("live %v; archived %d %v", live, code, out)
		}
	})

	t.Run("an upsert by idProperty creates the object under a new id with that property", func(t *testing.T) {
		api := newCRM(t)
		body := `{"inputs":[{"id":"new@example.com","idProperty":"email","properties":{"firstname":"Ann"}}]}`
		_, created := call(t, api, "POST", "/crm/v3/objects/contacts/batch/upsert", body)
		_, again := call(t, api, "POST", "/crm/v3/objects/contacts/batch/upsert", body)
		first := created["results"].([]any)[0].(map[string]any)
		if first["id"] != "41000000004" || first["properties"].(map[string]any)["email"] != "new@example.com" || strings.Join(ids(again), ",") != "41000000004" {
			t.Fatalf("created %v; again %v", created, again)
		}
	})

	t.Run("updating an unknown deal creates it (lenient)", func(t *testing.T) {
		api := newCRM(t)
		code, _ := call(t, api, "PATCH", "/crm/v3/objects/deals/9876", `{"properties":{"dealstage":"closedwon"}}`)
		_, out := call(t, api, "GET", "/crm/v3/objects/deals/9876", "")
		if code != 200 || out["properties"].(map[string]any)["dealstage"] != "closedwon" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("reading an unknown deal creates it empty (lenient)", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "GET", "/crm/v3/objects/deals/9876?properties=dealstage", "")
		props, _ := out["properties"].(map[string]any)
		stage, hasStage := props["dealstage"]
		_, search := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"filterGroups":[{"filters":[{"propertyName":"hs_object_id","operator":"EQ","value":"9876"}]}]}`)
		if code != 200 || !hasStage || stage != nil || props["hs_object_id"] != "9876" || strings.Join(ids(search), ",") != "9876" {
			t.Fatalf("%d %v; search %v", code, out, ids(search))
		}
	})

	t.Run("batch read creates unknown ids (lenient)", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/deals/batch/read", `{"inputs":[{"id":"41000000002"},{"id":"9876"}],"properties":["dealname"]}`)
		if code != http.StatusOK || strings.Join(ids(out), ",") != "41000000002,9876" || out["errors"] != nil {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an archived or non-numeric id still answers 404 outside strict mode", func(t *testing.T) {
		api := newCRM(t)
		call(t, api, "DELETE", "/crm/v3/objects/deals/41000000001", "")
		for _, path := range []string{"/crm/v3/objects/deals/41000000001", "/crm/v3/objects/deals/undefined"} {
			if code, out := call(t, api, "GET", path, ""); code != 404 || out["category"] != "OBJECT_NOT_FOUND" {
				t.Fatalf("GET %s: %d %v", path, code, out)
			}
		}
		if code, _ := call(t, api, "PATCH", "/crm/v3/objects/deals/41000000001", `{"properties":{"dealname":"x"}}`); code != 404 {
			t.Fatalf("PATCH of an archived deal: %d", code)
		}
	})

	strict := []struct{ name, method, path, body string }{
		{"an update", "PATCH", "/crm/v3/objects/deals/9876", `{"properties":{"dealstage":"closedwon"}}`},
		{"a read", "GET", "/crm/v3/objects/deals/9876", ""},
	}
	for _, c := range strict {
		t.Run("strict mode answers 404 to "+c.name+" of an unknown deal", func(t *testing.T) {
			api := newCRMWith(t, true)
			if code, out := call(t, api, c.method, c.path, c.body); code != 404 || out["category"] != "OBJECT_NOT_FOUND" {
				t.Fatalf("%d %v", code, out)
			}
		})
	}

	t.Run("strict mode reports missing ids in a batch read with 207", func(t *testing.T) {
		api := newCRMWith(t, true)
		code, out := call(t, api, "POST", "/crm/v3/objects/deals/batch/read", `{"inputs":[{"id":"41000000002"},{"id":"404"}],"properties":["dealname"]}`)
		errs, _ := out["errors"].([]any)
		if code != http.StatusMultiStatus || strings.Join(ids(out), ",") != "41000000002" || len(errs) != 1 {
			t.Fatalf("%d %v", code, out)
		}
		// StandardError's required fields, with the missing ids in its context.
		e := errs[0].(map[string]any)
		if e["status"] != "error" || e["category"] != "OBJECT_NOT_FOUND" || asJSON(e["context"]) != `{"ids":["404"]}` || asJSON(e["errors"]) != "[]" || asJSON(e["links"]) != "{}" || e["message"] == "" {
			t.Fatalf("%v", e)
		}
	})

	t.Run("archived objects drop out of search", func(t *testing.T) {
		api := newCRM(t)
		call(t, api, "POST", "/crm/v3/objects/deals/batch/archive", `{"inputs":[{"id":"41000000001"}]}`)
		_, out := call(t, api, "POST", "/crm/v3/objects/deals/search", `{}`)
		if strings.Join(ids(out), ",") != "41000000002,41000000003" {
			t.Fatalf("%v", ids(out))
		}
	})

	t.Run("serves configured property options", func(t *testing.T) {
		api := newCRM(t)
		_, out := call(t, api, "GET", "/crm/v3/properties/deals/dealstage", "")
		options := out["options"].([]any)
		if len(options) != 2 || options[0].(map[string]any)["label"] != "Booked" || out["archived"] != false {
			t.Fatalf("%v", out)
		}
	})

	t.Run("a malformed body answers HubSpot's validation error", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/deals", `{`)
		errs, _ := out["errors"].([]any)
		correlationID, _ := out["correlationId"].(string)
		if code != 400 || out["status"] != "error" || out["category"] != "VALIDATION_ERROR" || !isUUID.MatchString(correlationID) || out["message"] == "" ||
			len(errs) != 1 || errs[0].(map[string]any)["message"] != out["message"] {
			t.Fatalf("%d %v", code, out)
		}
	})
}

func TestPropertyValidation(t *testing.T) {
	rejected := []struct {
		name, method, path, body string
		wantErrors               string
	}{
		{"an option the enumeration lacks", "PATCH", "/crm/v3/objects/deals/41000000001", `{"properties":{"dealstage":"lost"}}`,
			`[{"code":"INVALID_OPTION","context":{"propertyName":["dealstage"]},"message":"lost was not one of the allowed options: [closedwon, quoted]"}]`},
		{"a word for a number", "POST", "/crm/v3/objects/deals", `{"properties":{"amount":"lots"}}`,
			`[{"code":"INVALID_INTEGER","context":{"propertyName":["amount"]},"message":"lots was not a valid number."}]`},
		{"a malformed decimal in a batch update", "POST", "/crm/v3/objects/deals/batch/update", `{"inputs":[{"id":"41000000001","properties":{"amount":"12.5k"}}]}`,
			`[{"code":"INVALID_FLOAT","context":{"propertyName":["amount"]},"message":"12.5k was not a valid number."}]`},
		{"one bad input in a batch create", "POST", "/crm/v3/objects/deals/batch/create", `{"inputs":[{"properties":{"dealname":"fine"}},{"properties":{"dealstage":"lost"}}]}`,
			`[{"code":"INVALID_OPTION","context":{"propertyName":["dealstage"]},"message":"lost was not one of the allowed options: [closedwon, quoted]"}]`},
	}
	for _, c := range rejected {
		t.Run("refuses "+c.name+" and writes nothing", func(t *testing.T) {
			api := newCRM(t)
			code, out := call(t, api, c.method, c.path, c.body)
			_, deal := call(t, api, "GET", "/crm/v3/objects/deals/41000000001", "")
			_, all := call(t, api, "POST", "/crm/v3/objects/deals/search", `{}`)
			message, _ := out["message"].(string)
			if code != 400 || out["category"] != "VALIDATION_ERROR" || !strings.HasPrefix(message, "Property values were not valid: [") || asJSON(out["errors"]) != c.wantErrors {
				t.Fatalf("%d %v", code, out)
			}
			props := deal["properties"].(map[string]any)
			if props["dealstage"] != "closedwon" || props["amount"] != "42000" || all["total"] != float64(3) {
				t.Fatalf("a refused write changed the CRM: deal %v, %v deals", props, all["total"])
			}
		})
	}

	accepted := []struct{ name, body string }{
		{"a configured option", `{"properties":{"dealstage":"quoted"}}`},
		{"a decimal number", `{"properties":{"amount":"1234.5"}}`},
		{"an empty value, which clears the property", `{"properties":{"dealstage":""}}`},
		{"a property with no definition", `{"properties":{"pipeline":"anything"}}`},
	}
	for _, c := range accepted {
		t.Run("accepts "+c.name, func(t *testing.T) {
			api := newCRM(t)
			if code, out := call(t, api, "PATCH", "/crm/v3/objects/deals/41000000001", c.body); code != 200 {
				t.Fatalf("%d %v", code, out)
			}
		})
	}
}

func TestContacts(t *testing.T) {
	// newContacts holds contact 41000000004, flyer@example.com.
	newContacts := func(t *testing.T) *API {
		api := newCRM(t)
		if code, out := call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"Flyer@Example.com"}}`); code != 201 || out["id"] != "41000000004" {
			t.Fatalf("%d %v", code, out)
		}
		return api
	}
	contactsWith := func(t *testing.T, api *API, email string) []string {
		_, out := call(t, api, "POST", "/crm/v3/objects/contacts/search", `{"filterGroups":[{"filters":[{"propertyName":"email","operator":"EQ","value":"`+email+`"}]}]}`)
		return ids(out)
	}

	t.Run("creating a contact whose email exists answers 409 with its id", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":" flyer@example.COM"}}`)
		if code != http.StatusConflict || out["status"] != "error" || out["category"] != "CONFLICT" || out["message"] != "Contact already exists. Existing ID: 41000000004" || out["correlationId"] == "" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a batch with one existing email creates none of its contacts", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts/batch/create", `{"inputs":[{"properties":{"email":"new@example.com"}},{"properties":{"email":"FLYER@example.com"}}]}`)
		if code != http.StatusConflict || out["message"] != "Contact already exists. Existing ID: 41000000004" || len(contactsWith(t, api, "new@example.com")) != 0 {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("a batch repeating an email creates none of its contacts", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts/batch/create", `{"inputs":[{"properties":{"email":"new@example.com"}},{"properties":{"email":"New@example.com"}}]}`)
		if code != 400 || out["category"] != "VALIDATION_ERROR" || len(contactsWith(t, api, "new@example.com")) != 0 {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("updating a contact to another contact's email answers 409 and changes nothing", func(t *testing.T) {
		api := newContacts(t)
		call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"other@example.com"}}`)
		code, out := call(t, api, "PATCH", "/crm/v3/objects/contacts/41000000005", `{"properties":{"email":"FLYER@example.com"}}`)
		if code != http.StatusConflict || out["message"] != "Contact already exists. Existing ID: 41000000004" {
			t.Fatalf("PATCH %d %v", code, out)
		}
		code, out = call(t, api, "POST", "/crm/v3/objects/contacts/batch/update", `{"inputs":[{"id":"41000000005","properties":{"firstname":"Ada"}},{"id":"41000000005","properties":{"email":"flyer@example.com"}}]}`)
		if code != http.StatusConflict || out["category"] != "CONFLICT" {
			t.Fatalf("batch update %d %v", code, out)
		}
		if got := contactsWith(t, api, "other@example.com"); strings.Join(got, ",") != "41000000005" {
			t.Fatalf("contacts with the old email %v", got)
		}
		if obj, _, _ := api.Get("contacts", "41000000005"); obj.Properties["firstname"] != "" {
			t.Fatalf("part of a refused batch was written: %v", obj.Properties)
		}
	})

	t.Run("a contact can keep its own email in another case", func(t *testing.T) {
		api := newContacts(t)
		if code, out := call(t, api, "PATCH", "/crm/v3/objects/contacts/41000000004", `{"properties":{"email":"flyer@example.com","firstname":"Ada"}}`); code != http.StatusOK {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an upsert by email matches ignoring case instead of creating a duplicate", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts/batch/upsert", `{"inputs":[{"id":"FLYER@example.com","idProperty":"email","properties":{"firstname":"Ada"}}]}`)
		if code != http.StatusOK || strings.Join(ids(out), ",") != "41000000004" || len(contactsWith(t, api, "flyer@example.com")) != 1 {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an upsert that would create a contact with a taken email answers 409", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts/batch/upsert", `{"inputs":[{"id":"crm-7","idProperty":"external_id","properties":{"email":"flyer@example.com"}}]}`)
		if code != http.StatusConflict || out["message"] != "Contact already exists. Existing ID: 41000000004" || len(contactsWith(t, api, "flyer@example.com")) != 1 {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an upsert by a new email creates the contact", func(t *testing.T) {
		api := newContacts(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/contacts/batch/upsert", `{"inputs":[{"id":"new@example.com","idProperty":"email","properties":{"firstname":"Grace"}}]}`)
		if code != http.StatusOK || strings.Join(contactsWith(t, api, "new@example.com"), ",") != "41000000005" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("an archived contact's email can be used again", func(t *testing.T) {
		api := newContacts(t)
		call(t, api, "DELETE", "/crm/v3/objects/contacts/41000000004", "")
		if code, out := call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"flyer@example.com"}}`); code != 201 {
			t.Fatalf("%d %v", code, out)
		}
	})
}

// associationTypes returns the associationTypes getPage reports between
// two objects, as JSON ("" when they are not associated).
func associationTypes(t *testing.T, api *API, fromType, fromID, toType string, toID float64) string {
	t.Helper()
	_, out := call(t, api, "GET", "/crm/v4/objects/"+fromType+"/"+fromID+"/associations/"+toType, "")
	for _, r := range out["results"].([]any) {
		if r.(map[string]any)["toObjectId"] == toID {
			return asJSON(r.(map[string]any)["associationTypes"])
		}
	}
	return ""
}

func TestAssociations(t *testing.T) {
	// newCompany adds company 41000000004 to the deals.
	newCompany := func(t *testing.T) *API {
		api := newCRM(t)
		if code, out := call(t, api, "POST", "/crm/v3/objects/companies", `{"properties":{"name":"Jet Excellence"}}`); code != 201 || out["id"] != "41000000004" {
			t.Fatalf("%d %v", code, out)
		}
		return api
	}
	createLegs := func(t *testing.T, api *API, body string) {
		t.Helper()
		if code, out := call(t, api, "POST", "/crm/v3/objects/p51409086_flight_legs/batch/create", body); code != http.StatusCreated {
			t.Fatalf("batch create %d %v", code, out)
		}
	}
	operatorOfDeal := `{"inputs":[{"from":{"id":"41000000001"},"to":{"id":"41000000004"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}]}`

	t.Run("inline associations are read from the other side with the inverse type", func(t *testing.T) {
		api := newCRM(t)
		// Flight legs are created pointing at their deal; the code then reads
		// them from the deal's side.
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186}]}]},
		           {"properties":{"leg":"2"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186}]}]}]}`)
		_, out := call(t, api, "GET", "/crm/v4/objects/deal/41000000001/associations/p51409086_flight_legs", "")
		_, none := call(t, api, "GET", "/crm/v4/objects/deal/41000000002/associations/p51409086_flight_legs", "")
		if asJSON(out["results"]) != `[{"associationTypes":[{"category":"USER_DEFINED","label":null,"typeId":185}],"toObjectId":41000000004},{"associationTypes":[{"category":"USER_DEFINED","label":null,"typeId":185}],"toObjectId":41000000005}]` {
			t.Fatalf("%v", asJSON(out))
		}
		if len(none["results"].([]any)) != 0 {
			t.Fatalf("another deal sees the legs: %v", none)
		}
	})

	t.Run("an inline association to an unseen id takes its type from the association type", func(t *testing.T) {
		api := newCRM(t)
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"777"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186}]}]}]}`)
		_, companies := call(t, api, "GET", "/crm/v4/objects/p51409086_flight_legs/41000000004/associations/companies", "")
		if got := associationTypes(t, api, "deals", "777", "p51409086_flight_legs", 41000000004); got != `[{"category":"USER_DEFINED","label":null,"typeId":185}]` || len(companies["results"].([]any)) != 0 {
			t.Fatalf("from the deal %s; as companies %v", got, companies)
		}
	})

	t.Run("an inline association of unknown type to an unseen id is still read back", func(t *testing.T) {
		api := newCRM(t)
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"888"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":253}]}]}]}`)
		if got := associationTypes(t, api, "p51409086_flight_legs", "41000000004", "companies", 888); got != `[{"category":"USER_DEFINED","label":"Operator","typeId":253}]` {
			t.Fatalf("%s", got)
		}
	})

	t.Run("a target of unknown type is not listed among a defined pair's objects", func(t *testing.T) {
		api := newCRM(t)
		// A leg points at its deal (186, known) and its operator company 888
		// (253, a label localaws.json gives no pair).
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[
			{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186}]},
			{"to":{"id":"888"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":253}]}]}]}`)
		_, deals := call(t, api, "GET", "/crm/v4/objects/p51409086_flight_legs/41000000004/associations/deals", "")
		if asJSON(deals["results"]) != `[{"associationTypes":[{"category":"USER_DEFINED","label":null,"typeId":186}],"toObjectId":41000000001}]` {
			t.Fatalf("the leg's deals %s", asJSON(deals["results"]))
		}
		if got := associationTypes(t, api, "p51409086_flight_legs", "41000000004", "companies", 888); got != `[{"category":"USER_DEFINED","label":"Operator","typeId":253}]` {
			t.Fatalf("the leg's companies %q", got)
		}
	})

	t.Run("a malformed association body is refused and keeps the labels", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v4/associations/deal/company/batch/create", operatorOfDeal)
		for _, body := range []string{`{"associationTypeId":5}`, `null`, ``} {
			code, out := call(t, api, "PUT", "/crm/v4/objects/deals/41000000001/associations/companies/41000000004", body)
			if code != http.StatusBadRequest || out["category"] != "VALIDATION_ERROR" {
				t.Errorf("%q: %d %v", body, code, out)
			}
		}
		if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"USER_DEFINED","label":"Operator","typeId":289}]` {
			t.Fatalf("%s", got)
		}
	})

	archives := []struct{ name, method, path, body string }{
		{"archiving the company", "DELETE", "/crm/v3/objects/companies/41000000004", ""},
		{"archiving the deal", "DELETE", "/crm/v3/objects/deals/41000000001", ""},
		{"a batch archive of the company", "POST", "/crm/v3/objects/companies/batch/archive", `{"inputs":[{"id":"41000000004"}]}`},
	}
	for _, c := range archives {
		t.Run(c.name+" removes its associations from both sides", func(t *testing.T) {
			api := newCompany(t)
			call(t, api, "POST", "/crm/v4/associations/deal/company/batch/create", operatorOfDeal)
			if code, out := call(t, api, c.method, c.path, c.body); code != http.StatusNoContent {
				t.Fatalf("%d %v", code, out)
			}
			fromDeal := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004)
			fromCompany := associationTypes(t, api, "companies", "41000000004", "deals", 41000000001)
			if fromDeal != "" || fromCompany != "" || len(api.associations) != 0 {
				t.Fatalf("from the deal %q, from the company %q, %d stored", fromDeal, fromCompany, len(api.associations))
			}
		})
	}

	t.Run("a labelled association also carries the pair's unlabelled type, from both sides", func(t *testing.T) {
		api := newCompany(t)
		code, created := call(t, api, "POST", "/crm/v4/associations/deal/company/batch/create", operatorOfDeal)
		fromDeal := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004)
		fromCompany := associationTypes(t, api, "companies", "41000000004", "deals", 41000000001)
		if code != http.StatusCreated || asJSON(created["results"]) != `[{"fromObjectId":41000000001,"fromObjectTypeId":"deal","labels":["Operator"],"toObjectId":41000000004,"toObjectTypeId":"company"}]` {
			t.Fatalf("%d %v", code, created)
		}
		if fromDeal != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"USER_DEFINED","label":"Operator","typeId":289}]` ||
			fromCompany != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":342},{"category":"USER_DEFINED","label":"Operator","typeId":289}]` {
			t.Fatalf("from the deal %s; from the company %s", fromDeal, fromCompany)
		}
	})

	t.Run("a primary association is labelled Primary from both sides", func(t *testing.T) {
		api := newCompany(t)
		code, out := call(t, api, "PUT", "/crm/v4/objects/deals/41000000001/associations/companies/41000000004", `[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":5}]`)
		fromCompany := associationTypes(t, api, "companies", "41000000004", "deals", 41000000001)
		if code != http.StatusCreated || asJSON(out["labels"]) != `["Primary"]` || fromCompany != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":342},{"category":"HUBSPOT_DEFINED","label":"Primary","typeId":6}]` {
			t.Fatalf("%d %v; from the company %s", code, out, fromCompany)
		}
	})

	t.Run("archiving labels removes only them, and the association once none are left", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
		call(t, api, "PUT", "/crm/v4/objects/deals/41000000001/associations/companies/41000000004", `[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":5}]`)

		code, _ := call(t, api, "POST", "/crm/v4/associations/deal/company/batch/labels/archive",
			`{"inputs":[{"from":{"id":"41000000001"},"to":{"id":"41000000004"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}]}`)
		if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); code != http.StatusNoContent ||
			got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"HUBSPOT_DEFINED","label":"Primary","typeId":5}]` {
			t.Fatalf("%d, left %s", code, got)
		}
		// The SDK sends getPage's numeric toObjectId back as the id.
		call(t, api, "POST", "/crm/v4/associations/deal/company/batch/labels/archive",
			`{"inputs":[{"from":{"id":"41000000001"},"to":{"id":41000000004},"types":[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":341},{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":5}]}]}`)
		fromDeal := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004)
		fromCompany := associationTypes(t, api, "companies", "41000000004", "deals", 41000000001)
		if fromDeal != "" || fromCompany != "" {
			t.Fatalf("still associated: from the deal %s, from the company %s", fromDeal, fromCompany)
		}
	})

	t.Run("archiving the unlabelled type removes the labels with it", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
		// From the company's side, where the unlabelled type is 342.
		code, _ := call(t, api, "POST", "/crm/v4/associations/companies/deals/batch/labels/archive",
			`{"inputs":[{"from":{"id":"41000000004"},"to":{"id":"41000000001"},"types":[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":342}]}]}`)
		if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); code != http.StatusNoContent || got != "" {
			t.Fatalf("%d, left %q", code, got)
		}
	})

	t.Run("archiving a flight leg's unlabelled link to its deal dissociates them", func(t *testing.T) {
		api := newCRM(t)
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186},{"associationCategory":"USER_DEFINED","associationTypeId":555}]}]}]}`)
		call(t, api, "POST", "/crm/v4/associations/p51409086_flight_legs/deal/batch/labels/archive",
			`{"inputs":[{"from":{"id":"41000000004"},"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":186}]}]}`)
		if got := associationTypes(t, api, "deals", "41000000001", "p51409086_flight_legs", 41000000004); got != "" {
			t.Fatalf("%q", got)
		}
	})

	relabels := []struct{ name, method, path, body string }{
		{"a batch create", "POST", "/crm/v4/associations/deal/company/batch/create",
			`{"inputs":[{"from":{"id":"41000000001"},"to":{"id":"41000000004"},"types":[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":5}]}]}`},
		{"a single create", "PUT", "/crm/v4/objects/deals/41000000001/associations/companies/41000000004", `[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":5}]`},
	}
	for _, c := range relabels {
		t.Run(c.name+" replaces an association's labels and keeps the unlabelled type", func(t *testing.T) {
			api := newCompany(t)
			call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
			code, _ := call(t, api, c.method, c.path, c.body)
			if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); code != http.StatusCreated ||
				got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"HUBSPOT_DEFINED","label":"Primary","typeId":5}]` {
				t.Fatalf("%d, now %s", code, got)
			}
		})
	}

	t.Run("a batch create naming one pair twice gives it both labels", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
		code, out := call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create",
			`{"inputs":[{"from":{"id":"41000000001"},"to":{"id":"41000000004"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":315}]},
			           {"from":{"id":"41000000001"},"to":{"id":"41000000004"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}]}`)
		got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004)
		if code != http.StatusCreated || len(out["results"].([]any)) != 2 ||
			got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"USER_DEFINED","label":null,"typeId":315},{"category":"USER_DEFINED","label":"Operator","typeId":289}]` {
			t.Fatalf("%d %v; now %s", code, out, got)
		}
	})

	t.Run("associate default keeps an association's labels", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
		call(t, api, "PUT", "/crm/v4/objects/deals/41000000001/associations/default/companies/41000000004", "")
		if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":341},{"category":"USER_DEFINED","label":"Operator","typeId":289}]` {
			t.Fatalf("%s", got)
		}
	})

	// inputs repeats an input n times, numbering it where it has %d.
	inputs := func(n int, input string) string {
		var out []string
		for i := range n {
			out = append(out, strings.ReplaceAll(input, "%d", fmt.Sprint(1000+i)))
		}
		return `{"inputs":[` + strings.Join(out, ",") + `]}`
	}

	t.Run("getPage pages 500 associations at a time, or limit", func(t *testing.T) {
		api := newCRM(t)
		body := inputs(501, `{"from":{"id":"41000000001"},"to":{"id":"%d"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}`)
		if code, out := call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", body); code != http.StatusCreated {
			t.Fatalf("%d %v", code, out)
		}
		_, first := call(t, api, "GET", "/crm/v4/objects/deals/41000000001/associations/companies", "")
		_, last := call(t, api, "GET", "/crm/v4/objects/deals/41000000001/associations/companies?after=500", "")
		_, two := call(t, api, "GET", "/crm/v4/objects/deals/41000000001/associations/companies?limit=2&after=3", "")
		_, capped := call(t, api, "GET", "/crm/v4/objects/deals/41000000001/associations/companies?limit=1000", "")
		if len(first["results"].([]any)) != 500 || len(capped["results"].([]any)) != 500 || asJSON(first["paging"]) != `{"next":{"after":"500","link":"?after=500"}}` ||
			len(last["results"].([]any)) != 1 || last["paging"] != nil ||
			asJSON(two["paging"]) != `{"next":{"after":"5","link":"?after=5"}}` || two["results"].([]any)[0].(map[string]any)["toObjectId"] != float64(1003) {
			t.Fatalf("first page %d %v; last %v; two %v", len(first["results"].([]any)), first["paging"], last, two)
		}
	})

	batchLimits := []struct {
		name, op, body string
		want           int
	}{
		{"a batch read of 1,001 ids", "read", inputs(1001, `{"id":"41000000001"}`), 400},
		{"a batch create of 2,001 inputs", "create", inputs(2001, `{"from":{"id":"41000000001"},"to":{"id":"%d"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}`), 400},
		{"a label archive of 101 inputs", "labels/archive", inputs(101, `{"from":{"id":"41000000001"},"to":{"id":"%d"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":289}]}`), 400},
		{"an archive from 101 objects", "archive", inputs(101, `{"from":{"id":"%d"},"to":[{"id":"41000000004"}]}`), 400},
		{"an archive of 101 inputs from one object", "archive", inputs(101, `{"from":{"id":"41000000001"},"to":[{"id":"%d"}]}`), http.StatusNoContent},
		{"a batch read of 1,000 ids", "read", inputs(1000, `{"id":"%d"}`), http.StatusMultiStatus},
	}
	for _, c := range batchLimits {
		t.Run(c.name+" answers "+fmt.Sprint(c.want), func(t *testing.T) {
			api := newCompany(t)
			code, out := call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/"+c.op, c.body)
			if code != c.want || (c.want == 400 && out["category"] != "VALIDATION_ERROR") {
				t.Fatalf("%d %v", code, out)
			}
		})
	}

	t.Run("archiving the only label of an association made before its target's type was known leaves the unlabelled association", func(t *testing.T) {
		api := newCRM(t)
		call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"broker@example.com"},"associations":[{"to":{"id":"888"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":77}]}]}`)
		call(t, api, "POST", "/crm/v4/associations/contacts/companies/batch/labels/archive",
			`{"inputs":[{"from":{"id":"41000000004"},"to":{"id":"888"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":77}]}]}`)
		if got := associationTypes(t, api, "contacts", "41000000004", "companies", 888); got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":279}]` {
			t.Fatalf("%q", got)
		}
	})

	removals := []struct{ name, method, path, body string }{
		{"batch archive from the other side", "POST", "/crm/v4/associations/companies/deals/batch/archive", `{"inputs":[{"from":{"id":"41000000004"},"to":[{"id":"41000000001"}]}]}`},
		{"a single archive", "DELETE", "/crm/v4/objects/deals/41000000001/associations/companies/41000000004", ""},
	}
	for _, c := range removals {
		t.Run(c.name+" removes every type between the pair", func(t *testing.T) {
			api := newCompany(t)
			call(t, api, "POST", "/crm/v4/associations/deals/companies/batch/create", operatorOfDeal)
			code, _ := call(t, api, c.method, c.path, c.body)
			if got := associationTypes(t, api, "deals", "41000000001", "companies", 41000000004); code != http.StatusNoContent || got != "" {
				t.Fatalf("%d, left %s", code, got)
			}
		})
	}

	t.Run("batch read lists each object's associations and reports ids with none", func(t *testing.T) {
		api := newCompany(t)
		createLegs(t, api, `{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"41000000004"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":253}]}]}]}`)
		code, out := call(t, api, "POST", "/crm/v4/associations/p51409086_flight_legs/company/batch/read", `{"inputs":[{"id":"41000000005"},{"id":"999"}]}`)
		errs, _ := out["errors"].([]any)
		if code != http.StatusMultiStatus || out["status"] != "COMPLETE" || out["numErrors"] != float64(1) || len(errs) != 1 ||
			asJSON(errs[0].(map[string]any)["context"]) != `{"fromObjectId":["999"]}` ||
			asJSON(out["results"]) != `[{"from":{"id":"41000000005"},"to":[{"associationTypes":[{"category":"USER_DEFINED","label":"Operator","typeId":253}],"toObjectId":41000000004}]}]` {
			t.Fatalf("%d %s", code, asJSON(out))
		}
		if code, out := call(t, api, "POST", "/crm/v4/associations/p51409086_flight_legs/company/batch/read", `{"inputs":[{"id":"41000000005"}]}`); code != http.StatusOK || out["errors"] != nil {
			t.Fatalf("with every id associated: %d %v", code, out)
		}
	})

	t.Run("associate default creates each pair's unlabelled association", func(t *testing.T) {
		api := newCompany(t)
		call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"broker@example.com"}}`)
		code, out := call(t, api, "POST", "/crm/v4/associations/contacts/companies/batch/associate/default", `{"inputs":[{"from":{"id":"41000000005"},"to":{"id":"41000000004"}}]}`)
		fromCompany := associationTypes(t, api, "companies", "41000000004", "contacts", 41000000005)
		if code != http.StatusOK || asJSON(out["results"]) != `[{"associationSpec":{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":279},"from":{"id":"41000000005"},"to":{"id":"41000000004"}}]` ||
			fromCompany != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":280}]` {
			t.Fatalf("%d %v; from the company %s", code, out, fromCompany)
		}
	})
}

func TestPersistence(t *testing.T) {
	api := newCRM(t)
	call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"flyer@example.com"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":4}]}]}`)
	raw, _ := json.Marshal(api.Snapshot())

	restored := New(Config{})
	if err := restored.Restore(raw); err != nil {
		t.Fatal(err)
	}
	_, out := call(t, restored, "POST", "/crm/v3/objects/contacts/search", `{"filterGroups":[{"filters":[{"propertyName":"email","operator":"EQ","value":"flyer@example.com"}]}]}`)
	_, assoc := call(t, restored, "GET", "/crm/v4/objects/deals/41000000001/associations/contacts", "")
	code, created := call(t, restored, "POST", "/crm/v3/objects/deals", `{"properties":{}}`)
	if strings.Join(ids(out), ",") != "41000000004" || len(assoc["results"].([]any)) != 1 || code != 201 || created["id"] != "41000000005" {
		t.Fatalf("search %v assoc %v next %v", ids(out), assoc, created["id"])
	}
}

// TestConsoleEdits covers the edits localaws's own UIs make: they take the
// API's write paths, so what watches those sees them.
func TestConsoleEdits(t *testing.T) {
	api := newCRM(t)
	changes := 0
	api.OnChange = func() { changes++ }
	expectChange := func(t *testing.T, what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if changes == 0 {
			t.Fatalf("%s did not report a change", what)
		}
		changes = 0
	}

	contact, err := api.Create("contact", "", map[string]any{"email": "flyer@example.com"})
	expectChange(t, "create", err)
	_, err = api.Update("deals", "41000000001", map[string]any{"dealstage": "quoted", "amount": ""})
	expectChange(t, "update", err)
	expectChange(t, "associate", api.Associate("deals", "41000000001", "contacts", contact.ID, nil))
	expectChange(t, "associate by type id", api.Associate("deals", "41000000002", "contacts", contact.ID, []string{"3"}))
	expectChange(t, "unassociate", api.Unassociate("contacts", contact.ID, "deals", "41000000002", nil))

	// The code reads what the edits wrote through the API.
	_, deal := call(t, api, "GET", "/crm/v3/objects/deals/41000000001", "")
	if props := deal["properties"].(map[string]any); props["dealstage"] != "quoted" || props["amount"] != "" {
		t.Errorf("after the update the API reads %v", props)
	}
	if got := associationTypes(t, api, "contacts", contact.ID, "deals", 41000000001); got != `[{"category":"HUBSPOT_DEFINED","label":null,"typeId":4}]` {
		t.Errorf("the contact's deal association reads %s", got)
	}

	if _, err := api.Update("deals", "41000000001", map[string]any{"dealstage": "lost"}); err == nil || err.(*Error).Status != http.StatusBadRequest {
		t.Errorf("an invalid option: %v", err)
	}
	expectChange(t, "archive", api.Archive("contacts", contact.ID))
	if links := api.Links("deals", "41000000001"); len(links) != 0 {
		t.Errorf("the archived contact is still linked: %+v", links)
	}
	if err := api.Archive("contacts", contact.ID); err == nil || err.(*Error).Status != http.StatusNotFound {
		t.Errorf("archiving twice: %v", err)
	}
	if _, err := api.Update("deals", "999", map[string]any{"dealname": "x"}); err == nil || err.(*Error).Status != http.StatusNotFound {
		t.Errorf("updating a missing deal: %v", err)
	}
	if _, _, ok := api.Get("deals", "999"); ok {
		t.Error("updating a missing deal made it up")
	}
}

var isUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func asJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestLabelledTypesReadFromEitherSide(t *testing.T) {
	logx.SetQuiet(true)
	api := New(Config{AssociationTypes: map[string]PairTypes{
		"p51409086_flight_legs/companies": {Labels: []LabelType{
			{TypeID: 253, InverseTypeID: 254, Label: "Operator", InverseLabel: "Operated leg"},
			{TypeID: 306, Label: "Brokerage"},
		}},
	}})
	call(t, api, "PUT", "/crm/v4/objects/p51409086_flight_legs/3001/associations/companies/2001", `[{"associationCategory":"USER_DEFINED","associationTypeId":253},{"associationCategory":"USER_DEFINED","associationTypeId":306}]`)
	if got := associationTypes(t, api, "p51409086_flight_legs", "3001", "companies", 2001); got != `[{"category":"USER_DEFINED","label":"Operator","typeId":253},{"category":"USER_DEFINED","label":"Brokerage","typeId":306}]` {
		t.Errorf("from the leg: %s", got)
	}
	// A label with no inverse configured keeps its id, as before.
	if got := associationTypes(t, api, "companies", "2001", "p51409086_flight_legs", 3001); got != `[{"category":"USER_DEFINED","label":"Operated leg","typeId":254},{"category":"USER_DEFINED","label":"Brokerage","typeId":306}]` {
		t.Errorf("from the company: %s", got)
	}
}

func TestObserve(t *testing.T) {
	logx.SetQuiet(true)
	api := New(Config{
		Properties:       map[string]Property{"deal/dealstage": {Type: "enumeration", Options: []Option{{Value: "closedwon"}}}},
		AssociationTypes: map[string]PairTypes{"p51409086_flight_legs/companies": {DefaultTypeID: 251, InverseDefaultTypeID: 252, Labels: []LabelType{{TypeID: 253, InverseTypeID: 254, Label: "Operator"}}}},
	})
	var got []string
	api.Observe(func(c Change) {
		line := fmt.Sprintf("%s %s %s", c.Kind, c.ObjectType, c.ObjectID)
		if c.ToID != "" {
			ids := []string{}
			for _, at := range c.Types {
				ids = append(ids, fmt.Sprint(at.TypeID))
			}
			line += fmt.Sprintf(" → %s %s [%s]", c.ToType, c.ToID, strings.Join(ids, " "))
		}
		if len(c.Properties) > 0 {
			line += " " + strings.Join(c.Properties, ",")
		}
		if c.Origin != "" {
			line += " (" + c.Origin + ")"
		}
		got = append(got, line)
	})
	expect := func(t *testing.T, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("changes:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
		got = nil
	}

	t.Run("object writes, from the API and the CLI", func(t *testing.T) {
		call(t, api, "POST", "/crm/v3/objects/deals", `{"properties":{"dealname":"TEB-PBI","amount":"1"}}`)
		call(t, api, "PATCH", "/crm/v3/objects/deals/41000000001", `{"properties":{"amount":"2"}}`)
		api.Put("companies", "2001", map[string]any{"name": "Jet Excellence"})
		expect(t, "object.created deals 41000000001 amount,dealname", "object.updated deals 41000000001 amount", "object.created companies 2001 name")
	})

	t.Run("reads report nothing, even one that creates an empty object", func(t *testing.T) {
		call(t, api, "GET", "/crm/v3/objects/deals/41000000001", "")
		call(t, api, "GET", "/crm/v3/objects/deals/555", "")
		expect(t)
	})

	t.Run("a Writer's changes carry its origin", func(t *testing.T) {
		if _, err := api.As("stacksync").Put("deals", "41000000001", map[string]any{"dealstage": "closedwon"}); err != nil {
			t.Fatal(err)
		}
		if _, err := api.As("stacksync").Create("deals", map[string]any{"dealstage": "lost"}); err == nil || !strings.Contains(err.Error(), "lost was not one of the allowed options") {
			t.Errorf("an invalid value was written: %v", err)
		}
		expect(t, "object.updated deals 41000000001 dealstage (stacksync)")
	})

	t.Run("associations, with the types left after each change", func(t *testing.T) {
		call(t, api, "PUT", "/crm/v4/objects/p51409086_flight_legs/3001/associations/companies/2001", `[{"associationCategory":"USER_DEFINED","associationTypeId":253}]`)
		call(t, api, "POST", "/crm/v4/associations/companies/p51409086_flight_legs/batch/labels/archive", `{"inputs":[{"from":{"id":"2001"},"to":{"id":"3001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":254}]}]}`)
		api.As("stacksync").Associate("companies", "2001", "p51409086_flight_legs", "3001", []int{254})
		expect(t,
			"association.created p51409086_flight_legs 3001 → companies 2001 [251 253]",
			"association.removed p51409086_flight_legs 3001 → companies 2001 [251]",
			"association.created p51409086_flight_legs 3001 → companies 2001 [251 253] (stacksync)",
		)
		if types, ok := api.Linked("companies", "2001", "p51409086_flight_legs", "3001"); !ok || asJSON(types) != `[{"associationCategory":"USER_DEFINED","associationTypeId":252},{"associationCategory":"USER_DEFINED","associationTypeId":254}]` {
			t.Errorf("Linked from the company = %s %v", asJSON(types), ok)
		}
	})

	t.Run("archiving an object reports its associations' removal", func(t *testing.T) {
		call(t, api, "DELETE", "/crm/v3/objects/companies/2001", "")
		expect(t, "object.archived companies 2001", "association.removed p51409086_flight_legs 3001 → companies 2001 []")
		if _, ok := api.Linked("companies", "2001", "p51409086_flight_legs", "3001"); ok {
			t.Error("still linked")
		}
	})
}

func TestCheckTypesRefusesAnIdTwoPairsClaim(t *testing.T) {
	cases := []struct {
		name  string
		types map[string]PairTypes
		want  string
	}{
		{"distinct ids", map[string]PairTypes{"p_legs/deals": {DefaultTypeID: 186, InverseDefaultTypeID: 185}, "p_legs/companies": {Labels: []LabelType{{TypeID: 253, InverseTypeID: 254, Label: "Operator"}}}}, ""},
		{"a built-in id", map[string]PairTypes{"p_legs/deals": {DefaultTypeID: 186, InverseDefaultTypeID: 2}}, "association type 2 is companies→contacts (built in) and deals→p_legs"},
		{"two configured pairs", map[string]PairTypes{"p_legs/deals": {DefaultTypeID: 186}, "p_legs/companies": {Labels: []LabelType{{TypeID: 186, Label: "Operator"}}}}, "association type 186 is p_legs→companies and p_legs→deals"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckTypes(Config{AssociationTypes: c.types})
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("CheckTypes = %v, want %q", err, c.want)
			}
		})
	}
}
