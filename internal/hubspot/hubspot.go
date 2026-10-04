// Package hubspot is an in-memory HubSpot CRM covering the calls the code
// makes: CRM objects (single, batch, search), v4 associations and property
// definitions. Objects persist across restarts.
//
// Lenient by default: reading or updating an object that does not exist
// creates an empty one, because deal ids in a local database copy point at
// HubSpot records this fake has never seen. Strict mode answers 404/207.
package hubspot

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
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

// Association links two objects. It is stored once, with its types as read
// from the From side, and read from either side.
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

// Property is a property definition: getByName serves it, and writes are
// checked against its options (enumerations) or its type (numbers).
type Property struct {
	Label     string   `json:"label"`
	Type      string   `json:"type"`
	FieldType string   `json:"fieldType"`
	Options   []Option `json:"options"`
}

// Config is localaws.json's hubspot section.
type Config struct {
	Strict            bool
	Properties        map[string]Property  // "<objectType>/<name>"
	AssociationTypes  map[string]PairTypes // "<fromType>/<toType>"
	AssociationLabels map[int]string       // type id → label
}

// PairTypes is the unlabelled association type HubSpot gives every
// association between two object types, and its id read from the other side.
type PairTypes struct {
	DefaultTypeID        int
	InverseDefaultTypeID int
}

// API serves /_hubspot/crm/...
type API struct {
	mu           sync.Mutex
	objects      map[string]map[string]*Object
	associations []Association
	nextID       int64
	strict       bool
	properties   map[string]Property // "<type>/<name>"
	defaults     map[pair]int        // each pair's unlabelled type
	inverses     map[int]int         // type id → the same type read from the other side
	pairs        map[int]pair        // type id → the object types it links
	labels       map[int]string
	OnChange     func()
}

// pair is two object types, in the direction an association is read.
type pair struct{ from, to string }

// builtInTypes are HubSpot's fixed association types between standard
// objects: each pair's unlabelled type, and the "Primary" company labels.
var builtInTypes = []struct {
	from, to          string
	typeID, inverseID int
	label             string
}{
	{"contacts", "companies", 279, 280, ""},
	{"deals", "contacts", 3, 4, ""},
	{"deals", "companies", 341, 342, ""},
	{"contacts", "companies", 1, 2, "Primary"},
	{"deals", "companies", 5, 6, "Primary"},
}

// New returns an empty CRM.
func New(cfg Config) *API {
	a := &API{
		objects: map[string]map[string]*Object{}, nextID: 41000000001, strict: cfg.Strict, properties: map[string]Property{},
		defaults: map[pair]int{}, inverses: map[int]int{}, pairs: map[int]pair{}, labels: map[int]string{},
	}
	for k, v := range cfg.Properties {
		typ, name, _ := strings.Cut(k, "/")
		a.properties[normalizeType(typ)+"/"+name] = v
	}
	for _, t := range builtInTypes {
		a.registerType(pair{t.from, t.to}, t.typeID, t.inverseID, t.label == "")
		if t.label != "" {
			a.labels[t.typeID], a.labels[t.inverseID] = t.label, t.label
		}
	}
	for k, v := range cfg.AssociationTypes {
		from, to, _ := strings.Cut(k, "/")
		a.registerType(pair{normalizeType(from), normalizeType(to)}, v.DefaultTypeID, v.InverseDefaultTypeID, true)
	}
	for id, label := range cfg.AssociationLabels {
		a.labels[id] = label
	}
	return a
}

