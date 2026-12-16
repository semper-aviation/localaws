package opensearch

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func do(t *testing.T, a *API, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, Prefix+path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body.String())
		}
	}
	return rec.Code, out
}

func ids(t *testing.T, res map[string]any) []string {
	t.Helper()
	hits := res["hits"].(map[string]any)["hits"].([]any)
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.(map[string]any)["_id"].(string))
	}
	return out
}

const brokers = `{"index":{"_index":"brokers","_id":"b1"}}
{"name":"Skyline Charter Brokers","externalId":"1001","phone":"+1 (310) 555-0111","companyEmail":"ops@skyline.test","state":"CA","city":"Los Angeles","specialty":["Heavy jets"]}
{"index":{"_index":"brokers","_id":"b2"}}
{"name":"Harbor Air Partners","externalId":"1002","phone":"+1 (212) 555-0122","companyEmail":"desk@harbor.test","state":"NY","city":"New York","specialty":["Light jets","Turboprops"]}
{"index":{"_index":"brokers","_id":"b3"}}
{"name":"Lone Star Jet Group","externalId":"2003","phone":"+1 (512) 555-0133","companyEmail":"hello@lonestar.test","state":"TX","city":"Austin"}
`

func seeded(t *testing.T) *API {
	t.Helper()
	a := New()
	code, res := do(t, a, http.MethodPost, "/_bulk", brokers)
	if code != 200 || res["errors"] != false {
		t.Fatalf("bulk: %d %v", code, res)
	}
	if n := a.Count("brokers"); n != 3 {
		t.Fatalf("count = %d, want 3", n)
	}
	return a
}

func search(t *testing.T, a *API, body string) []string {
	t.Helper()
	code, res := do(t, a, http.MethodPost, "/brokers/_search", body)
	if code != 200 {
		t.Fatalf("search %s: %d %v", body, code, res)
	}
	return ids(t, res)
}

