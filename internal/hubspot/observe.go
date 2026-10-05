package hubspot

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// ChangeKind is what a Change did.
type ChangeKind string

const (
	ObjectCreated  ChangeKind = "object.created"
	ObjectUpdated  ChangeKind = "object.updated"
	ObjectArchived ChangeKind = "object.archived"
	// AssociationCreated is an association made, or given more labels.
	AssociationCreated ChangeKind = "association.created"
	// AssociationRemoved is an association, or some of its labels, removed.
	AssociationRemoved ChangeKind = "association.removed"
)

// Change is one write to the CRM, reported to observers after it is made:
// by the API, the CLI and dashboard (Put), or a Writer.
type Change struct {
	Kind ChangeKind `json:"kind"`
	// Origin is the Writer's origin; empty for every other write.
	Origin     string `json:"origin,omitempty"`
	ObjectType string `json:"objectType"`
	ObjectID   string `json:"objectId"`
	// Object is the object after the change (object kinds only).
	Object *Object `json:"object,omitempty"`
	// Properties are the names the write set (created, updated).
	Properties []string `json:"properties,omitempty"`
	// ToType and ToID are the associated object; Types are the types left
	// between the two, read from ObjectType's side (none once removed).
	ToType string            `json:"toType,omitempty"`
	ToID   string            `json:"toId,omitempty"`
	Types  []AssociationType `json:"types,omitempty"`
}

// Observe calls fn after every change, in the order the changes were made.
// fn runs on the writer's goroutine, so it must return quickly and must not
// write to the CRM itself (queue the work instead).
func (a *API) Observe(fn func(Change)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.observers = append(a.observers, fn)
}

func (a *API) noteLocked(c Change) {
	if len(a.observers) == 0 {
		return
	}
	c.Origin = a.origin
	a.pending = append(a.pending, c)
}

