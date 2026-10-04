// Package hubspot is an in-memory HubSpot CRM covering the calls the code
// makes: CRM objects (single, batch, search), v4 associations and property
// definitions. Objects persist across restarts.
//
// Lenient by default: updating an object that does not exist creates it,
// because deal ids in a local database copy point at HubSpot records this
// fake has never seen. Reads still answer 404/207 for missing objects.
package hubspot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Object is one CRM record.
type Object struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	Properties map[string]string `json:"properties"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
	Archived   bool              `json:"archived"`
}

// AssociationType is one label on an association.
type AssociationType struct {
	Category string `json:"associationCategory"`
	TypeID   int    `json:"associationTypeId"`
}

// Association links two objects (stored once; read in both directions).
type Association struct {
	FromType string            `json:"fromType"`
	FromID   string            `json:"fromId"`
	ToType   string            `json:"toType"`
	ToID     string            `json:"toId"`
	Types    []AssociationType `json:"types"`
}

// Option is an enumeration property's option.
type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// Property is a property definition (only options matter to the code).
type Property struct {
	Label     string   `json:"label"`
	Type      string   `json:"type"`
	FieldType string   `json:"fieldType"`
	Options   []Option `json:"options"`
}

// API serves /_hubspot/crm/...
type API struct {
	mu           sync.Mutex
	objects      map[string]map[string]*Object
	associations []Association
	nextID       int64
	strict       bool
	properties   map[string]Property // "<type>/<name>"
	OnChange     func()
}

// New returns an empty CRM. properties keys are "<objectType>/<name>".
func New(strict bool, properties map[string]Property) *API {
	a := &API{objects: map[string]map[string]*Object{}, nextID: 41000000001, strict: strict, properties: map[string]Property{}}
	for k, v := range properties {
		typ, name, _ := strings.Cut(k, "/")
		a.properties[normalizeType(typ)+"/"+name] = v
	}
	return a
}

var standardTypes = map[string]string{
	"0-1": "contacts", "contact": "contacts", "contacts": "contacts",
	"0-2": "companies", "company": "companies", "companies": "companies",
	"0-3": "deals", "deal": "deals", "deals": "deals",
	"0-49": "emails", "email": "emails", "emails": "emails",
	"0-5": "tickets", "ticket": "tickets", "tickets": "tickets",
	"0-47": "notes", "note": "notes", "notes": "notes",
}

func normalizeType(t string) string {
	if n, ok := standardTypes[strings.ToLower(t)]; ok {
		return n
	}
	return t
}

var (
	reBatch      = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/batch/(create|update|read|archive|upsert)$`)
	reSearch     = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/search$`)
	reObjects    = regexp.MustCompile(`^/crm/v3/objects/([^/]+)$`)
	reObject     = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/([^/]+)$`)
	reAssocPage  = regexp.MustCompile(`^/crm/v4/objects/([^/]+)/([^/]+)/associations/([^/]+)$`)
	reAssocPut   = regexp.MustCompile(`^/crm/v4/objects/([^/]+)/([^/]+)/associations/(?:default/)?([^/]+)/([^/]+)$`)
	reAssocBatch = regexp.MustCompile(`^/crm/v4/associations/([^/]+)/([^/]+)/batch/create$`)
	reProperty   = regexp.MustCompile(`^/crm/v3/properties/([^/]+)/([^/]+)$`)
)