func TestBrokerSearchShapes(t *testing.T) {
	a := seeded(t)
	cases := []struct {
		name, body string
		want       []string
	}{
		{"name, default branch", `{"query":{"multi_match":{"query":"harbor","fields":["name^5","name.autocomplete^5","companyEmail^3","state.search","city","phone","externalId","specialty"],"fuzziness":"AUTO"}},"size":100}`, []string{"b2"}},
		{"name prefix through the autocomplete subfield", `{"query":{"multi_match":{"query":"sky","fields":["name^5","name.autocomplete^5"],"fuzziness":"AUTO"}}}`, []string{"b1"}},
		{"name with a typo", `{"query":{"multi_match":{"query":"skylime","fields":["name^5"],"fuzziness":"AUTO"}}}`, []string{"b1"}},
		{"state code", `{"query":{"multi_match":{"query":"TX","fields":["state.search^10","name^2","name.autocomplete^2","city"],"fuzziness":"AUTO"}}}`, []string{"b3"}},
		{"phone prefix as query_string", `{"query":{"query_string":{"query":"(212) 555*","fields":["externalId^10","phone^10","name","city"]}}}`, []string{"b2", "b1", "b3"}}, // OR: every phone has 555, b2 also has 212
		{"external id prefix", `{"query":{"query_string":{"query":"100*","fields":["externalId^10","phone^10"]}}}`, []string{"b1", "b2"}},
		{"searchType=state", `{"query":{"multi_match":{"query":"NY","fields":["state.search"],"fuzziness":"AUTO"}},"size":5000}`, []string{"b2"}},
		{"array field", `{"query":{"match":{"specialty":"turboprops"}}}`, []string{"b2"}},
		{"no match", `{"query":{"multi_match":{"query":"zzzz","fields":["name"]}}}`, []string{}},
		{"bool with term filter", `{"query":{"bool":{"must":[{"match_all":{}}],"filter":{"term":{"state":"CA"}}}}}`, []string{"b1"}},
		{"match_all keeps write order", `{}`, []string{"b1", "b2", "b3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := search(t, a, c.body)
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestBoostOrdersHits(t *testing.T) {
	a := New()
	a.Index("brokers", "city", map[string]any{"name": "Acme", "city": "Austin"})
	a.Index("brokers", "name", map[string]any{"name": "Austin Air", "city": "Dallas"})
	got := search(t, a, `{"query":{"multi_match":{"query":"austin","fields":["name^5","city"]}}}`)
	if strings.Join(got, ",") != "name,city" {
		t.Fatalf("got %v, want the name match first", got)
	}
}

func TestSizeFromAndTotal(t *testing.T) {
	a := seeded(t)
	code, res := do(t, a, http.MethodPost, "/brokers/_search", `{"size":1,"from":1}`)
	if code != 200 {
		t.Fatal(code)
	}
	hits := res["hits"].(map[string]any)
	if total := hits["total"].(map[string]any)["value"].(float64); total != 3 {
		t.Fatalf("total = %v", total)
	}
	if got := ids(t, res); len(got) != 1 || got[0] != "b2" {
		t.Fatalf("page = %v", got)
	}
}

func TestDocumentsAndIndexes(t *testing.T) {
	a := New()
	if code, _ := do(t, a, http.MethodPost, "/brokers/_search", `{}`); code != 404 {
		t.Fatalf("missing index search = %d, want 404", code)
	}
	if code, _ := do(t, a, http.MethodPut, "/brokers/_doc/x", `{"name":"One"}`); code != 201 {
		t.Fatalf("create = %d", code)
	}
	if code, res := do(t, a, http.MethodPut, "/brokers/_doc/x", `{"name":"Two"}`); code != 200 || res["result"] != "updated" {
		t.Fatalf("update = %d %v", code, res)
	}
	if code, _ := do(t, a, http.MethodPut, "/brokers/_create/x", `{"name":"Three"}`); code != 409 {
		t.Fatalf("_create on an existing id = %d, want 409", code)
	}
	code, res := do(t, a, http.MethodGet, "/brokers/_doc/x", "")
	if code != 200 || res["_source"].(map[string]any)["name"] != "Two" {
		t.Fatalf("get = %d %v", code, res)
	}
	if code, res := do(t, a, http.MethodGet, "/brokers/_count", ""); code != 200 || res["count"].(float64) != 1 {
		t.Fatalf("count = %d %v", code, res)
	}
	if code, _ := do(t, a, http.MethodDelete, "/brokers/_doc/x", ""); code != 200 {
		t.Fatalf("delete doc = %d", code)
	}
	if code, _ := do(t, a, http.MethodDelete, "/brokers", ""); code != 200 {
		t.Fatalf("delete index = %d", code)
	}
	if code, _ := do(t, a, http.MethodHead, "/brokers", ""); code != 404 {
		t.Fatalf("head after delete = %d", code)
	}
	if code, res := do(t, a, http.MethodGet, "/", ""); code != 200 || res["version"].(map[string]any)["distribution"] != "opensearch" {
		t.Fatalf("root = %d %v", code, res)
	}
}

func TestBulkUpdateAndDelete(t *testing.T) {
	a := seeded(t)
	code, res := do(t, a, http.MethodPost, "/brokers/_bulk", `{"update":{"_id":"b1"}}
{"doc":{"city":"San Diego"}}
{"delete":{"_id":"b3"}}
{"update":{"_id":"nope"}}
{"doc":{"city":"X"}}
`)
	if code != 200 || res["errors"] != true {
		t.Fatalf("bulk = %d %v (a missing update target is an item error)", code, res)
	}
	if got := search(t, a, `{"query":{"match":{"city":"diego"}}}`); strings.Join(got, ",") != "b1" {
		t.Fatalf("after update got %v", got)
	}
	if a.Count("brokers") != 2 {
		t.Fatalf("count = %d after delete", a.Count("brokers"))
	}
}

func TestUnknownQueryIsRefused(t *testing.T) {
	a := seeded(t)
	code, res := do(t, a, http.MethodPost, "/brokers/_search", `{"query":{"geo_distance":{"distance":"10km"}}}`)
	if code != 400 || !strings.Contains(res["error"].(map[string]any)["reason"].(string), "geo_distance") {
		t.Fatalf("got %d %v", code, res)
	}
}

func TestSnapshotRestoreReset(t *testing.T) {
	a := seeded(t)
	changes := 0
	b := New()
	b.OnChange = func() { changes++ }
	raw, _ := json.Marshal(a.Snapshot())
	if err := b.Restore(raw); err != nil {
		t.Fatal(err)
	}
	if got := search(t, b, `{"query":{"match":{"name":"lone"}}}`); strings.Join(got, ",") != "b3" {
		t.Fatalf("restored search got %v", got)
	}
	b.Reset()
	if changes != 1 || b.Count("brokers") != 0 {
		t.Fatalf("after reset: changes=%d count=%d", changes, b.Count("brokers"))
	}
}