func (a *API) noteObjectLocked(kind ChangeKind, obj *Object, props map[string]any) {
	if len(a.observers) == 0 {
		return
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	cp := copyObject(obj)
	a.noteLocked(Change{Kind: kind, ObjectType: obj.Type, ObjectID: obj.ID, Object: &cp, Properties: names})
}

// noteAssociationLocked reports an association as it is stored, from its
// From side.
func (a *API) noteAssociationLocked(kind ChangeKind, assoc *Association) {
	if len(a.observers) == 0 {
		return
	}
	target := assoc.ToType
	if target == "" {
		target = a.typeOfLocked(assoc.ToID)
	}
	a.noteLocked(Change{Kind: kind, ObjectType: assoc.FromType, ObjectID: assoc.FromID, ToType: target, ToID: assoc.ToID, Types: slices.Clone(assoc.Types)})
}

// deliver hands the changes noted so far to the observers. deliverMu keeps
// them in order when two writers finish at once.
func (a *API) deliver() {
	a.deliverMu.Lock()
	defer a.deliverMu.Unlock()
	a.mu.Lock()
	pending, observers := a.pending, a.observers
	a.pending = nil
	a.mu.Unlock()
	for _, c := range pending {
		for _, fn := range observers {
			fn(c)
		}
	}
}

// Writer writes to the CRM with its changes tagged with an origin, so an
// observer can tell its own writes from everyone else's. Writes are not
// subject to strict mode, which is about API callers.
type Writer struct {
	api    *API
	origin string
}

// As returns a Writer whose changes carry origin.
func (a *API) As(origin string) Writer { return Writer{api: a, origin: origin} }

func (a *API) lockAs(origin string) {
	a.mu.Lock()
	a.origin = origin
}

func (a *API) unlockAs() {
	a.origin = ""
	a.mu.Unlock()
}

func (e *apiError) Error() string { return e.message }

// Create makes an object with a new id, refusing values HubSpot would.
func (w Writer) Create(typ string, props map[string]any) (Object, error) {
	return w.put(normalizeType(typ), "", props)
}

// Put updates a live object, or creates it with that id.
func (w Writer) Put(typ, id string, props map[string]any) (Object, error) {
	if id == "" {
		return Object{}, fmt.Errorf("an object id is required")
	}
	return w.put(normalizeType(typ), id, props)
}

func (w Writer) put(typ, id string, props map[string]any) (Object, error) {
	a := w.api
	in := input{ID: flexID(id), Properties: props}
	if apiErr := a.checkProperties(typ, []input{in}); apiErr != nil {
		return Object{}, apiErr
	}
	a.lockAs(w.origin)
	target, _ := a.findLocked(typ, id, "", false)
	var apiErr *apiError
	if typ == "contacts" {
		if target == nil {
			apiErr = a.checkNewContactsLocked([]input{in})
		} else {
			apiErr = a.checkContactEmailsLocked([]input{in}, []string{""}, []*Object{target}, false)
		}
	}
	if apiErr != nil {
		a.unlockAs()
		return Object{}, apiErr
	}
	created := target == nil
	if created {
		target = a.createLocked(typ, in)
	} else {
		setProperties(target, props)
		target.UpdatedAt = time.Now().UTC()
		a.noteObjectLocked(ObjectUpdated, target, props)
	}
	out := copyObject(target)
	a.unlockAs()
	a.changed()
	if created {
		logx.Printf("hubspot", "created %s %s (%s)", typ, out.ID, w.origin)
	}
	return out, nil
}

// Archive archives an object and its associations.
func (w Writer) Archive(typ, id string) {
	a := w.api
	a.lockAs(w.origin)
	a.archiveLocked(normalizeType(typ), id)
	a.unlockAs()
	a.changed()
}

// Associate adds types (none: the pair's unlabelled type) to the association
// between two objects, making it if need be.
func (w Writer) Associate(fromType, fromID, toType, toID string, typeIDs []int) {
	a := w.api
	from, to := normalizeType(fromType), normalizeType(toType)
	a.lockAs(w.origin)
	a.associateLocked(from, fromID, to, toID, a.specsLocked(pair{from, to}, typeIDs), false)
	a.unlockAs()
	a.changed()
}

// Unassociate removes types from the association between two objects (none:
// the whole association). As in HubSpot, removing the unlabelled type
// removes the labels with it.
func (w Writer) Unassociate(fromType, fromID, toType, toID string, typeIDs []int) {
	a := w.api
	from, to := normalizeType(fromType), normalizeType(toType)
	a.lockAs(w.origin)
	var types []AssociationType
	if len(typeIDs) > 0 {
		types = a.specsLocked(pair{from, to}, typeIDs)
	}
	a.unassociateLocked(from, fromID, to, toID, types)
	a.unlockAs()
	a.changed()
}

// specsLocked gives type ids their category: HubSpot defines the built-in
// types and the unlabelled ones between standard objects.
func (a *API) specsLocked(p pair, typeIDs []int) []AssociationType {
	out := make([]AssociationType, 0, len(typeIDs))
	for _, id := range typeIDs {
		category := "USER_DEFINED"
		if slices.ContainsFunc(builtInTypes, func(t builtInType) bool { return t.typeID == id || t.inverseID == id }) || a.defaults[p] == id {
			category = defaultCategory(p)
		}
		out = append(out, AssociationType{Category: category, TypeID: id})
	}
	return out
}

// Lookup returns an object, archived or not.
func (a *API) Lookup(typ, id string) (Object, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	obj, ok := a.objects[normalizeType(typ)][id]
	if !ok {
		return Object{}, false
	}
	return copyObject(obj), true
}

// Linked returns the types of the association between two objects, read
// from fromType's side, and whether they are associated at all.
func (a *API) Linked(fromType, fromID, toType, toID string) ([]AssociationType, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.linksFromLocked(normalizeType(fromType), fromID, normalizeType(toType)) {
		if l.id == toID {
			return l.types, true
		}
	}
	return nil, false
}

// Associations lists every association as stored, from its From side, with
// the target's type filled in where it is known.
func (a *API) Associations() []Association {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Association, 0, len(a.associations))
	for _, assoc := range a.associations {
		if assoc.ToType == "" {
			assoc.ToType = a.typeOfLocked(assoc.ToID)
		}
		assoc.Types = slices.Clone(assoc.Types)
		out = append(out, assoc)
	}
	return out
}

// Invert reads association types from the other side.
func (a *API) Invert(types []AssociationType) []AssociationType {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.invert(types)
}

// Label is a type id's label, or "" for an unlabelled type.
func (a *API) Label(typeID int) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.labels[typeID]
}

// AllObjects returns a type's live objects.
func (a *API) AllObjects(typ string) []Object {
	a.mu.Lock()
	defer a.mu.Unlock()
	objs := a.objects[normalizeType(typ)]
	ids := make([]string, 0, len(objs))
	for id, obj := range objs {
		if !obj.Archived {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		x, errX := strconv.ParseInt(ids[i], 10, 64)
		y, errY := strconv.ParseInt(ids[j], 10, 64)
		if errX == nil && errY == nil {
			return x < y
		}
		return ids[i] < ids[j]
	})
	out := make([]Object, 0, len(ids))
	for _, id := range ids {
		out = append(out, copyObject(objs[id]))
	}
	return out
}