type input struct {
	ID           string         `json:"id"`
	IDProperty   string         `json:"idProperty"`
	Properties   map[string]any `json:"properties"`
	Associations []struct {
		To struct {
			ID string `json:"id"`
		} `json:"to"`
		Types []AssociationType `json:"types"`
	} `json:"associations"`
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/_hubspot")
	body, _ := io.ReadAll(io.LimitReader(r.Body, 20*1024*1024))
	switch {
	case reBatch.MatchString(path) && r.Method == http.MethodPost:
		m := reBatch.FindStringSubmatch(path)
		a.batch(w, normalizeType(m[1]), m[2], body)
	case reSearch.MatchString(path) && r.Method == http.MethodPost:
		a.search(w, normalizeType(reSearch.FindStringSubmatch(path)[1]), body)
	case reObjects.MatchString(path) && r.Method == http.MethodPost:
		var in input
		if err := json.Unmarshal(body, &in); err != nil {
			validation(w, err.Error())
			return
		}
		obj := a.create(normalizeType(reObjects.FindStringSubmatch(path)[1]), in)
		writeJSON(w, http.StatusCreated, a.view(obj, nil))
	case reObjects.MatchString(path) && r.Method == http.MethodGet:
		a.list(w, r, normalizeType(reObjects.FindStringSubmatch(path)[1]))
	case reAssocPage.MatchString(path) && r.Method == http.MethodGet:
		m := reAssocPage.FindStringSubmatch(path)
		a.associationPage(w, r, normalizeType(m[1]), m[2], normalizeType(m[3]))
	case reAssocPut.MatchString(path) && r.Method == http.MethodPut:
		m := reAssocPut.FindStringSubmatch(path)
		var types []AssociationType
		_ = json.Unmarshal(body, &types)
		a.associate(normalizeType(m[1]), m[2], normalizeType(m[3]), m[4], types)
		writeJSON(w, http.StatusOK, map[string]any{"fromObjectTypeId": m[1], "fromObjectId": m[2], "toObjectTypeId": m[3], "toObjectId": m[4], "labels": []string{}})
	case reAssocBatch.MatchString(path) && r.Method == http.MethodPost:
		m := reAssocBatch.FindStringSubmatch(path)
		var req struct {
			Inputs []struct {
				From  struct{ ID string } `json:"from"`
				To    struct{ ID string } `json:"to"`
				Types []AssociationType   `json:"types"`
			} `json:"inputs"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			validation(w, err.Error())
			return
		}
		for _, in := range req.Inputs {
			a.associate(normalizeType(m[1]), in.From.ID, normalizeType(m[2]), in.To.ID, in.Types)
		}
		writeJSON(w, http.StatusCreated, map[string]any{"status": "COMPLETE", "results": []any{}, "startedAt": now(), "completedAt": now()})
	case reProperty.MatchString(path) && r.Method == http.MethodGet:
		m := reProperty.FindStringSubmatch(path)
		a.property(w, normalizeType(m[1]), m[2])
	case reObject.MatchString(path):
		m := reObject.FindStringSubmatch(path)
		a.object(w, r, normalizeType(m[1]), m[2], body)
	default:
		writeError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "localaws does not emulate "+r.Method+" "+path)
	}
}

func (a *API) object(w http.ResponseWriter, r *http.Request, typ, id string, body []byte) {
	idProperty := r.URL.Query().Get("idProperty")
	switch r.Method {
	case http.MethodGet:
		obj, ok := a.find(typ, id, idProperty, r.URL.Query().Get("archived") == "true")
		if !ok {
			writeError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", fmt.Sprintf("Object not found. localaws has no %s %s; seed it with `localaws hubspot put %s %s key=value`.", typ, id, typ, id))
			return
		}
		writeJSON(w, http.StatusOK, a.view(obj, splitList(r.URL.Query()["properties"])))
	case http.MethodPatch:
		var in input
		if err := json.Unmarshal(body, &in); err != nil {
			validation(w, err.Error())
			return
		}
		obj, ok := a.update(typ, id, idProperty, in.Properties)
		if !ok {
			writeError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "Object not found.  objectId are usually numeric.")
			return
		}
		writeJSON(w, http.StatusOK, a.view(obj, nil))
	case http.MethodDelete:
		a.archive(typ, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "VALIDATION_ERROR", "method not allowed")
	}
}

func (a *API) batch(w http.ResponseWriter, typ, op string, body []byte) {
	var req struct {
		Inputs     []input  `json:"inputs"`
		Properties []string `json:"properties"`
		IDProperty string   `json:"idProperty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		validation(w, err.Error())
		return
	}
	if len(req.Inputs) > 100 {
		validation(w, "Batch input limit exceeded: at most 100 inputs")
		return
	}
	started := now()
	var results []map[string]any
	var missing []string
	for _, in := range req.Inputs {
		switch op {
		case "create":
			results = append(results, a.view(a.create(typ, in), nil))
		case "update", "upsert":
			idProp := in.IDProperty
			if idProp == "" {
				idProp = req.IDProperty
			}
			obj, ok := a.update(typ, in.ID, idProp, in.Properties)
			if !ok && op == "upsert" {
				obj, ok = a.create(typ, in), true
			}
			if !ok {
				missing = append(missing, in.ID)
				continue
			}
			results = append(results, a.view(obj, nil))
		case "read":
			obj, ok := a.find(typ, in.ID, req.IDProperty, false)
			if !ok {
				missing = append(missing, in.ID)
				continue
			}
			results = append(results, a.view(obj, req.Properties))
		case "archive":
			a.archive(typ, in.ID)
		}
	}
	if op == "archive" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if results == nil {
		results = []map[string]any{}
	}
	resp := map[string]any{"status": "COMPLETE", "results": results, "startedAt": started, "completedAt": now()}
	status := http.StatusOK
	if op == "create" {
		status = http.StatusCreated
	}
	if len(missing) > 0 {
		status = http.StatusMultiStatus
		resp["numErrors"] = 1
		resp["errors"] = []map[string]any{{
			"status":   "error",
			"category": "OBJECT_NOT_FOUND",
			"message":  fmt.Sprintf("Could not get some %s objects, they may be deleted or not exist. Check that ids are valid.", typ),
			"context":  map[string][]string{"ids": missing},
		}}
	}
	writeJSON(w, status, resp)
}

func (a *API) create(typ string, in input) *Object {
	a.mu.Lock()
	id := in.ID
	if id == "" {
		id = strconv.FormatInt(a.nextID, 10)
		a.nextID++
	}
	obj := a.newObjectLocked(typ, id)
	setProperties(obj, in.Properties)
	for _, assoc := range in.Associations {
		a.associateLocked(typ, id, a.typeOfLocked(assoc.To.ID), assoc.To.ID, assoc.Types)
	}
	a.mu.Unlock()
	a.changed()
	logx.Printf("hubspot", "created %s %s", typ, id)
	return obj
}

func (a *API) newObjectLocked(typ, id string) *Object {
	t := time.Now().UTC()
	obj := &Object{ID: id, Type: typ, Properties: map[string]string{}, CreatedAt: t, UpdatedAt: t}
	if a.objects[typ] == nil {
		a.objects[typ] = map[string]*Object{}
	}
	a.objects[typ][id] = obj
	if n, err := strconv.ParseInt(id, 10, 64); err == nil && n >= a.nextID {
		a.nextID = n + 1
	}
	return obj
}

func (a *API) update(typ, id, idProperty string, props map[string]any) (*Object, bool) {
	a.mu.Lock()
	obj, ok := a.findLocked(typ, id, idProperty, false)
	if !ok {
		if a.strict || idProperty != "" {
			a.mu.Unlock()
			return nil, false
		}
		obj = a.newObjectLocked(typ, id)
		logx.Warnf("hubspot", "updated %s %s, which did not exist locally: created it (set hubspot.strict to answer 404 instead)", typ, id)
	}
	setProperties(obj, props)
	obj.UpdatedAt = time.Now().UTC()
	a.mu.Unlock()
	a.changed()
	return obj, true
}

func (a *API) archive(typ, id string) {
	a.mu.Lock()
	if obj, ok := a.objects[typ][id]; ok {
		obj.Archived = true
		obj.UpdatedAt = time.Now().UTC()
	}
	a.mu.Unlock()
	a.changed()
}

func (a *API) find(typ, id, idProperty string, archived bool) (*Object, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.findLocked(typ, id, idProperty, archived)
}

func (a *API) findLocked(typ, id, idProperty string, archived bool) (*Object, bool) {
	if idProperty != "" && idProperty != "hs_object_id" {
		for _, obj := range a.objects[typ] {
			if obj.Properties[idProperty] == id && obj.Archived == archived {
				return obj, true
			}
		}
		return nil, false
	}
	obj, ok := a.objects[typ][id]
	if !ok || obj.Archived != archived {
		return nil, false
	}
	return obj, true
}

func (a *API) typeOfLocked(id string) string {
	for typ, objs := range a.objects {
		if _, ok := objs[id]; ok {
			return typ
		}
	}
	return ""
}

func (a *API) associate(fromType, fromID, toType, toID string, types []AssociationType) {
	a.mu.Lock()
	a.associateLocked(fromType, fromID, toType, toID, types)
	a.mu.Unlock()
	a.changed()
}

func (a *API) associateLocked(fromType, fromID, toType, toID string, types []AssociationType) {
	for i, existing := range a.associations {
		if existing.FromType == fromType && existing.FromID == fromID && existing.ToID == toID {
			a.associations[i].Types = mergeTypes(existing.Types, types)
			return
		}
	}
	a.associations = append(a.associations, Association{FromType: fromType, FromID: fromID, ToType: toType, ToID: toID, Types: types})
}

func mergeTypes(a, b []AssociationType) []AssociationType {
	out := append([]AssociationType(nil), a...)
	for _, t := range b {
		dup := false
		for _, e := range out {
			if e == t {
				dup = true
			}
		}
		if !dup {
			out = append(out, t)
		}
	}
	return out
}

func (a *API) associationPage(w http.ResponseWriter, r *http.Request, fromType, fromID, toType string) {
	a.mu.Lock()
	var results []map[string]any
	add := func(id string, types []AssociationType) {
		n, err := strconv.ParseInt(id, 10, 64)
		var toObjectID any = id
		if err == nil {
			toObjectID = n
		}
		labels := make([]map[string]any, 0, len(types))
		for _, t := range types {
			labels = append(labels, map[string]any{"category": t.Category, "typeId": t.TypeID, "label": nil})
		}
		results = append(results, map[string]any{"toObjectId": toObjectID, "associationTypes": labels})
	}
	for _, assoc := range a.associations {
		switch {
		case assoc.FromType == fromType && assoc.FromID == fromID && (assoc.ToType == toType || (assoc.ToType == "" && a.typeOfLocked(assoc.ToID) == toType)):
			add(assoc.ToID, assoc.Types)
		case assoc.FromType == toType && assoc.ToID == fromID && (assoc.ToType == fromType || assoc.ToType == ""):
			add(assoc.FromID, assoc.Types)
		}
	}
	a.mu.Unlock()
	if results == nil {
		results = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (a *API) list(w http.ResponseWriter, r *http.Request, typ string) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 10)
	after := atoiDefault(r.URL.Query().Get("after"), 0)
	a.mu.Lock()
	all := a.sortedLocked(typ, nil)
	a.mu.Unlock()
	a.page(w, all, after, limit, splitList(r.URL.Query()["properties"]), false)
}

// Objects returns a type's objects (newest first) for the CLI and dashboard.
func (a *API) Objects(typ string) []Object {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Object
	for _, obj := range a.objects[normalizeType(typ)] {
		out = append(out, copyObject(obj))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

// Types lists object types with their counts.
func (a *API) Types() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]int{}
	for typ, objs := range a.objects {
		out[typ] = len(objs)
	}
	return out
}

// Get returns one object and its associations.
func (a *API) Get(typ, id string) (Object, []Association, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	obj, ok := a.objects[normalizeType(typ)][id]
	if !ok {
		return Object{}, nil, false
	}
	var assocs []Association
	for _, assoc := range a.associations {
		if assoc.FromID == id || assoc.ToID == id {
			if assoc.ToType == "" {
				assoc.ToType = a.typeOfLocked(assoc.ToID)
			}
			assocs = append(assocs, assoc)
		}
	}
	return copyObject(obj), assocs, true
}

// Put creates or updates an object (seeding from the CLI).
func (a *API) Put(typ, id string, props map[string]any) Object {
	typ = normalizeType(typ)
	if _, ok := a.find(typ, id, "", false); !ok {
		return copyObject(a.create(typ, input{ID: id, Properties: props}))
	}
	obj, _ := a.update(typ, id, "", props)
	return copyObject(obj)
}

func copyObject(obj *Object) Object {
	out := *obj
	out.Properties = map[string]string{}
	for k, v := range obj.Properties {
		out.Properties[k] = v
	}
	return out
}

func (a *API) property(w http.ResponseWriter, typ, name string) {
	a.mu.Lock()
	def, ok := a.properties[typ+"/"+name]
	a.mu.Unlock()
	if !ok {
		def = Property{Label: name, Type: "string", FieldType: "text"}
		logx.Warnf("hubspot", "property %s/%s has no definition in localaws.json (hubspot.properties); answering with no options", typ, name)
	}
	if def.Options == nil {
		def.Options = []Option{}
	}
	options := make([]map[string]any, 0, len(def.Options))
	for i, o := range def.Options {
		options = append(options, map[string]any{"value": o.Value, "label": o.Label, "displayOrder": i, "hidden": false})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "label": def.Label, "type": def.Type, "fieldType": def.FieldType, "groupName": "localaws",
		"description": "", "options": options, "createdAt": now(), "updatedAt": now(), "hidden": false,
		"formField": true, "calculated": false, "externalOptions": false, "hasUniqueValue": false,
	})
}

