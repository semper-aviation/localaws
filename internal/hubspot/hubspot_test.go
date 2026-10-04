package hubspot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func newCRM(t *testing.T) *API {
	logx.SetQuiet(true)
	api := New(false, map[string]Property{
		"deal/dealstage": {Label: "Deal Stage", Type: "enumeration", Options: []Option{{Value: "closedwon", Label: "Booked"}}},
	})
	for _, deal := range []string{
		`{"properties":{"dealname":"Teterboro to Palm Beach","amount":"42000","dealstage":"closedwon"}}`,
		`{"properties":{"dealname":"Van Nuys to Aspen","amount":"18000","dealstage":"quoted"}}`,
		`{"properties":{"dealname":"Palm Beach to Teterboro","amount":"39000"}}`,
	} {
		if code, _ := call(t, api, "POST", "/crm/v3/objects/deals", deal); code != http.StatusCreated {
			t.Fatalf("create %d", code)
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
		{"EQ is case-insensitive", `{"filterGroups":[{"filters":[{"propertyName":"dealstage","operator":"EQ","value":"CLOSEDWON"}]}]}`, []string{"41000000001"}},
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
		after := first["paging"].(map[string]any)["next"].(map[string]any)["after"].(string)
		_, second := call(t, api, "POST", "/crm/v3/objects/deals/search", `{"limit":2,"after":"`+after+`"}`)
		if first["total"] != float64(3) || len(ids(first)) != 2 || strings.Join(ids(second), ",") != "41000000003" || second["paging"] != nil {
			t.Fatalf("first %v second %v", first, second)
		}
	})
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

	t.Run("updating an unknown deal creates it (lenient)", func(t *testing.T) {
		api := newCRM(t)
		code, _ := call(t, api, "PATCH", "/crm/v3/objects/deals/9876", `{"properties":{"dealstage":"closedwon"}}`)
		_, out := call(t, api, "GET", "/crm/v3/objects/deals/9876", "")
		if code != 200 || out["properties"].(map[string]any)["dealstage"] != "closedwon" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("strict mode answers 404 for an unknown deal", func(t *testing.T) {
		api := New(true, nil)
		if code, out := call(t, api, "PATCH", "/crm/v3/objects/deals/9876", `{"properties":{"dealstage":"x"}}`); code != 404 || out["category"] != "OBJECT_NOT_FOUND" {
			t.Fatalf("%d %v", code, out)
		}
	})

	t.Run("batch read reports missing ids with 207", func(t *testing.T) {
		api := newCRM(t)
		code, out := call(t, api, "POST", "/crm/v3/objects/deals/batch/read", `{"inputs":[{"id":"41000000002"},{"id":"404"}],"properties":["dealname"]}`)
		errs := out["errors"].([]any)
		if code != http.StatusMultiStatus || strings.Join(ids(out), ",") != "41000000002" || !strings.Contains(asJSON(errs), `"404"`) {
			t.Fatalf("%d %v", code, out)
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
		if len(options) != 1 || options[0].(map[string]any)["label"] != "Booked" {
			t.Fatalf("%v", out)
		}
	})
}

func TestAssociations(t *testing.T) {
	api := newCRM(t)
	// Flight legs are created pointing at their deal; the code then reads
	// them from the deal's side.
	code, _ := call(t, api, "POST", "/crm/v3/objects/p51409086_flight_legs/batch/create",
		`{"inputs":[{"properties":{"leg":"1"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":7}]}]},
		           {"properties":{"leg":"2"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"USER_DEFINED","associationTypeId":7}]}]}]}`)
	if code != http.StatusCreated {
		t.Fatalf("batch create %d", code)
	}
	_, out := call(t, api, "GET", "/crm/v4/objects/deal/41000000001/associations/p51409086_flight_legs", "")
	results := out["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["toObjectId"] != float64(41000000004) {
		t.Fatalf("%v", out)
	}
	_, none := call(t, api, "GET", "/crm/v4/objects/deal/41000000002/associations/p51409086_flight_legs", "")
	if len(none["results"].([]any)) != 0 {
		t.Fatalf("another deal sees the legs: %v", none)
	}
}

func TestPersistence(t *testing.T) {
	api := newCRM(t)
	call(t, api, "POST", "/crm/v3/objects/contacts", `{"properties":{"email":"flyer@example.com"},"associations":[{"to":{"id":"41000000001"},"types":[{"associationCategory":"HUBSPOT_DEFINED","associationTypeId":4}]}]}`)
	raw, _ := json.Marshal(api.Snapshot())

	restored := New(false, nil)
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

func asJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