func (a *API) registerType(p pair, typeID, inverseID int, isDefault bool) {
	a.pairs[typeID] = p
	if isDefault {
		a.defaults[p] = typeID
	}
	if inverseID == 0 {
		return
	}
	back := pair{p.to, p.from}
	a.pairs[inverseID] = back
	a.inverses[typeID], a.inverses[inverseID] = inverseID, typeID
	if isDefault {
		a.defaults[back] = inverseID
	}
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
	reBatch        = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/batch/(create|update|read|archive|upsert)$`)
	reSearch       = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/search$`)
	reObjects      = regexp.MustCompile(`^/crm/v3/objects/([^/]+)$`)
	reObject       = regexp.MustCompile(`^/crm/v3/objects/([^/]+)/([^/]+)$`)
	reAssocPage    = regexp.MustCompile(`^/crm/v4/objects/([^/]+)/([^/]+)/associations/([^/]+)$`)
	reAssocDefault = regexp.MustCompile(`^/crm/v4/objects/([^/]+)/([^/]+)/associations/default/([^/]+)/([^/]+)$`)
	reAssocPut     = regexp.MustCompile(`^/crm/v4/objects/([^/]+)/([^/]+)/associations/([^/]+)/([^/]+)$`)
	reAssocBatch   = regexp.MustCompile(`^/crm/v4/associations/([^/]+)/([^/]+)/batch/(create|archive|labels/archive|read|associate/default)$`)
	reProperty     = regexp.MustCompile(`^/crm/v3/properties/([^/]+)/([^/]+)$`)
)

// flexID is an object id sent as a JSON string or number: the SDK hands
// getPage's numeric toObjectId straight back in later requests.
type flexID string

func (f *flexID) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		*f = flexID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}
	*f = flexID(n.String())
	return nil
}

