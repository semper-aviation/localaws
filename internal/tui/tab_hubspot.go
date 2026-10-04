package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// hubspotTab lists the local HubSpot's objects, one type at a time.
type hubspotTab struct{ typ string }

func (t *hubspotTab) name() string  { return "HubSpot" }
func (t *hubspotTab) empty() string { return "No HubSpot objects yet." }

func (t *hubspotTab) columns() []column {
	return []column{
		{title: "ID", width: 12, flex: 1},
		{title: "Summary", width: 24, flex: 5},
		{title: "Updated", width: 12},
	}
}

func (t *hubspotTab) caption(st *serverStatus) string {
	if t.typ == "" || st == nil {
		return ""
	}
	return fmt.Sprintf("type %s (%d)", t.typ, st.HubSpotTypes[t.typ])
}

// hubspotTypes are the object types the local HubSpot holds, sorted.
func hubspotTypes(st *serverStatus) []string {
	if st == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(st.HubSpotTypes))
}

func (t *hubspotTab) fetch(st *serverStatus) func(*client) ([]row, error) {
	// The list needs a type: keep the one chosen while it exists, else
	// start with deals, the type the code writes most.
	if types := hubspotTypes(st); st != nil && !slices.Contains(types, t.typ) {
		t.typ = ""
		if slices.Contains(types, "deals") {
			t.typ = "deals"
		} else if len(types) > 0 {
			t.typ = types[0]
		}
	}
	typ := t.typ
	return func(c *client) ([]row, error) {
		if typ == "" {
			return nil, nil
		}
		objects, err := c.hubspotObjects(typ)
		if err != nil {
			return nil, err
		}
		rows := make([]row, len(objects))
		for i, o := range objects {
			rows[i] = row{id: o.ID, item: o, cells: []string{o.ID, summary(o), clock(o.UpdatedAt)}}
		}
		return rows, nil
	}
}

// summary is an object's identifying properties, whichever it has.
func summary(o hubspotObject) string {
	p := o.Properties
	var parts []string
	for _, v := range []string{p["dealname"], p["name"], strings.TrimSpace(p["firstname"] + " " + p["lastname"]), p["email"], p["subject"]} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	if o.Archived {
		parts = append(parts, "(archived)")
	}
	return strings.Join(parts, " · ")
}

func (t *hubspotTab) open(r row) *detail {
	o := r.item.(hubspotObject)
	return &detail{title: o.Type + "  " + o.ID, row: r, load: func(c *client) (string, error) {
		rec, err := c.hubspotObject(o.Type, o.ID)
		if err != nil {
			return "", err
		}
		return renderHubSpot(rec), nil
	}}
}

func renderHubSpot(rec hubspotRecord) string {
	o := rec.Object
	var d doc
	archived := ""
	if o.Archived {
		archived = "yes"
	}
	d.fields("ID", o.ID, "Type", o.Type, "Created", stamp(o.CreatedAt), "Updated", stamp(o.UpdatedAt), "Archived", archived)
	var pairs []string
	for _, name := range slices.Sorted(maps.Keys(o.Properties)) {
		pairs = append(pairs, name, o.Properties[name])
	}
	d.section(fmt.Sprintf("Properties (%d)", len(o.Properties)), fieldLines(pairs...))
	var lines []string
	for _, a := range rec.Associations {
		var labels []string
		for _, typ := range a.Types {
			labels = append(labels, fmt.Sprintf("%s %d", typ.Category, typ.TypeID))
		}
		lines = append(lines, fmt.Sprintf("%s %s → %s %s", a.FromType, a.FromID, a.ToType, a.ToID)+styleMuted.Render("  "+strings.Join(labels, ", ")))
	}
	d.section(fmt.Sprintf("Associations (%d)", len(rec.Associations)), strings.Join(lines, "\n"))
	return d.String()
}

func (t *hubspotTab) keys() []action {
	return []action{
		{key: key.NewBinding(key.WithKeys("k"), key.WithHelp("k", "next type")), run: t.nextType},
	}
}

func (t *hubspotTab) nextType(m *Model, _ row) tea.Cmd {
	types := hubspotTypes(m.status)
	if len(types) == 0 {
		return m.say("the local HubSpot has no objects yet", true)
	}
	t.typ = types[(slices.Index(types, t.typ)+1)%len(types)]
	return m.filtersChanged()
}