type filter struct {
	PropertyName string `json:"propertyName"`
	Operator     string `json:"operator"`
	Value        any    `json:"value"`
	HighValue    any    `json:"highValue"`
	Values       []any  `json:"values"`
}

func (a *API) search(w http.ResponseWriter, typ string, body []byte) {
	var req struct {
		FilterGroups []struct {
			Filters []filter `json:"filters"`
		} `json:"filterGroups"`
		Sorts      []json.RawMessage `json:"sorts"`
		Properties []string          `json:"properties"`
		Limit      int               `json:"limit"`
		After      json.RawMessage   `json:"after"`
		Query      string            `json:"query"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		validation(w, err.Error())
		return
	}
	if req.Limit <= 0 {
		req.Limit = 10
	}
	if req.Limit > 200 {
		validation(w, "limit must be at most 200")
		return
	}
	var afterStr string
	_ = json.Unmarshal(req.After, &afterStr)
	if afterStr == "" {
		var n int
		if json.Unmarshal(req.After, &n) == nil {
			afterStr = strconv.Itoa(n)
		}
	}
	match := func(obj *Object) bool {
		if req.Query != "" {
			found := false
			for _, v := range obj.Properties {
				if strings.Contains(strings.ToLower(v), strings.ToLower(req.Query)) {
					found = true
				}
			}
			if !found {
				return false
			}
		}
		if len(req.FilterGroups) == 0 {
			return true
		}
		for _, group := range req.FilterGroups {
			all := true
			for _, f := range group.Filters {
				if !matches(obj, f) {
					all = false
					break
				}
			}
			if all {
				return true
			}
		}
		return false
	}
	a.mu.Lock()
	all := a.sortedLocked(typ, req.Sorts)
	var hits []*Object
	for _, obj := range all {
		if match(obj) {
			hits = append(hits, obj)
		}
	}
	a.mu.Unlock()
	a.page(w, hits, atoiDefault(afterStr, 0), req.Limit, req.Properties, true)
}

func (a *API) page(w http.ResponseWriter, objs []*Object, after, limit int, props []string, withTotal bool) {
	if after > len(objs) {
		after = len(objs)
	}
	end := min(after+limit, len(objs))
	results := make([]map[string]any, 0, end-after)
	for _, obj := range objs[after:end] {
		results = append(results, a.view(obj, props))
	}
	resp := map[string]any{"results": results}
	if withTotal {
		resp["total"] = len(objs)
	}
	if end < len(objs) {
		resp["paging"] = map[string]any{"next": map[string]any{"after": strconv.Itoa(end), "link": ""}}
	}
	writeJSON(w, http.StatusOK, resp)
}

// sortedLocked returns live objects of a type, by the sorts or by id.
func (a *API) sortedLocked(typ string, sorts []json.RawMessage) []*Object {
	var objs []*Object
	for _, obj := range a.objects[typ] {
		if !obj.Archived {
			objs = append(objs, obj)
		}
	}
	type sortKey struct {
		prop string
		desc bool
	}
	var keys []sortKey
	for _, raw := range sorts {
		var s struct {
			PropertyName string `json:"propertyName"`
			Direction    string `json:"direction"`
		}
		if json.Unmarshal(raw, &s) != nil {
			var name string
			_ = json.Unmarshal(raw, &name)
			s.PropertyName = strings.TrimPrefix(name, "-")
			if strings.HasPrefix(name, "-") {
				s.Direction = "DESCENDING"
			}
		}
		keys = append(keys, sortKey{s.PropertyName, s.Direction == "DESCENDING"})
	}
	keys = append(keys, sortKey{"hs_object_id", false})
	sort.SliceStable(objs, func(i, j int) bool {
		for _, k := range keys {
			c := compare(propertyOf(objs[i], k.prop), propertyOf(objs[j], k.prop))
			if c != 0 {
				return (c < 0) != k.desc
			}
		}
		return false
	})
	return objs
}

func propertyOf(obj *Object, name string) string {
	switch name {
	case "hs_object_id":
		return obj.ID
	case "createdate":
		return strconv.FormatInt(obj.CreatedAt.UnixMilli(), 10)
	case "hs_lastmodifieddate", "lastmodifieddate":
		return strconv.FormatInt(obj.UpdatedAt.UnixMilli(), 10)
	}
	return obj.Properties[name]
}

// compare orders numerically when both sides are numbers (dates are epoch
// milliseconds in filters), otherwise case-insensitively.
func compare(a, b string) int {
	x, errA := strconv.ParseFloat(a, 64)
	y, errB := strconv.ParseFloat(b, 64)
	if errA == nil && errB == nil {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	if ta, err := time.Parse(time.RFC3339, a); err == nil {
		if tb, err := time.Parse(time.RFC3339, b); err == nil {
			return ta.Compare(tb)
		}
	}
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

func matches(obj *Object, f filter) bool {
	value := propertyOf(obj, f.PropertyName)
	_, has := obj.Properties[f.PropertyName]
	if f.PropertyName == "hs_object_id" || f.PropertyName == "createdate" || f.PropertyName == "hs_lastmodifieddate" {
		has = true
	}
	want := stringify(f.Value)
	switch strings.ToUpper(f.Operator) {
	case "EQ":
		return has && compare(value, want) == 0
	case "NEQ":
		return !has || compare(value, want) != 0
	case "LT":
		return has && compare(value, want) < 0
	case "LTE":
		return has && compare(value, want) <= 0
	case "GT":
		return has && compare(value, want) > 0
	case "GTE":
		return has && compare(value, want) >= 0
	case "BETWEEN":
		return has && compare(value, want) >= 0 && compare(value, stringify(f.HighValue)) <= 0
	case "IN":
		for _, v := range f.Values {
			if has && compare(value, stringify(v)) == 0 {
				return true
			}
		}
		return false
	case "NOT_IN":
		for _, v := range f.Values {
			if has && compare(value, stringify(v)) == 0 {
				return false
			}
		}
		return true
	case "HAS_PROPERTY":
		return has && value != ""
	case "NOT_HAS_PROPERTY":
		return !has || value == ""
	case "CONTAINS_TOKEN":
		return has && wildcard(strings.ToLower(want), strings.ToLower(value))
	case "NOT_CONTAINS_TOKEN":
		return !has || !wildcard(strings.ToLower(want), strings.ToLower(value))
	}
	return false
}

// wildcard matches a CONTAINS_TOKEN value: "*" wildcards, else a whole token.
func wildcard(pattern, value string) bool {
	if !strings.Contains(pattern, "*") {
		for _, token := range strings.FieldsFunc(value, func(r rune) bool { return r == ' ' || r == ',' || r == ';' || r == '@' || r == '.' }) {
			if token == pattern {
				return true
			}
		}
		return value == pattern
	}
	re := "^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$"
	ok, _ := regexp.MatchString(re, value)
	return ok
}

// view renders an object the way the API returns it: requested properties
// (null when unset) plus hs_object_id, createdate and hs_lastmodifieddate.
func (a *API) view(obj *Object, props []string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]any{}
	if len(props) == 0 {
		for k, v := range obj.Properties {
			out[k] = v
		}
	} else {
		for _, p := range props {
			if v, ok := obj.Properties[p]; ok {
				out[p] = v
			} else {
				out[p] = nil
			}
		}
	}
	out["hs_object_id"] = obj.ID
	out["createdate"] = obj.CreatedAt.Format("2006-01-02T15:04:05.000Z")
	out["hs_lastmodifieddate"] = obj.UpdatedAt.Format("2006-01-02T15:04:05.000Z")
	return map[string]any{
		"id":         obj.ID,
		"properties": out,
		"createdAt":  obj.CreatedAt.Format("2006-01-02T15:04:05.000Z"),
		"updatedAt":  obj.UpdatedAt.Format("2006-01-02T15:04:05.000Z"),
		"archived":   obj.Archived,
	}
}

func setProperties(obj *Object, props map[string]any) {
	for k, v := range props {
		obj.Properties[k] = stringify(v)
	}
}

// stringify turns a JSON property value into HubSpot's string form.
func stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		raw, _ := json.Marshal(t)
		return string(raw)
	}
}

func splitList(values []string) []string {
	var out []string
	for _, v := range values {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func atoiDefault(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return d
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

type snapshot struct {
	NextID       int64         `json:"nextId"`
	Objects      []Object      `json:"objects"`
	Associations []Association `json:"associations"`
}

// Snapshot persists every object and association.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	snap := snapshot{NextID: a.nextID, Associations: append([]Association(nil), a.associations...)}
	for _, objs := range a.objects {
		for _, obj := range objs {
			snap.Objects = append(snap.Objects, copyObject(obj))
		}
	}
	return snap
}

// Restore loads a snapshot.
func (a *API) Restore(raw []byte) error {
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range snap.Objects {
		obj := snap.Objects[i]
		if a.objects[obj.Type] == nil {
			a.objects[obj.Type] = map[string]*Object{}
		}
		a.objects[obj.Type][obj.ID] = &obj
	}
	a.associations = append(a.associations, snap.Associations...)
	if snap.NextID > a.nextID {
		a.nextID = snap.NextID
	}
	return nil
}

// Reset empties the CRM.
func (a *API) Reset() {
	a.mu.Lock()
	a.objects, a.associations = map[string]map[string]*Object{}, nil
	a.mu.Unlock()
	a.changed()
}

func validation(w http.ResponseWriter, message string) {
	writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", message)
}

func writeError(w http.ResponseWriter, status int, category, message string) {
	writeJSON(w, status, map[string]any{"status": "error", "message": message, "correlationId": outbox.NewID(8), "category": category})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