type input struct {
	ID           string         `json:"id"`
	IDProperty   string         `json:"idProperty"`
	Properties   map[string]any `json:"properties"`
	Associations []struct {
		To struct {
			ID flexID `json:"id"`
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
		objs, apiErr := a.createAll(normalizeType(reObjects.FindStringSubmatch(path)[1]), []input{in})
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		writeJSON(w, http.StatusCreated, a.view(objs[0], nil))
	case reObjects.MatchString(path) && r.Method == http.MethodGet:
		a.list(w, r, normalizeType(reObjects.FindStringSubmatch(path)[1]))
	case reAssocPage.MatchString(path) && r.Method == http.MethodGet:
		m := reAssocPage.FindStringSubmatch(path)
		a.associationPage(w, normalizeType(m[1]), m[2], normalizeType(m[3]))
	case reAssocDefault.MatchString(path) && r.Method == http.MethodPut:
		m := reAssocDefault.FindStringSubmatch(path)
		started := now()
		a.mu.Lock()
		result := a.associateDefaultLocked(normalizeType(m[1]), m[2], normalizeType(m[3]), m[4])
		a.mu.Unlock()
		a.changed()
		writeJSON(w, http.StatusOK, batchResponse(started, []map[string]any{result}))
	case reAssocPut.MatchString(path) && r.Method == http.MethodPut:
		m := reAssocPut.FindStringSubmatch(path)
		var types []AssociationType
		_ = json.Unmarshal(body, &types)
		a.mu.Lock()
		a.associateLocked(normalizeType(m[1]), m[2], normalizeType(m[3]), m[4], types)
		result := a.labelsBetweenLocked(m[1], m[2], m[3], m[4])
		a.mu.Unlock()
		a.changed()
		writeJSON(w, http.StatusCreated, result)
	case reAssocPut.MatchString(path) && r.Method == http.MethodDelete:
		m := reAssocPut.FindStringSubmatch(path)
		a.mu.Lock()
		a.unassociateLocked(normalizeType(m[1]), m[2], normalizeType(m[3]), m[4], nil)
		a.mu.Unlock()
		a.changed()
		w.WriteHeader(http.StatusNoContent)
	case reAssocBatch.MatchString(path) && r.Method == http.MethodPost:
		m := reAssocBatch.FindStringSubmatch(path)
		a.associationBatch(w, m[1], m[2], m[3], body)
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
		obj, ok := a.read(typ, id, idProperty, r.URL.Query().Get("archived") == "true")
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
		if apiErr := a.checkProperties(typ, []input{in}); apiErr != nil {
			apiErr.write(w)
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
	results := []map[string]any{}
	switch op {
	case "create":
		objs, apiErr := a.createAll(typ, req.Inputs)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		for _, obj := range objs {
			results = append(results, a.view(obj, nil))
		}
		writeJSON(w, http.StatusCreated, batchResponse(started, results))
		return
	case "update", "upsert":
		// HubSpot refuses the whole batch when any value is invalid.
		if apiErr := a.checkProperties(typ, req.Inputs); apiErr != nil {
			apiErr.write(w)
			return
		}
	}
	var missing []string
	for _, in := range req.Inputs {
		switch op {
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
			obj, ok := a.read(typ, in.ID, req.IDProperty, false)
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
	resp := batchResponse(started, results)
	status := http.StatusOK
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

// createAll creates every input or none: HubSpot refuses a whole batch when
// one input is invalid.
func (a *API) createAll(typ string, inputs []input) ([]*Object, *apiError) {
	if apiErr := a.checkProperties(typ, inputs); apiErr != nil {
		return nil, apiErr
	}
	a.mu.Lock()
	if typ == "contacts" {
		if apiErr := a.checkNewContactsLocked(inputs); apiErr != nil {
			a.mu.Unlock()
			return nil, apiErr
		}
	}
	objs := make([]*Object, 0, len(inputs))
	for _, in := range inputs {
		objs = append(objs, a.createLocked(typ, in))
	}
	a.mu.Unlock()
	a.changed()
	for _, obj := range objs {
		logx.Printf("hubspot", "created %s %s", typ, obj.ID)
	}
	return objs, nil
}

func (a *API) create(typ string, in input) *Object {
	a.mu.Lock()
	obj := a.createLocked(typ, in)
	a.mu.Unlock()
	a.changed()
	logx.Printf("hubspot", "created %s %s", typ, obj.ID)
	return obj
}

func (a *API) createLocked(typ string, in input) *Object {
	id := in.ID
	if id == "" {
		id = strconv.FormatInt(a.nextID, 10)
		a.nextID++
	}
	obj := a.newObjectLocked(typ, id)
	setProperties(obj, in.Properties)
	for _, assoc := range in.Associations {
		toID := string(assoc.To.ID)
		a.associateLocked(typ, id, a.targetTypeLocked(typ, toID, assoc.Types), toID, assoc.Types)
	}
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
	obj, _ := a.findOrSeedLocked(typ, id, idProperty, "updated")
	if obj == nil {
		a.mu.Unlock()
		return nil, false
	}
	setProperties(obj, props)
	obj.UpdatedAt = time.Now().UTC()
	a.mu.Unlock()
	a.changed()
	return obj, true
}

// read finds an object for a GET or batch read, seeding an unknown one the
// way an update does.
func (a *API) read(typ, id, idProperty string, archived bool) (*Object, bool) {
	if archived {
		return a.find(typ, id, idProperty, true)
	}
	a.mu.Lock()
	obj, seeded := a.findOrSeedLocked(typ, id, idProperty, "read")
	a.mu.Unlock()
	if seeded {
		a.changed()
	}
	return obj, obj != nil
}

// findOrSeedLocked finds a live object or, outside strict mode, creates an
// empty one. Only for a plain numeric id: an id property value, an archived
// object or an id like "undefined" is a 404 in HubSpot too.
func (a *API) findOrSeedLocked(typ, id, idProperty, verb string) (obj *Object, seeded bool) {
	if obj, ok := a.findLocked(typ, id, idProperty, false); ok {
		return obj, false
	}
	if a.strict || (idProperty != "" && idProperty != "hs_object_id") {
		return nil, false
	}
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return nil, false
	}
	if _, archived := a.objects[typ][id]; archived {
		return nil, false
	}
	logx.Warnf("hubspot", "%s %s %s, which did not exist locally: created it (set hubspot.strict to answer 404 instead)", verb, typ, id)
	return a.newObjectLocked(typ, id), true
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

// checkNewContactsLocked refuses a contact whose email a live contact
// already has: HubSpot keys contacts by email, case-insensitively.
func (a *API) checkNewContactsLocked(inputs []input) *apiError {
	existing := map[string]string{}
	for _, obj := range a.objects["contacts"] {
		if email := normalizeEmail(obj.Properties["email"]); email != "" && !obj.Archived {
			existing[email] = obj.ID
		}
	}
	inBatch := map[string]bool{}
	for _, in := range inputs {
		email := normalizeEmail(stringify(in.Properties["email"]))
		if email == "" {
			continue
		}
		if id, ok := existing[email]; ok {
			return &apiError{status: http.StatusConflict, category: "CONFLICT", message: "Contact already exists. Existing ID: " + id}
		}
		if inBatch[email] {
			message := fmt.Sprintf("Duplicate IDs found in batch input: [%s]. IDs must be unique", email)
			return &apiError{status: http.StatusBadRequest, category: "VALIDATION_ERROR", message: message,
				details: []errorDetail{{Message: message, Context: map[string][]string{"ids": {email}}}}}
		}
		inBatch[email] = true
	}
	return nil
}

func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// checkProperties checks values against their definitions in localaws.json
// as HubSpot does. Properties with no definition are not checked.
func (a *API) checkProperties(typ string, inputs []input) *apiError {
	var details []errorDetail
	var summary []map[string]any
	for _, in := range inputs {
		names := make([]string, 0, len(in.Properties))
		for name := range in.Properties {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			code, message := a.invalidValue(typ, name, stringify(in.Properties[name]))
			if code == "" {
				continue
			}
			details = append(details, errorDetail{Message: message, Code: code, Context: map[string][]string{"propertyName": {name}}})
			summary = append(summary, map[string]any{"isValid": false, "message": message, "error": code, "name": name})
		}
	}
	if len(details) == 0 {
		return nil
	}
	raw, _ := json.Marshal(summary)
	return &apiError{status: http.StatusBadRequest, category: "VALIDATION_ERROR", message: "Property values were not valid: " + string(raw), details: details}
}

// invalidValue returns HubSpot's error code and message for a value its
// definition refuses, or an empty code.
func (a *API) invalidValue(typ, name, value string) (code, message string) {
	def, ok := a.properties[typ+"/"+name]
	if !ok || value == "" { // "" clears a property
		return "", ""
	}
	switch {
	case def.Type == "enumeration" && len(def.Options) > 0:
		allowed := make([]string, 0, len(def.Options))
		for _, o := range def.Options {
			allowed = append(allowed, o.Value)
		}
		values := []string{value}
		if def.FieldType == "checkbox" { // multiple checkboxes: "a;b"
			values = strings.Split(value, ";")
		}
		for _, v := range values {
			if v != "" && !slices.Contains(allowed, v) {
				return "INVALID_OPTION", fmt.Sprintf("%s was not one of the allowed options: [%s]", v, strings.Join(allowed, ", "))
			}
		}
	case def.Type == "number":
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			code := "INVALID_INTEGER"
			if strings.Contains(value, ".") {
				code = "INVALID_FLOAT"
			}
			return code, fmt.Sprintf("%s was not a valid number.", value)
		}
	}
	return "", ""
}

func (a *API) associationBatch(w http.ResponseWriter, rawFrom, rawTo, op string, body []byte) {
	var req struct {
		Inputs []struct {
			ID   flexID `json:"id"`
			From struct {
				ID flexID `json:"id"`
			} `json:"from"`
			To    json.RawMessage   `json:"to"`
			Types []AssociationType `json:"types"`
		} `json:"inputs"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		validation(w, err.Error())
		return
	}
	fromType, toType := normalizeType(rawFrom), normalizeType(rawTo)
	started := now()
	results := []map[string]any{}
	var errs []map[string]any
	a.mu.Lock()
	for _, in := range req.Inputs {
		fromID := string(in.From.ID)
		for _, toID := range targetIDs(in.To) {
			switch op {
			case "create":
				a.associateLocked(fromType, fromID, toType, toID, in.Types)
				results = append(results, a.labelsBetweenLocked(rawFrom, fromID, rawTo, toID))
			case "archive":
				a.unassociateLocked(fromType, fromID, toType, toID, nil)
			case "labels/archive":
				if len(in.Types) > 0 { // nil would remove every type
					a.unassociateLocked(fromType, fromID, toType, toID, in.Types)
				}
			case "associate/default":
				results = append(results, a.associateDefaultLocked(fromType, fromID, toType, toID))
			}
		}
		if op == "read" {
			id := string(in.ID)
			links := a.linksFromLocked(fromType, id, toType)
			if len(links) == 0 {
				errs = append(errs, map[string]any{
					"status": "error", "category": "OBJECT_NOT_FOUND", "subCategory": "crm.associations.NO_ASSOCIATIONS_FOUND",
					"message": fmt.Sprintf("No %s associated with %s %s.", toType, fromType, id),
					"context": map[string][]string{"fromObjectId": {id}}, "errors": []any{}, "links": map[string]any{},
				})
				continue
			}
			results = append(results, map[string]any{"from": map[string]any{"id": id}, "to": a.renderLinks(links)})
		}
	}
	a.mu.Unlock()
	switch op {
	case "archive", "labels/archive":
		a.changed()
		w.WriteHeader(http.StatusNoContent)
	case "create":
		a.changed()
		writeJSON(w, http.StatusCreated, batchResponse(started, results))
	case "associate/default":
		a.changed()
		writeJSON(w, http.StatusOK, batchResponse(started, results))
	case "read":
		resp := batchResponse(started, results)
		status := http.StatusOK
		if len(errs) > 0 {
			// HubSpot reports ids with no associations as errors; the SDK
			// takes a 207 as a response, not a failure.
			status = http.StatusMultiStatus
			resp["numErrors"], resp["errors"] = len(errs), errs
		}
		writeJSON(w, status, resp)
	}
}

// targetIDs reads a batch input's `to`: one {"id"}, or a list of them
// (batch/archive).
func targetIDs(raw json.RawMessage) []string {
	var one struct {
		ID flexID `json:"id"`
	}
	if json.Unmarshal(raw, &one) == nil && one.ID != "" {
		return []string{string(one.ID)}
	}
	var many []struct {
		ID flexID `json:"id"`
	}
	_ = json.Unmarshal(raw, &many)
	out := make([]string, 0, len(many))
	for _, to := range many {
		out = append(out, string(to.ID))
	}
	return out
}

// targetTypeLocked works out the type of the object an inline association
// points at, from its association type or else from the object itself. ""
// (neither knows) matches any type until a call names it.
func (a *API) targetTypeLocked(fromType, toID string, types []AssociationType) string {
	for _, t := range types {
		if p, ok := a.pairs[t.TypeID]; ok && p.from == fromType {
			return p.to
		}
	}
	return a.typeOfLocked(toID)
}

// linksLocked reports whether assoc joins (typ, id) to (otherType, otherID),
// and whether it was made from the other side. An empty otherID matches any
// object, and a target of unknown type matches any type.
func (a *API) linksLocked(assoc *Association, typ, id, otherType, otherID string) (match, reversed bool) {
	target := assoc.ToType
	if target == "" {
		target = a.typeOfLocked(assoc.ToID)
	}
	if assoc.FromType == typ && assoc.FromID == id && sameType(target, otherType) && (otherID == "" || assoc.ToID == otherID) {
		return true, false
	}
	if assoc.FromType == otherType && assoc.ToID == id && sameType(target, typ) && (otherID == "" || assoc.FromID == otherID) {
		return true, true
	}
	return false, false
}

func sameType(a, b string) bool { return a == "" || b == "" || a == b }

// learnType records an association's target type once a call names it.
func learnType(assoc *Association, reversed bool, fromType, toType string) {
	if assoc.ToType != "" {
		return
	}
	if reversed {
		assoc.ToType = fromType
	} else {
		assoc.ToType = toType
	}
}

func (a *API) associateLocked(fromType, fromID, toType, toID string, types []AssociationType) {
	for i := range a.associations {
		assoc := &a.associations[i]
		match, reversed := a.linksLocked(assoc, fromType, fromID, toType, toID)
		if !match {
			continue
		}
		if reversed {
			types = a.invert(types)
		}
		learnType(assoc, reversed, fromType, toType)
		assoc.Types = a.withDefaultLocked(mergeTypes(assoc.Types, types), assoc)
		return
	}
	assoc := Association{FromType: fromType, FromID: fromID, ToType: toType, ToID: toID}
	assoc.Types = a.withDefaultLocked(mergeTypes(nil, types), &assoc)
	a.associations = append(a.associations, assoc)
}

// associateDefaultLocked makes the pair's unlabelled association and answers
// with HubSpot's PublicDefaultAssociation.
func (a *API) associateDefaultLocked(fromType, fromID, toType, toID string) map[string]any {
	result := map[string]any{"from": map[string]any{"id": fromID}, "to": map[string]any{"id": toID}}
	p := pair{fromType, toType}
	id, ok := a.defaults[p]
	if !ok {
		logx.Warnf("hubspot", "no default association type for %s/%s; add it to hubspot.associationTypes in localaws.json", fromType, toType)
		a.associateLocked(fromType, fromID, toType, toID, nil)
		return result
	}
	spec := AssociationType{Category: defaultCategory(p), TypeID: id}
	a.associateLocked(fromType, fromID, toType, toID, []AssociationType{spec})
	result["associationSpec"] = spec
	return result
}

// unassociateLocked removes types from the association between two objects,
// and the association once it has none left; nil types removes it outright.
func (a *API) unassociateLocked(fromType, fromID, toType, toID string, types []AssociationType) {
	kept := a.associations[:0]
	for _, assoc := range a.associations {
		match, reversed := a.linksLocked(&assoc, fromType, fromID, toType, toID)
		if match && types != nil {
			gone := types
			if reversed {
				gone = a.invert(types)
			}
			learnType(&assoc, reversed, fromType, toType)
			// With its unlabelled type in place, removing a label leaves the
			// association, as in HubSpot.
			assoc.Types = removeTypes(a.withDefaultLocked(assoc.Types, &assoc), gone)
		}
		if !match || (types != nil && len(assoc.Types) > 0) {
			kept = append(kept, assoc)
		}
	}
	a.associations = kept
}

// withDefaultLocked adds the unlabelled type of assoc's pair, which HubSpot
// gives every association. It waits until the target's type is known.
func (a *API) withDefaultLocked(types []AssociationType, assoc *Association) []AssociationType {
	target := assoc.ToType
	if target == "" {
		target = a.typeOfLocked(assoc.ToID)
	}
	if target == "" {
		return types
	}
	return a.withDefault(types, pair{assoc.FromType, target})
}

func (a *API) withDefault(types []AssociationType, p pair) []AssociationType {
	id, ok := a.defaults[p]
	if !ok || hasType(types, id) {
		return types
	}
	return append([]AssociationType{{Category: defaultCategory(p), TypeID: id}}, types...)
}

// defaultCategory is a pair's unlabelled type's category: HubSpot defines
// those between standard objects, and a custom object's are user defined.
func defaultCategory(p pair) string {
	_, fromStandard := standardTypes[p.from]
	_, toStandard := standardTypes[p.to]
	if fromStandard && toStandard {
		return "HUBSPOT_DEFINED"
	}
	return "USER_DEFINED"
}

// invert reads types from the other side. A label whose inverse id is not
// configured keeps its id.
func (a *API) invert(types []AssociationType) []AssociationType {
	out := make([]AssociationType, 0, len(types))
	for _, t := range types {
		if inverse, ok := a.inverses[t.TypeID]; ok {
			t.TypeID = inverse
		}
		out = append(out, t)
	}
	return out
}

// Type ids are unique in a portal, so types match on id alone.
func hasType(types []AssociationType, id int) bool {
	return slices.ContainsFunc(types, func(t AssociationType) bool { return t.TypeID == id })
}

func mergeTypes(a, b []AssociationType) []AssociationType {
	out := append([]AssociationType(nil), a...)
	for _, t := range b {
		if !hasType(out, t.TypeID) {
			out = append(out, t)
		}
	}
	return out
}

func removeTypes(types, gone []AssociationType) []AssociationType {
	var out []AssociationType
	for _, t := range types {
		if !hasType(gone, t.TypeID) {
			out = append(out, t)
		}
	}
	return out
}

// link is one associated object and the association's types as read from
// the object it was looked up from.
type link struct {
	id    string
	types []AssociationType
}

func (a *API) linksFromLocked(typ, id, toType string) []link {
	var links []link
	for i := range a.associations {
		assoc := &a.associations[i]
		match, reversed := a.linksLocked(assoc, typ, id, toType, "")
		if !match {
			continue
		}
		other, types := assoc.ToID, assoc.Types
		if reversed {
			other, types = assoc.FromID, a.invert(assoc.Types)
		}
		if assoc.ToType == "" { // stored before its pair, so its unlabelled type, was known
			types = a.withDefault(types, pair{typ, toType})
		}
		j := slices.IndexFunc(links, func(l link) bool { return l.id == other })
		if j < 0 {
			links = append(links, link{id: other})
			j = len(links) - 1
		}
		links[j].types = mergeTypes(links[j].types, types)
	}
	return links
}

// renderLinks is HubSpot's MultiAssociatedObjectWithLabel list.
func (a *API) renderLinks(links []link) []map[string]any {
	out := make([]map[string]any, 0, len(links))
	for _, l := range links {
		types := make([]map[string]any, 0, len(l.types))
		for _, t := range l.types {
			var label any
			if a.labels[t.TypeID] != "" {
				label = a.labels[t.TypeID]
			}
			types = append(types, map[string]any{"category": t.Category, "typeId": t.TypeID, "label": label})
		}
		out = append(out, map[string]any{"toObjectId": numericID(l.id), "associationTypes": types})
	}
	return out
}

// labelsBetweenLocked is HubSpot's LabelsBetweenObjectPair for one association.
func (a *API) labelsBetweenLocked(rawFrom, fromID, rawTo, toID string) map[string]any {
	labels := []string{}
	for _, l := range a.linksFromLocked(normalizeType(rawFrom), fromID, normalizeType(rawTo)) {
		if l.id != toID {
			continue
		}
		for _, t := range l.types {
			if a.labels[t.TypeID] != "" {
				labels = append(labels, a.labels[t.TypeID])
			}
		}
	}
	return map[string]any{"fromObjectTypeId": rawFrom, "fromObjectId": numericID(fromID), "toObjectTypeId": rawTo, "toObjectId": numericID(toID), "labels": labels}
}

// numericID renders an id as association responses do: as a number.
func numericID(id string) any {
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		return n
	}
	return id
}

func (a *API) associationPage(w http.ResponseWriter, fromType, fromID, toType string) {
	a.mu.Lock()
	results := a.renderLinks(a.linksFromLocked(fromType, fromID, toType))
	a.mu.Unlock()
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

func batchResponse(started string, results []map[string]any) map[string]any {
	return map[string]any{"status": "COMPLETE", "results": results, "startedAt": started, "completedAt": now()}
}

// errorDetail is one entry of an error's errors[], where HubSpot puts the
// specific reason (the code reads it before the generic message).
type errorDetail struct {
	Message string              `json:"message"`
	Code    string              `json:"code,omitempty"`
	Context map[string][]string `json:"context,omitempty"`
}

// apiError is a refusal decided before anything is written.
type apiError struct {
	status   int
	category string
	message  string
	details  []errorDetail
}

func (e *apiError) write(w http.ResponseWriter) {
	writeError(w, e.status, e.category, e.message, e.details...)
}

func validation(w http.ResponseWriter, message string) {
	writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", message)
}

// writeError answers HubSpot's error body. Validation errors always carry
// errors[], with the message itself when there is nothing more specific.
func writeError(w http.ResponseWriter, status int, category, message string, details ...errorDetail) {
	body := map[string]any{"status": "error", "message": message, "correlationId": outbox.NewID(8), "category": category}
	if len(details) == 0 && category == "VALIDATION_ERROR" {
		details = []errorDetail{{Message: message}}
	}
	if len(details) > 0 {
		body["errors"] = details
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
