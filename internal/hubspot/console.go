package hubspot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// This file is what localaws's own UIs (dashboard, TUI, CLI) edit the CRM
// with, acting as a HubSpot user. Every write goes through ServeHTTP, the
// path the code's API calls take, so whatever watches those writes (the
// state file, a sync to the database) sees a hand edit the same way.

// Error is an edit refused, with the HTTP status that fits it.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func errorf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// Link is an object associated with the one it was read from, and the
// association's types as read from that object.
type Link struct {
	Type   string     `json:"type"`
	ID     string     `json:"id"`
	Name   string     `json:"name,omitempty"`
	Exists bool       `json:"exists"`
	Types  []LinkType `json:"types"`
}

// LinkType is one association type, with the same type read from the other
// side when localaws knows it.
type LinkType struct {
	TypeID        int    `json:"typeId"`
	Category      string `json:"category"`
	Label         string `json:"label,omitempty"`
	Default       bool   `json:"default,omitempty"`
	InverseTypeID int    `json:"inverseTypeId,omitempty"`
	InverseLabel  string `json:"inverseLabel,omitempty"`
}

// TypeInfo is an association type localaws knows: HubSpot's built-in ones and
// localaws.json's. FromType and ToType are empty for a label configured
// without its pair.
type TypeInfo struct {
	TypeID        int    `json:"typeId"`
	FromType      string `json:"fromType,omitempty"`
	ToType        string `json:"toType,omitempty"`
	Label         string `json:"label,omitempty"`
	Default       bool   `json:"default,omitempty"`
	Category      string `json:"category"`
	InverseTypeID int    `json:"inverseTypeId,omitempty"`
}

// PropertyInfo is a configured property definition, by name.
type PropertyInfo struct {
	Name string `json:"name"`
	Property
}

// Schema is what a form can offer: object types, property definitions by
// object type, and association types.
type Schema struct {
	Types            []string                  `json:"types"`
	Properties       map[string][]PropertyInfo `json:"properties"`
	AssociationTypes []TypeInfo                `json:"associationTypes"`
}

// Schema lists the object types the CRM holds or localaws.json names, with
// HubSpot's standard ones, and the definitions behind them.
func (a *API) Schema() Schema {
	a.mu.Lock()
	defer a.mu.Unlock()
	types := map[string]bool{}
	for _, t := range standardTypes {
		types[t] = true
	}
	for t := range a.objects {
		types[t] = true
	}
	props := map[string][]PropertyInfo{}
	for key, def := range a.properties {
		typ, name, _ := strings.Cut(key, "/")
		types[typ] = true
		if def.Options == nil {
			def.Options = []Option{}
		}
		props[typ] = append(props[typ], PropertyInfo{Name: name, Property: def})
	}
	for _, list := range props {
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	}
	assocs := []TypeInfo{}
	for id, p := range a.pairs {
		types[p.from], types[p.to] = true, true
		assocs = append(assocs, TypeInfo{TypeID: id, FromType: p.from, ToType: p.to, Label: a.labels[id],
			Default: a.defaults[p] == id, Category: a.categoryLocked(p, id), InverseTypeID: a.inverses[id]})
	}
	for id, label := range a.labels {
		if _, ok := a.pairs[id]; !ok {
			assocs = append(assocs, TypeInfo{TypeID: id, Label: label, Category: "USER_DEFINED", InverseTypeID: a.inverses[id]})
		}
	}
	sort.Slice(assocs, func(i, j int) bool {
		x, y := assocs[i], assocs[j]
		if x.FromType != y.FromType {
			return x.FromType < y.FromType
		}
		if x.ToType != y.ToType {
			return x.ToType < y.ToType
		}
		return x.TypeID < y.TypeID
	})
	return Schema{Types: slices.Sorted(maps.Keys(types)), Properties: props, AssociationTypes: assocs}
}

// categoryLocked is the category HubSpot gives a type between p's objects.
func (a *API) categoryLocked(p pair, id int) string {
	if a.defaults[p] == id {
		return defaultCategory(p)
	}
	for _, t := range builtInTypes {
		if t.typeID == id || t.inverseID == id {
			return "HUBSPOT_DEFINED"
		}
	}
	return "USER_DEFINED"
}

