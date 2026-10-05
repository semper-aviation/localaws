package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/semper-aviation/localaws/internal/hubspot"
)

// hubspotEdit names two objects and association types (ids or labels).
type hubspotEdit struct {
	FromType string `json:"fromType"`
	FromID   string `json:"fromId"`
	ToType   string `json:"toType"`
	ToID     string `json:"toId"`
	Types    []any  `json:"types"`
}

func (e hubspotEdit) refs() []string {
	out := make([]string, 0, len(e.Types))
	for _, t := range e.Types {
		out = append(out, fmt.Sprint(t)) // a JSON number prints as 186
	}
	return out
}

// hubspotAPI serves /_localaws/api/hubspot/...: the dashboard's, TUI's and
// CLI's view of the local HubSpot, and their edits as a HubSpot user.
func (s *Server) hubspotAPI(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case path == "/schema":
		writeJSON(w, http.StatusOK, s.HubSpot.Schema())

	case path == "/objects" && r.Method == http.MethodPost:
		var req struct {
			Type       string         `json:"type"`
			ID         string         `json:"id"`
			Properties map[string]any `json:"properties"`
		}
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		obj, err := s.HubSpot.Create(req.Type, strings.TrimSpace(req.ID), req.Properties)
		if err != nil {
			writeHubSpotErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, obj)

	case path == "/objects":
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		objects := []hubspot.Object{}
		for _, o := range s.HubSpot.Objects(r.URL.Query().Get("type")) {
			if q == "" || matchesObject(o, q) {
				objects = append(objects, o)
			}
		}
		writeJSON(w, http.StatusOK, objects)

	case path == "/associations" && r.Method == http.MethodPost:
		var req hubspotEdit
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.HubSpot.Associate(req.FromType, req.FromID, req.ToType, req.ToID, req.refs()); err != nil {
			writeHubSpotErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.HubSpot.Links(req.FromType, req.FromID))

	case path == "/associations/remove" && r.Method == http.MethodPost:
		var req hubspotEdit
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := s.HubSpot.Unassociate(req.FromType, req.FromID, req.ToType, req.ToID, req.refs()); err != nil {
			writeHubSpotErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.HubSpot.Links(req.FromType, req.FromID))

	case strings.HasPrefix(path, "/objects/"):
		typ, rest, _ := strings.Cut(strings.TrimPrefix(path, "/objects/"), "/")
		id, sub, _ := strings.Cut(rest, "/")
		switch {
		case sub == "associations" && r.Method == http.MethodGet:
			writeJSON(w, http.StatusOK, s.HubSpot.Links(typ, id))
		case sub != "":
			writeErr(w, http.StatusNotFound, errNotFound)
		case r.Method == http.MethodPut:
			// Seeding: creates or updates, unchecked, as `hubspot put` always has.
			var props map[string]any
			if err := decode(r, &props); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			writeJSON(w, http.StatusOK, s.HubSpot.Put(typ, id, props))
		case r.Method == http.MethodPatch:
			var req struct {
				Properties map[string]any `json:"properties"`
			}
			if err := decode(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			obj, err := s.HubSpot.Update(typ, id, req.Properties)
			if err != nil {
				writeHubSpotErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, obj)
		case r.Method == http.MethodDelete:
			if err := s.HubSpot.Archive(typ, id); err != nil {
				writeHubSpotErr(w, err)
				return
			}
			obj, _, _ := s.HubSpot.Get(typ, id)
			writeJSON(w, http.StatusOK, obj)
		case r.Method == http.MethodGet:
			obj, assocs, ok := s.HubSpot.Get(typ, id)
			if !ok {
				writeErr(w, http.StatusNotFound, errNotFound)
				return
			}
			if assocs == nil {
				assocs = []hubspot.Association{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"object": obj, "associations": assocs, "links": s.HubSpot.Links(typ, id)})
		default:
			writeErr(w, http.StatusMethodNotAllowed, fmt.Errorf("%s is not allowed here", r.Method))
		}

	default:
		writeErr(w, http.StatusNotFound, errNotFound)
	}
}

// matchesObject reports whether q (lowercase) is in an object's id or any
// of its property values: a name, an email, a deal name.
func matchesObject(o hubspot.Object, q string) bool {
	if strings.Contains(o.ID, q) {
		return true
	}
	for _, v := range o.Properties {
		if strings.Contains(strings.ToLower(v), q) {
			return true
		}
	}
	return false
}

func writeHubSpotErr(w http.ResponseWriter, err error) {
	var e *hubspot.Error
	if errors.As(err, &e) {
		writeErr(w, e.Status, e)
		return
	}
	writeErr(w, http.StatusBadRequest, err)
}
