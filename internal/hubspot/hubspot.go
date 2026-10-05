// Package hubspot is an in-memory HubSpot CRM covering the calls the code
// makes: CRM objects (single, batch, search), v4 associations and property
// definitions. Objects persist across restarts.
//
// Lenient by default: reading or updating an object that does not exist
// creates an empty one, because deal ids in a local database copy point at
// HubSpot records this fake has never seen. Strict mode answers 404/207.
package hubspot

import (
	"cmp"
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
	"github.com/semper-aviation/localaws/internal/sqs"
)

// Object is one CRM record.
type Object struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	Properties map[string]string `json:"properties"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
	Archived   bool              `json:"archived"`
	ArchivedAt *time.Time        `json:"archivedAt,omitempty"`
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
// association between two object types, and its id read from the other side,
// plus the pair's labelled types.
type PairTypes struct {
	DefaultTypeID        int
	InverseDefaultTypeID int
	Labels               []LabelType
}

// LabelType is a labelled association type. HubSpot gives each direction its
// own id (a flight leg's "Operator" company is 253, that company's leg 254),
// and a paired label may read differently from the other side.
type LabelType struct {
	TypeID        int
	InverseTypeID int
	Label         string
	InverseLabel  string // defaults to Label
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

	origin    string // tags changes noted while a Writer holds mu
	observers []func(Change)
	pending   []Change // noted under mu, delivered by changed
	deliverMu sync.Mutex
}

// pair is two object types, in the direction an association is read.
type pair struct{ from, to string }

type builtInType struct {
	from, to          string
	typeID, inverseID int
	label             string
}

// builtInTypes are HubSpot's fixed association types between standard
// objects: each pair's unlabelled type, and the "Primary" company labels.
var builtInTypes = []builtInType{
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
		p := pair{normalizeType(from), normalizeType(to)}
		if v.DefaultTypeID > 0 {
			a.registerType(p, v.DefaultTypeID, v.InverseDefaultTypeID, true)
		}
		for _, l := range v.Labels {
			a.registerType(p, l.TypeID, l.InverseTypeID, false)
			a.labels[l.TypeID] = l.Label
			if l.InverseTypeID != 0 {
				a.labels[l.InverseTypeID] = cmp.Or(l.InverseLabel, l.Label)
			}
		}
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

// NormalizeType is the name the CRM stores a type under: "deal", "0-3" and
// "deals" are all "deals"; a custom object's name is kept as given.
func NormalizeType(t string) string { return normalizeType(t) }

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
	ID           flexID         `json:"id"`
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
		a.associationPage(w, r, normalizeType(m[1]), m[2], normalizeType(m[3]))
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
		// The body replaces the labels, so one that is not a list of
		// association types must not be read as "none".
		var types []AssociationType
		if err := json.Unmarshal(body, &types); err != nil || types == nil {
			validation(w, "The request body must be a list of association types.")
			return
		}
		a.mu.Lock()
		a.associateLocked(normalizeType(m[1]), m[2], normalizeType(m[3]), m[4], types, true)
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
		in.ID = flexID(id)
		objs, apiErr := a.updateAll(typ, []input{in}, idProperty, false)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		if objs[0] == nil {
			writeError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "Object not found.  objectId are usually numeric.")
			return
		}
		writeJSON(w, http.StatusOK, a.view(objs[0], nil))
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
	var missing []string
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
		objs, apiErr := a.updateAll(typ, req.Inputs, req.IDProperty, op == "upsert")
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		for i, obj := range objs {
			if obj == nil {
				missing = append(missing, string(req.Inputs[i].ID))
				continue
			}
			results = append(results, a.view(obj, nil))
		}
	}
	for _, in := range req.Inputs {
		switch op {
		case "read":
			obj, ok := a.read(typ, string(in.ID), req.IDProperty, false)
			if !ok {
				missing = append(missing, string(in.ID))
				continue
			}
			results = append(results, a.view(obj, splitList(req.Properties)))
		case "archive":
			a.archive(typ, string(in.ID))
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
			"errors":   []any{},
			"links":    map[string]string{},
		}}
	}
	writeJSON(w, status, resp)
}

// upsertInput is the object an upsert creates: an input identified by an
// idProperty gets a new id and that property set to the value it was sent.
func upsertInput(in input, idProperty string) input {
	if idProperty == "" || idProperty == "hs_object_id" {
		return in
	}
	props := map[string]any{}
	for k, v := range in.Properties {
		props[k] = v
	}
	props[idProperty] = string(in.ID)
	in.ID, in.Properties = "", props
	return in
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
	id := string(in.ID)
	if id == "" {
		id = strconv.FormatInt(a.nextID, 10)
		a.nextID++
	}
	obj := a.newObjectLocked(typ, id)
	setProperties(obj, in.Properties)
	a.noteObjectLocked(ObjectCreated, obj, in.Properties)
	for _, assoc := range in.Associations {
		toID := string(assoc.To.ID)
		a.associateLocked(typ, id, a.targetTypeLocked(typ, toID, assoc.Types), toID, assoc.Types, false)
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

// updateAll updates (or, for an upsert, creates) every input, or none: HubSpot
// refuses a whole batch when a value is invalid or a contact would take a
// live contact's email. The objects come back in input order, nil where an
// update found nothing. It holds the lock throughout, so an upsert cannot
// race another request into creating the same contact twice.
func (a *API) updateAll(typ string, inputs []input, idProperty string, upsert bool) ([]*Object, *apiError) {
	if apiErr := a.checkProperties(typ, inputs); apiErr != nil {
		return nil, apiErr
	}
	idProps := make([]string, len(inputs))
	targets := make([]*Object, len(inputs))
	a.mu.Lock()
	for i, in := range inputs {
		idProps[i] = in.IDProperty
		if idProps[i] == "" {
			idProps[i] = idProperty
		}
		targets[i], _ = a.findLocked(typ, string(in.ID), idProps[i], false)
	}
	if typ == "contacts" {
		if apiErr := a.checkContactEmailsLocked(inputs, idProps, targets, upsert); apiErr != nil {
			a.mu.Unlock()
			return nil, apiErr
		}
	}
	objs := make([]*Object, len(inputs))
	var created []*Object
	for i, in := range inputs {
		obj := targets[i]
		if obj == nil {
			obj, _ = a.findOrSeedLocked(typ, string(in.ID), idProps[i], "updated")
		}
		if obj == nil && upsert {
			obj = a.createLocked(typ, upsertInput(in, idProps[i]))
			created = append(created, obj)
			objs[i] = obj
			continue
		}
		if obj == nil {
			continue
		}
		setProperties(obj, in.Properties)
		obj.UpdatedAt = time.Now().UTC()
		a.noteObjectLocked(ObjectUpdated, obj, in.Properties)
		objs[i] = obj
	}
	a.mu.Unlock()
	a.changed()
	for _, obj := range created {
		logx.Printf("hubspot", "created %s %s", typ, obj.ID)
	}
	return objs, nil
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
	a.noteObjectLocked(ObjectUpdated, obj, props)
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

// archive deletes an object and, as HubSpot does, its associations, from
// both sides.
func (a *API) archive(typ, id string) {
	a.mu.Lock()
	a.archiveLocked(typ, id)
	a.mu.Unlock()
	a.changed()
}

func (a *API) archiveLocked(typ, id string) {
	obj, ok := a.objects[typ][id]
	if !ok || obj.Archived {
		return
	}
	t := time.Now().UTC()
	obj.Archived, obj.ArchivedAt, obj.UpdatedAt = true, &t, t
	a.noteObjectLocked(ObjectArchived, obj, nil)
	kept := a.associations[:0]
	for _, assoc := range a.associations {
		target := assoc.ToType
		if target == "" {
			target = a.typeOfLocked(assoc.ToID)
		}
		if (assoc.FromType == typ && assoc.FromID == id) || (assoc.ToID == id && target == typ) {
			a.noteLocked(Change{Kind: AssociationRemoved, ObjectType: assoc.FromType, ObjectID: assoc.FromID, ToType: target, ToID: assoc.ToID})
			continue
		}
		kept = append(kept, assoc)
	}
	a.associations = kept
}

func (a *API) find(typ, id, idProperty string, archived bool) (*Object, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.findLocked(typ, id, idProperty, archived)
}

func (a *API) findLocked(typ, id, idProperty string, archived bool) (*Object, bool) {
	if idProperty != "" && idProperty != "hs_object_id" {
		for _, obj := range a.objects[typ] {
			value := obj.Properties[idProperty]
			// HubSpot matches emails ignoring case.
			if (value == id || (idProperty == "email" && value != "" && normalizeEmail(value) == normalizeEmail(id))) && obj.Archived == archived {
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

// checkContactEmailsLocked refuses updates that would give a contact the
// email of another live contact, as checkNewContactsLocked does for creates.
// targets are the contacts the inputs update (nil for one an upsert creates).
func (a *API) checkContactEmailsLocked(inputs []input, idProps []string, targets []*Object, upsert bool) *apiError {
	owner := map[string]string{}
	for _, obj := range a.objects["contacts"] {
		if email := normalizeEmail(obj.Properties["email"]); email != "" && !obj.Archived {
			owner[email] = obj.ID
		}
	}
	inBatch := map[string]bool{}
	for i, in := range inputs {
		raw, set := in.Properties["email"]
		email := normalizeEmail(stringify(raw))
		if !set && upsert && targets[i] == nil && idProps[i] == "email" {
			email = normalizeEmail(string(in.ID)) // the contact the upsert creates
		}
		if email == "" {
			continue
		}
		if id, ok := owner[email]; ok && (targets[i] == nil || targets[i].ID != id) {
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

// assocBatchLimits are the v4 batch endpoints' input limits; archive counts
// distinct from ids
// (https://developers.hubspot.com/docs/api-reference/crm-associations-v4/guide).
var assocBatchLimits = map[string]int{"read": 1000, "create": 2000, "archive": 100, "labels/archive": 100}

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
	inputs := len(req.Inputs)
	if op == "archive" {
		froms := map[flexID]bool{}
		for _, in := range req.Inputs {
			froms[in.From.ID] = true
		}
		inputs = len(froms)
	}
	if limit, ok := assocBatchLimits[op]; ok && inputs > limit {
		validation(w, fmt.Sprintf("Batch input limit exceeded: %s accepts at most %d inputs, got %d", op, limit, inputs))
		return
	}
	fromType, toType := normalizeType(rawFrom), normalizeType(rawTo)
	started := now()
	results := []map[string]any{}
	var errs []map[string]any
	a.mu.Lock()
	if op == "create" {
		// A create sets the labels between a pair to the ones the request
		// gives it, so inputs naming the same pair add up.
		type objectPair struct{ from, to string }
		var order []objectPair
		types := map[objectPair][]AssociationType{}
		for _, in := range req.Inputs {
			for _, toID := range targetIDs(in.To) {
				p := objectPair{string(in.From.ID), toID}
				if _, seen := types[p]; !seen {
					order = append(order, p)
				}
				types[p] = mergeTypes(types[p], in.Types)
			}
		}
		for _, p := range order {
			a.associateLocked(fromType, p.from, toType, p.to, types[p], true)
		}
	}
	for _, in := range req.Inputs {
		fromID := string(in.From.ID)
		for _, toID := range targetIDs(in.To) {
			switch op {
			case "create":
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
// object.
func (a *API) linksLocked(assoc *Association, typ, id, otherType, otherID string) (match, reversed bool) {
	target := assoc.ToType
	if target == "" {
		target = a.typeOfLocked(assoc.ToID)
	}
	if assoc.FromType == typ && assoc.FromID == id && (otherID == "" || assoc.ToID == otherID) && a.targetMayBeLocked(assoc, target, otherType, otherID != "") {
		return true, false
	}
	if assoc.FromType == otherType && assoc.ToID == id && (otherID == "" || assoc.FromID == otherID) && a.targetMayBeLocked(assoc, target, typ, true) {
		return true, true
	}
	return false, false
}

// targetMayBeLocked reports whether assoc's target, of type target ("" when
// unknown), can be of type want ("" for any). A call naming the target's id
// may be about a target of unknown type, whatever type it says; a listing
// gets one only for a pair HubSpot (or localaws.json) defines no types for,
// so it never shows up among a deal's contacts, say.
func (a *API) targetMayBeLocked(assoc *Association, target, want string, named bool) bool {
	switch {
	case want == "":
		return true
	case target != "":
		return target == want
	case named:
		return true
	}
	_, defined := a.defaults[pair{assoc.FromType, want}]
	return !defined
}

// learnType records an association's target type once a call naming both
// objects and their types (an associate or a removal) matches it. Listings
// never teach it: they do not match an unknown target to a defined pair.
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

// associateLocked adds types to the association between two objects, making
// it if need be. replace sets the labels to types instead, as the v4 create
// endpoints do ("Update record association labels" in
// https://developers.hubspot.com/docs/api-reference/latest/crm/associations/associate-records/guide);
// the unlabelled type stays either way.
func (a *API) associateLocked(fromType, fromID, toType, toID string, types []AssociationType, replace bool) {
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
		kept := assoc.Types
		if replace {
			kept = nil // withDefaultLocked puts the unlabelled type back
		}
		assoc.Types = a.withDefaultLocked(mergeTypes(kept, types), assoc)
		a.noteAssociationLocked(AssociationCreated, assoc)
		return
	}
	assoc := Association{FromType: fromType, FromID: fromID, ToType: toType, ToID: toID}
	assoc.Types = a.withDefaultLocked(mergeTypes(nil, types), &assoc)
	a.associations = append(a.associations, assoc)
	a.noteAssociationLocked(AssociationCreated, &assoc)
}

// associateDefaultLocked makes the pair's unlabelled association and answers
// with HubSpot's PublicDefaultAssociation.
func (a *API) associateDefaultLocked(fromType, fromID, toType, toID string) map[string]any {
	result := map[string]any{"from": map[string]any{"id": fromID}, "to": map[string]any{"id": toID}}
	p := pair{fromType, toType}
	id, ok := a.defaults[p]
	if !ok {
		logx.Warnf("hubspot", "no default association type for %s/%s; add it to hubspot.associationTypes in localaws.json", fromType, toType)
		a.associateLocked(fromType, fromID, toType, toID, nil, false)
		return result
	}
	spec := AssociationType{Category: defaultCategory(p), TypeID: id}
	a.associateLocked(fromType, fromID, toType, toID, []AssociationType{spec}, false)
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
			// Removing a label leaves the unlabelled association; removing the
			// unlabelled type removes the labels with it
			// (https://developers.hubspot.com/docs/api-reference/legacy/crm/associations/associate-records/batch/delete-association-labels).
			assoc.Types = removeTypes(a.withDefaultLocked(assoc.Types, &assoc), gone)
			if p, ok := a.pairLocked(&assoc); ok && hasType(gone, a.defaults[p]) {
				assoc.Types = nil
			}
		}
		if match {
			left := assoc
			if types == nil {
				left.Types = nil
			}
			a.noteAssociationLocked(AssociationRemoved, &left)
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
	p, ok := a.pairLocked(assoc)
	if !ok {
		return types
	}
	return a.withDefault(types, p)
}

// pairLocked is the object types assoc links, once its target's is known,
// when they have an unlabelled type.
func (a *API) pairLocked(assoc *Association) (pair, bool) {
	target := assoc.ToType
	if target == "" {
		target = a.typeOfLocked(assoc.ToID)
	}
	p := pair{assoc.FromType, target}
	_, ok := a.defaults[p]
	return p, ok && target != ""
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

// Types match on id alone: between two object types an id means one thing.
// (Across pairs it need not: 186 is HubSpot's company-to-email type and can
// also be a portal's custom-object type.)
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
		if obj, ok := a.objects[toType][other]; ok && obj.Archived {
			continue // left from before archiving dropped associations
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

// associationPage serves getPage, which pages 500 associations at a time
// (https://developers.hubspot.com/docs/api-reference/legacy/crm/associations/associate-records/get-associations).
func (a *API) associationPage(w http.ResponseWriter, r *http.Request, fromType, fromID, toType string) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 500)
	if limit < 1 || limit > 500 {
		limit = 500
	}
	a.mu.Lock()
	links := a.linksFromLocked(fromType, fromID, toType)
	a.mu.Unlock()
	after := min(max(atoiDefault(r.URL.Query().Get("after"), 0), 0), len(links))
	end := min(after+limit, len(links))
	resp := map[string]any{"results": a.renderLinks(links[after:end])}
	if end < len(links) {
		resp["paging"] = nextPage(end)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) list(w http.ResponseWriter, r *http.Request, typ string) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 10)
	if limit < 1 {
		limit = 10
	}
	after := max(atoiDefault(r.URL.Query().Get("after"), 0), 0)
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
		return copyObject(a.create(typ, input{ID: flexID(id), Properties: props}))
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
		"formField": true, "calculated": false, "externalOptions": false, "hasUniqueValue": false, "archived": false,
	})
}

type filter struct {
	PropertyName string `json:"propertyName"`
	Operator     string `json:"operator"`
	Value        any    `json:"value"`
	HighValue    any    `json:"highValue"`
	Values       []any  `json:"values"`
}

type filterGroup struct {
	Filters []filter `json:"filters"`
}

var operators = []string{"EQ", "NEQ", "LT", "LTE", "GT", "GTE", "BETWEEN", "IN", "NOT_IN", "HAS_PROPERTY", "NOT_HAS_PROPERTY", "CONTAINS_TOKEN", "NOT_CONTAINS_TOKEN"}

// The search guide's limits
// (https://developers.hubspot.com/docs/api-reference/search/guide).
const (
	maxSearchBody    = 3000
	maxFilterGroups  = 5
	maxGroupFilters  = 6
	maxFilters       = 18
	maxSearchLimit   = 200
	maxSearchResults = 10000
)

func (a *API) search(w http.ResponseWriter, typ string, body []byte) {
	if len(body) > maxSearchBody {
		validation(w, fmt.Sprintf("The search request is %d characters long; at most %d are allowed.", len(body), maxSearchBody))
		return
	}
	var req struct {
		FilterGroups []filterGroup     `json:"filterGroups"`
		Sorts        []json.RawMessage `json:"sorts"`
		Properties   []string          `json:"properties"`
		Limit        int               `json:"limit"`
		After        json.RawMessage   `json:"after"`
		Query        string            `json:"query"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		validation(w, err.Error())
		return
	}
	if req.Limit <= 0 {
		req.Limit = 10
	}
	if req.Limit > maxSearchLimit {
		validation(w, fmt.Sprintf("limit must be at most %d", maxSearchLimit))
		return
	}
	if message := checkFilterGroups(req.FilterGroups); message != "" {
		validation(w, message)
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
	after := max(atoiDefault(afterStr, 0), 0)
	if after >= maxSearchResults {
		validation(w, fmt.Sprintf("Search results are limited to %d; after %d pages beyond them.", maxSearchResults, after))
		return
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
				if !a.matches(typ, obj, f) {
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
	keys := parseSorts(req.Sorts)
	if len(keys) == 0 {
		keys = []sortKey{{prop: "createdate"}} // oldest first, as the guide says
	}
	props := req.Properties
	if len(props) == 0 {
		props = searchDefaults(typ)
	}
	a.mu.Lock()
	all := a.sortedLocked(typ, keys)
	var hits []*Object
	for _, obj := range all {
		if match(obj) {
			hits = append(hits, obj)
		}
	}
	a.mu.Unlock()
	a.page(w, hits, after, req.Limit, props, true)
}

// checkFilterGroups returns why HubSpot would refuse a search's filters, or "".
func checkFilterGroups(groups []filterGroup) string {
	if len(groups) > maxFilterGroups {
		return fmt.Sprintf("A search can have at most %d filterGroups; this one has %d.", maxFilterGroups, len(groups))
	}
	total := 0
	for _, group := range groups {
		if len(group.Filters) > maxGroupFilters {
			return fmt.Sprintf("A filterGroup can have at most %d filters; this one has %d.", maxGroupFilters, len(group.Filters))
		}
		total += len(group.Filters)
		for _, f := range group.Filters {
			if !slices.Contains(operators, f.Operator) {
				return fmt.Sprintf("%q is not a filter operator: use one of %s.", f.Operator, strings.Join(operators, ", "))
			}
		}
	}
	if total > maxFilters {
		return fmt.Sprintf("A search can have at most %d filters in all; this one has %d.", maxFilters, total)
	}
	return ""
}

// page answers one page; after and limit are at least 0 and 1.
func (a *API) page(w http.ResponseWriter, objs []*Object, after, limit int, props []string, withTotal bool) {
	after = min(after, len(objs))
	end := after + min(limit, len(objs)-after)
	results := make([]map[string]any, 0, end-after)
	for _, obj := range objs[after:end] {
		results = append(results, a.view(obj, props))
	}
	resp := map[string]any{"results": results}
	if withTotal {
		resp["total"] = len(objs)
	}
	if end < len(objs) {
		resp["paging"] = nextPage(end)
	}
	writeJSON(w, http.StatusOK, resp)
}

func nextPage(after int) map[string]any {
	cursor := strconv.Itoa(after)
	return map[string]any{"next": map[string]any{"after": cursor, "link": "?after=" + cursor}}
}

type sortKey struct {
	prop string
	desc bool
}

// parseSorts reads a search's sorts: {"propertyName", "direction"} objects,
// or the SDK's strings ("name", "-name" for descending).
func parseSorts(sorts []json.RawMessage) []sortKey {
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
	return keys
}

// sortedLocked returns live objects of a type, by the keys and then by id.
func (a *API) sortedLocked(typ string, keys []sortKey) []*Object {
	var objs []*Object
	for _, obj := range a.objects[typ] {
		if !obj.Archived {
			objs = append(objs, obj)
		}
	}
	keys = append(keys, sortKey{"hs_object_id", false})
	sort.SliceStable(objs, func(i, j int) bool {
		for _, k := range keys {
			c := compare(propertyOf(objs[i], k.prop), propertyOf(objs[j], k.prop), false)
			if c != 0 {
				return (c < 0) != k.desc
			}
		}
		return false
	})
	return objs
}

// propertyOf reads a property, including the id and timestamps, which are
// numbers (dates as epoch milliseconds) to filters and sorts.
func propertyOf(obj *Object, name string) string {
	switch name {
	case "hs_object_id":
		return obj.ID
	case "createdate", "hs_createdate":
		return strconv.FormatInt(obj.CreatedAt.UnixMilli(), 10)
	case "hs_lastmodifieddate", "lastmodifieddate":
		return strconv.FormatInt(obj.UpdatedAt.UnixMilli(), 10)
	}
	return obj.Properties[name]
}

func isSystemProperty(name string) bool {
	switch name {
	case "hs_object_id", "createdate", "hs_createdate", "hs_lastmodifieddate", "lastmodifieddate":
		return true
	}
	return false
}

// compare orders numerically when both sides are numbers or dates (a date
// counts as its epoch milliseconds, which is how filters and the timestamp
// properties give them), otherwise as text, ignoring case unless exact.
func compare(a, b string, exact bool) int {
	x, okA := asNumber(a)
	y, okB := asNumber(b)
	if okA && okB {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	if exact {
		return strings.Compare(a, b)
	}
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

// asNumber reads a number, or a date or datetime (ISO 8601, as HubSpot
// stores date properties) as epoch milliseconds.
func asNumber(s string) (float64, bool) {
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.UnixMilli()), true
		}
	}
	return 0, false
}

// matches applies one filter. Values match ignoring case, except that an
// enumeration matches exactly, and IN and NOT_IN on other properties compare
// the lowercased value with the values as sent, which HubSpot requires to be
// lowercase (search guide, "Filter search results").
func (a *API) matches(typ string, obj *Object, f filter) bool {
	value := propertyOf(obj, f.PropertyName)
	_, has := obj.Properties[f.PropertyName]
	has = has || isSystemProperty(f.PropertyName)
	exact := a.properties[typ+"/"+f.PropertyName].Type == "enumeration"
	want := stringify(f.Value)
	inValues := func() bool {
		v := value
		if !exact {
			v = strings.ToLower(value)
		}
		for _, candidate := range f.Values {
			if compare(v, stringify(candidate), true) == 0 {
				return true
			}
		}
		return false
	}
	token := func() bool {
		if exact {
			return wildcard(want, value)
		}
		return wildcard(strings.ToLower(want), strings.ToLower(value))
	}
	switch f.Operator {
	case "EQ":
		return has && compare(value, want, exact) == 0
	case "NEQ":
		return !has || compare(value, want, exact) != 0
	case "LT":
		return has && compare(value, want, exact) < 0
	case "LTE":
		return has && compare(value, want, exact) <= 0
	case "GT":
		return has && compare(value, want, exact) > 0
	case "GTE":
		return has && compare(value, want, exact) >= 0
	case "BETWEEN":
		return has && compare(value, want, exact) >= 0 && compare(value, stringify(f.HighValue), exact) <= 0
	case "IN":
		return has && inValues()
	case "NOT_IN":
		return !has || !inValues()
	case "HAS_PROPERTY":
		return has && value != ""
	case "NOT_HAS_PROPERTY":
		return !has || value == ""
	case "CONTAINS_TOKEN":
		return has && token()
	case "NOT_CONTAINS_TOKEN":
		return !has || !token()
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
// (null when unset) plus its id and timestamps. nil props is every property;
// an empty list only the id and timestamps.
func (a *API) view(obj *Object, props []string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]any{}
	if props == nil {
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
	created, modified := timestampProperties(obj.Type)
	out["hs_object_id"] = obj.ID
	out[created] = formatTime(obj.CreatedAt)
	out[modified] = formatTime(obj.UpdatedAt)
	view := map[string]any{
		"id":         obj.ID,
		"properties": out,
		"createdAt":  formatTime(obj.CreatedAt),
		"updatedAt":  formatTime(obj.UpdatedAt),
		"archived":   obj.Archived,
	}
	if obj.Archived && obj.ArchivedAt != nil {
		view["archivedAt"] = formatTime(*obj.ArchivedAt)
	}
	return view
}

// timestampProperties names the created and modified properties every
// object comes back with, which differ by type: see the search guide's
// default properties and the custom object guide's examples.
func timestampProperties(typ string) (created, modified string) {
	switch typ {
	case "contacts":
		return "createdate", "lastmodifieddate"
	case "companies", "deals", "tickets":
		return "createdate", "hs_lastmodifieddate"
	}
	return "hs_createdate", "hs_lastmodifieddate" // activities and custom objects
}

// searchDefaults are the properties a search returns when it names none
// (https://developers.hubspot.com/docs/api-reference/search/guide). nil, for
// a type the guide does not list, returns every property.
func searchDefaults(typ string) []string {
	switch typ {
	case "contacts":
		return []string{"firstname", "lastname", "email"}
	case "companies":
		return []string{"name", "domain"}
	case "deals":
		return []string{"dealname", "amount", "closedate", "pipeline", "dealstage"}
	case "tickets":
		return []string{"content", "hs_pipeline", "hs_pipeline_stage", "hs_ticket_category", "hs_ticket_priority", "subject"}
	case "emails", "notes":
		return []string{}
	}
	return nil
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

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

func now() string { return formatTime(time.Now()) }

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
	a.deliver()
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
	body := map[string]any{"status": "error", "message": message, "correlationId": sqs.NewID(), "category": category}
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