// Create makes an object as POST /crm/v3/objects/{type} does: the same
// property checks, and contacts keep unique emails. An id, when given, must
// be free: it matches a record the local database already points at.
func (a *API) Create(typ, id string, props map[string]any) (Object, error) {
	typ = normalizeType(typ)
	if typ == "" {
		return Object{}, errorf(http.StatusBadRequest, "an object type is required")
	}
	if id != "" {
		if !isNumericID(id) {
			return Object{}, errorf(http.StatusBadRequest, "%q is not a HubSpot id: ids are numbers", id)
		}
		a.mu.Lock()
		_, taken := a.objects[typ][id]
		a.mu.Unlock()
		if taken {
			return Object{}, errorf(http.StatusConflict, "%s %s already exists", typ, id)
		}
	}
	body := map[string]any{"properties": props}
	if id != "" {
		body["id"] = id
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := a.serve(http.MethodPost, "/crm/v3/objects/"+url.PathEscape(typ), body, &out); err != nil {
		return Object{}, err
	}
	obj, _, _ := a.Get(typ, out.ID)
	return obj, nil
}

// Update sets properties as PATCH /crm/v3/objects/{type}/{id} does; "" clears
// one, as in HubSpot. Unlike that call it never makes the object up.
func (a *API) Update(typ, id string, props map[string]any) (Object, error) {
	typ = normalizeType(typ)
	if err := a.mustExist(typ, id); err != nil {
		return Object{}, err
	}
	if err := a.serve(http.MethodPatch, objectPath(typ, id), map[string]any{"properties": props}, nil); err != nil {
		return Object{}, err
	}
	obj, _, _ := a.Get(typ, id)
	return obj, nil
}

// Archive archives a live object, and its associations, as DELETE
// /crm/v3/objects/{type}/{id} does.
func (a *API) Archive(typ, id string) error {
	typ = normalizeType(typ)
	if err := a.mustExist(typ, id); err != nil {
		return err
	}
	return a.serve(http.MethodDelete, objectPath(typ, id), nil, nil)
}

// Associate adds association types between two live objects, keeping the
// ones they have; no types makes the pair's unlabelled association. A type
// is an id or a label, as read from the first object.
func (a *API) Associate(fromType, fromID, toType, toID string, refs []string) error {
	fromType, toType = normalizeType(fromType), normalizeType(toType)
	if err := a.mustExist(fromType, fromID); err != nil {
		return err
	}
	if err := a.mustExist(toType, toID); err != nil {
		return err
	}
	types, err := a.resolveTypes(fromType, toType, refs)
	if err != nil {
		return err
	}
	target := url.PathEscape(toType) + "/" + url.PathEscape(toID)
	if len(types) == 0 {
		return a.serve(http.MethodPut, associationsPath(fromType, fromID)+"/default/"+target, nil, nil)
	}
	// The v4 PUT sets the labels to the ones it is sent.
	a.mu.Lock()
	current := a.typesBetweenLocked(fromType, fromID, toType, toID)
	a.mu.Unlock()
	return a.serve(http.MethodPut, associationsPath(fromType, fromID)+"/"+target, mergeTypes(current, types), nil)
}

// Unassociate removes association types between two objects, or with none
// the association itself, as the v4 labels/archive and DELETE calls do.
func (a *API) Unassociate(fromType, fromID, toType, toID string, refs []string) error {
	fromType, toType = normalizeType(fromType), normalizeType(toType)
	types, err := a.resolveTypes(fromType, toType, refs)
	if err != nil {
		return err
	}
	a.mu.Lock()
	current := a.typesBetweenLocked(fromType, fromID, toType, toID)
	a.mu.Unlock()
	if current == nil {
		return errorf(http.StatusNotFound, "%s %s is not associated with %s %s", fromType, fromID, toType, toID)
	}
	if len(types) == 0 {
		return a.serve(http.MethodDelete, associationsPath(fromType, fromID)+"/"+url.PathEscape(toType)+"/"+url.PathEscape(toID), nil, nil)
	}
	for _, t := range types {
		if !hasType(current, t.TypeID) {
			return errorf(http.StatusNotFound, "%s %s and %s %s have no association type %d", fromType, fromID, toType, toID, t.TypeID)
		}
	}
	body := map[string]any{"inputs": []map[string]any{{"from": map[string]string{"id": fromID}, "to": map[string]string{"id": toID}, "types": types}}}
	return a.serve(http.MethodPost, "/crm/v4/associations/"+url.PathEscape(fromType)+"/"+url.PathEscape(toType)+"/batch/labels/archive", body, nil)
}

// typesBetweenLocked is the association's types as read from the first
// object, or nil when the two are not associated.
func (a *API) typesBetweenLocked(fromType, fromID, toType, toID string) []AssociationType {
	for _, l := range a.linksFromLocked(fromType, fromID, toType) {
		if l.id == toID {
			if l.types == nil {
				return []AssociationType{}
			}
			return l.types
		}
	}
	return nil
}

// Links lists every object associated with one, of any type, with the
// association's types read both ways.
func (a *API) Links(typ, id string) []Link {
	typ = normalizeType(typ)
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []Link{}
	for _, assoc := range a.associations {
		target := assoc.ToType
		if target == "" {
			target = a.typeOfLocked(assoc.ToID)
		}
		var otherType, otherID string
		var here []AssociationType
		switch {
		case assoc.FromType == typ && assoc.FromID == id:
			otherType, otherID, here = target, assoc.ToID, assoc.Types
		case assoc.ToID == id && (target == typ || target == ""):
			otherType, otherID, here = assoc.FromType, assoc.FromID, a.invert(assoc.Types)
		default:
			continue
		}
		obj, exists := a.objects[otherType][otherID]
		if exists && obj.Archived {
			continue // left from before archiving dropped associations
		}
		if otherType != "" {
			here = a.withDefault(here, pair{typ, otherType})
		}
		i := slices.IndexFunc(out, func(l Link) bool { return l.Type == otherType && l.ID == otherID })
		if i < 0 {
			link := Link{Type: otherType, ID: otherID, Exists: exists, Types: []LinkType{}}
			if exists {
				link.Name = displayName(obj.Properties)
			}
			out = append(out, link)
			i = len(out) - 1
		}
		p := pair{typ, otherType}
		for _, t := range here {
			if slices.ContainsFunc(out[i].Types, func(l LinkType) bool { return l.TypeID == t.TypeID }) {
				continue
			}
			lt := LinkType{TypeID: t.TypeID, Category: t.Category, Label: a.labels[t.TypeID], Default: a.defaults[p] == t.TypeID}
			if inverse, ok := a.inverses[t.TypeID]; ok {
				lt.InverseTypeID, lt.InverseLabel = inverse, a.labels[inverse]
			}
			out[i].Types = append(out[i].Types, lt)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// resolveTypes reads association types given as ids or labels, as read from
// fromType to toType.
func (a *API) resolveTypes(fromType, toType string, refs []string) ([]AssociationType, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	want := pair{fromType, toType}
	var out []AssociationType
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		id, err := strconv.Atoi(ref)
		if err == nil {
			if p, known := a.pairs[id]; known && p != want {
				hint := ""
				if inverse, ok := a.inverses[id]; ok && a.pairs[inverse] == want {
					hint = fmt.Sprintf("; read from %s it is %d", fromType, inverse)
				}
				return nil, errorf(http.StatusBadRequest, "association type %d links %s to %s, not %s to %s%s", id, p.from, p.to, fromType, toType, hint)
			}
		} else if id, err = a.labelledLocked(want, ref); err != nil {
			return nil, err
		}
		out = mergeTypes(out, []AssociationType{{Category: a.categoryLocked(want, id), TypeID: id}})
	}
	return out, nil
}

// labelledLocked finds the type with a label between p's objects, falling
// back to a label configured without its pair.
func (a *API) labelledLocked(p pair, label string) (int, error) {
	var exact, loose []int
	for id, l := range a.labels {
		if !strings.EqualFold(l, label) {
			continue
		}
		if got, known := a.pairs[id]; !known {
			loose = append(loose, id)
		} else if got == p {
			exact = append(exact, id)
		}
	}
	sort.Ints(exact)
	sort.Ints(loose)
	switch {
	case len(exact) == 1:
		return exact[0], nil
	case len(exact) == 0 && len(loose) == 1:
		return loose[0], nil
	case len(exact)+len(loose) > 1:
		return 0, errorf(http.StatusBadRequest, "more than one association type is labelled %q (%s); give its id", label, joinInts(append(exact, loose...)))
	}
	return 0, errorf(http.StatusBadRequest, "no association type from %s to %s is labelled %q; give its id, or add the label to hubspot.associationLabels in localaws.json", p.from, p.to, label)
}

func (a *API) mustExist(typ, id string) error {
	if _, ok := a.find(typ, id, "", false); !ok {
		return errorf(http.StatusNotFound, "no live %s %s in the local HubSpot", typ, id)
	}
	return nil
}

// serve sends one request through ServeHTTP and decodes a 2xx answer into
// out, or returns HubSpot's error.
func (a *API) serve(method, path string, body, out any) error {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, "/_hubspot"+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		var e struct {
			Message string        `json:"message"`
			Errors  []errorDetail `json:"errors"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		message := e.Message
		if len(e.Errors) > 0 {
			var parts []string
			for _, d := range e.Errors {
				parts = append(parts, d.Message)
			}
			message = strings.Join(parts, "; ")
		}
		return &Error{Status: rec.Code, Message: message}
	}
	if out != nil {
		return json.Unmarshal(rec.Body.Bytes(), out)
	}
	return nil
}

func objectPath(typ, id string) string {
	return "/crm/v3/objects/" + url.PathEscape(typ) + "/" + url.PathEscape(id)
}

func associationsPath(typ, id string) string {
	return "/crm/v4/objects/" + url.PathEscape(typ) + "/" + url.PathEscape(id) + "/associations"
}

func isNumericID(id string) bool {
	_, err := strconv.ParseInt(id, 10, 64)
	return err == nil && !strings.HasPrefix(id, "-") && !strings.HasPrefix(id, "+")
}

func joinInts(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ", ")
}

// displayName is what identifies an object to a person, whichever of the
// usual properties it has.
func displayName(p map[string]string) string {
	for _, v := range []string{p["dealname"], p["name"], strings.TrimSpace(p["firstname"] + " " + p["lastname"]), p["email"], p["subject"], p["hs_email_subject"], p["domain"]} {
		if v != "" {
			return v
		}
	}
	return ""
}
