package tui

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// hubspotTab lists the local HubSpot's objects, one type at a time, and
// edits them as a HubSpot user would.
type hubspotTab struct {
	typ string
	// want is a type an action asked for that the status may not list yet
	// (the first record of a new type): the list switches once it does.
	want string
}

func (t *hubspotTab) name() string  { return "HubSpot" }
func (t *hubspotTab) empty() string { return "No HubSpot objects yet; n creates one." }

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
	types := hubspotTypes(st)
	if t.want != "" && slices.Contains(types, t.want) {
		t.typ, t.want = t.want, ""
	}
	// The list needs a type: keep the one chosen while it exists, else
	// start with deals, the type the code writes most.
	if st != nil && !slices.Contains(types, t.typ) {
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
		value := o.Properties[name]
		if value == "" {
			value = styleMuted.Render("(empty)")
		}
		pairs = append(pairs, name, value)
	}
	d.section(fmt.Sprintf("Properties (%d)", len(o.Properties)), fieldLines(pairs...))
	var lines []string
	for _, l := range rec.Links {
		lines = append(lines, fmt.Sprintf("→ %s %s  %s", l.Type, l.ID, linkName(l))+styleMuted.Render("  "+linkTypesText(l.Types)))
	}
	d.section(fmt.Sprintf("Associations (%d)", len(rec.Links)), strings.Join(lines, "\n"))
	return d.String()
}

func linkName(l hubspotLink) string {
	if !l.Exists {
		return styleMuted.Render("(not in the local HubSpot)")
	}
	return l.Name
}

// linkTypesText shows each type as read from this record, and after a slash
// the same type read back from the other one.
func linkTypesText(types []hubspotLinkType) string {
	parts := make([]string, 0, len(types))
	for _, t := range types {
		part := strconv.Itoa(t.TypeID)
		switch {
		case t.Label != "":
			part += " " + t.Label
		case t.Default:
			part += " unlabelled"
		}
		if t.InverseTypeID != 0 {
			part += fmt.Sprintf(" / %d", t.InverseTypeID)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " · ")
}

func (t *hubspotTab) keys() []action {
	return append([]action{
		{key: key.NewBinding(key.WithKeys("k"), key.WithHelp("k", "next type")), run: t.nextType},
		{key: key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "new record")), run: t.newRecord},
		{key: key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit properties")), onItem: true, run: editRecord},
		{key: key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "associate")), onItem: true, run: associateRecord},
		{key: key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "unassociate")), onItem: true, run: unassociateRecord},
		{key: key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "follow association")), onItem: true, run: t.follow},
		{key: key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "archive")), onItem: true, run: archiveRecord},
		{key: syncKey, run: openSync},
	}, syncKeys()...)
}

func (t *hubspotTab) nextType(m *Model, _ row) tea.Cmd {
	types := hubspotTypes(m.status)
	if len(types) == 0 {
		return m.say("the local HubSpot has no objects yet", true)
	}
	t.typ = types[(slices.Index(types, t.typ)+1)%len(types)]
	return m.filtersChanged()
}

// show lists o's type and opens o, when the HubSpot tab is still showing.
func (t *hubspotTab) show(m *Model, o hubspotObject) tea.Cmd {
	if m.current().view != tabView(t) {
		return nil
	}
	if t.typ != o.Type {
		t.want = o.Type
	}
	return tea.Batch(m.filtersChanged(), m.openDetail(t.open(row{id: o.ID, item: o})))
}

const otherType = "another type…"

// newRecord picks a type, then fills a form with its configured properties.
func (t *hubspotTab) newRecord(m *Model, _ row) tea.Cmd {
	return m.call("loading HubSpot types…", func(c *client) resultMsg {
		schema, err := c.hubspotSchema()
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: "new HubSpot record", then: func(m *Model) tea.Cmd {
			p := &picker{title: "New HubSpot record of which type?", options: append(slices.Clone(schema.Types), otherType)}
			p.cursor = max(slices.Index(p.options, t.typ), 0)
			p.choose = func(m *Model, typ string) tea.Cmd {
				if typ != otherType {
					m.openModal(t.newForm(typ, schema))
					return nil
				}
				m.openModal(newForm("New HubSpot record", "next", func(m *Model, f *form) (tea.Cmd, error) {
					if f.value(0) == "" {
						return nil, errors.New("give the object type, like p12345_flight_legs")
					}
					m.openModal(t.newForm(f.value(0), schema))
					return nil, nil
				}).field("Object type", "", "contacts, deals, p12345_flight_legs…"))
				return nil
			}
			m.openModal(p)
			return nil
		}}
	})
}

func (t *hubspotTab) newForm(typ string, schema hubspotSchema) *form {
	return newForm("New "+typ, "create", func(m *Model, f *form) (tea.Cmd, error) {
		props, err := parseProperties(f.text())
		if err != nil {
			return nil, err
		}
		for k, v := range props {
			if v == "" { // a hint left empty, not a value
				delete(props, k)
			}
		}
		id := f.value(0)
		return m.call("creating a "+typ+" record…", func(c *client) resultMsg {
			o, err := c.hubspotCreate(typ, id, props)
			if err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: fmt.Sprintf("created %s %s", o.Type, o.ID), then: func(m *Model) tea.Cmd { return t.show(m, o) }}
		}), nil
	}).field("ID", "", "empty: the next HubSpot id").
		editor("Properties: one name=value per line (ctrl+s creates)", propertyTemplate(typ, schema, nil))
}

// commonProperties are HubSpot's own properties people set first, offered
// when localaws.json defines none for the type.
var commonProperties = map[string][]string{
	"contacts":  {"email", "firstname", "lastname", "phone"},
	"companies": {"name", "domain"},
	"deals":     {"dealname", "pipeline", "dealstage", "amount", "closedate"},
}

// propertyTemplate is a record's properties as name=value lines, then a line
// for each configured (or common) property it lacks, with its options above.
func propertyTemplate(typ string, schema hubspotSchema, current map[string]string) string {
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(current)) {
		lines = append(lines, name+"="+current[name])
	}
	defs := schema.Properties[typ]
	if len(defs) == 0 {
		for _, name := range commonProperties[typ] {
			defs = append(defs, hubspotProperty{Name: name})
		}
	}
	for _, def := range defs {
		if _, set := current[def.Name]; set {
			continue
		}
		if hint := def.hint(); hint != "" {
			lines = append(lines, "# "+hint)
		}
		lines = append(lines, def.Name+"=")
	}
	return strings.Join(lines, "\n")
}

// hint describes what a property takes: its label and options.
func (p hubspotProperty) hint() string {
	var parts []string
	if p.Label != "" && p.Label != p.Name {
		parts = append(parts, p.Label)
	}
	if len(p.Options) > 0 {
		options := make([]string, len(p.Options))
		for i, o := range p.Options {
			options[i] = o.Value
			if o.Label != "" && o.Label != o.Value {
				options[i] += " (" + o.Label + ")"
			}
		}
		sep := " | "
		if p.FieldType == "checkbox" {
			sep = "; " // several, ;-joined
		}
		parts = append(parts, "one of "+strings.Join(options, sep))
	} else if p.Type == "number" {
		parts = append(parts, "a number")
	}
	if len(parts) == 0 {
		return ""
	}
	return p.Name + ": " + strings.Join(parts, ", ")
}

// parseProperties reads name=value lines, skipping blank and # lines.
func parseProperties(text string) (map[string]string, error) {
	props := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if name = strings.TrimSpace(name); !ok || name == "" {
			return nil, fmt.Errorf("line %d is not name=value: %q", i+1, line)
		}
		props[name] = strings.TrimSpace(value)
	}
	return props, nil
}

// propertyChanges is what turns before into after: changed values, and ""
// (HubSpot's way to clear one) for a property emptied or removed.
func propertyChanges(before, after map[string]string) map[string]string {
	changes := map[string]string{}
	for name, value := range after {
		if before[name] != value {
			changes[name] = value
		}
	}
	for name, value := range before {
		if _, kept := after[name]; !kept && value != "" {
			changes[name] = ""
		}
	}
	return changes
}

func editRecord(m *Model, r row) tea.Cmd {
	o := r.item.(hubspotObject)
	if o.Archived {
		return m.say(o.Type+" "+o.ID+" is archived", true)
	}
	return m.call("loading "+o.Type+" "+o.ID+"…", func(c *client) resultMsg {
		rec, err := c.hubspotObject(o.Type, o.ID)
		if err != nil {
			return resultMsg{err: err}
		}
		schema, err := c.hubspotSchema()
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: "editing " + o.Type + " " + o.ID, then: func(m *Model) tea.Cmd {
			m.openModal(editForm(rec.Object, schema))
			return nil
		}}
	})
}

func editForm(o hubspotObject, schema hubspotSchema) *form {
	return newForm(fmt.Sprintf("Edit %s %s", o.Type, o.ID), "save", func(m *Model, f *form) (tea.Cmd, error) {
		after, err := parseProperties(f.text())
		if err != nil {
			return nil, err
		}
		changes := propertyChanges(o.Properties, after)
		if len(changes) == 0 {
			return nil, errors.New("nothing changed")
		}
		return m.call("updating "+o.Type+" "+o.ID+"…", func(c *client) resultMsg {
			if _, err := c.hubspotUpdate(o.Type, o.ID, changes); err != nil {
				return resultMsg{err: err}
			}
			var set, cleared []string
			for _, name := range slices.Sorted(maps.Keys(changes)) {
				if changes[name] == "" {
					cleared = append(cleared, name)
				} else {
					set = append(set, name)
				}
			}
			text := fmt.Sprintf("updated %s %s", o.Type, o.ID)
			if len(set) > 0 {
				text += ": set " + strings.Join(set, ", ")
			}
			if len(cleared) > 0 {
				text += "; cleared " + strings.Join(cleared, ", ")
			}
			return resultMsg{text: text}
		}), nil
	}).editor("Properties: name=value; an empty value or a removed line clears it (ctrl+s saves)", propertyTemplate(o.Type, schema, o.Properties))
}

func archiveRecord(m *Model, r row) tea.Cmd {
	o := r.item.(hubspotObject)
	if o.Archived {
		return m.say(o.Type+" "+o.ID+" is already archived", true)
	}
	return m.ask(fmt.Sprintf("Archive %s %s? Its associations are removed too.", o.Type, o.ID), func(m *Model) tea.Cmd {
		return m.call("archiving "+o.Type+" "+o.ID+"…", func(c *client) resultMsg {
			if err := c.hubspotArchive(o.Type, o.ID); err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: "archived " + o.Type + " " + o.ID}
		})
	})
}

// associateRecord picks the other record's type, finds it, then picks the
// association type.
func associateRecord(m *Model, r row) tea.Cmd {
	from := r.item.(hubspotObject)
	if from.Archived {
		return m.say(from.Type+" "+from.ID+" is archived", true)
	}
	return m.call("loading HubSpot types…", func(c *client) resultMsg {
		schema, err := c.hubspotSchema()
		if err != nil {
			return resultMsg{err: err}
		}
		return resultMsg{text: "associating " + from.Type + " " + from.ID, then: func(m *Model) tea.Cmd {
			m.openModal(&picker{title: fmt.Sprintf("Associate %s %s with which type?", from.Type, from.ID), options: schema.Types,
				choose: func(m *Model, toType string) tea.Cmd {
					m.openModal(findForm(from, toType, schema))
					return nil
				}})
			return nil
		}}
	})
}

func findForm(from hubspotObject, toType string, schema hubspotSchema) *form {
	return newForm(fmt.Sprintf("Associate %s %s with a %s record", from.Type, from.ID, toType), "find", func(m *Model, f *form) (tea.Cmd, error) {
		q := f.value(0)
		if q == "" {
			return nil, errors.New("give an id, or text to look for")
		}
		return m.call("finding "+toType+"…", func(c *client) resultMsg {
			found, err := c.hubspotSearch(toType, q)
			if err != nil {
				return resultMsg{err: err}
			}
			var live []hubspotObject
			for _, o := range found {
				if o.ID == q && !o.Archived {
					live = []hubspotObject{o} // an exact id wins
					break
				}
				if !o.Archived && !(o.Type == from.Type && o.ID == from.ID) {
					live = append(live, o)
				}
			}
			if len(live) == 0 {
				return resultMsg{err: fmt.Errorf("no live %s record matches %q", toType, q)}
			}
			return resultMsg{text: fmt.Sprintf("%d %s found", len(live), toType), then: func(m *Model) tea.Cmd {
				if len(live) == 1 {
					return chooseAssociationType(m, from, live[0], schema)
				}
				options, byOption := []string{}, map[string]hubspotObject{}
				for _, o := range live[:min(len(live), 15)] {
					option := strings.TrimSpace(o.ID + "  " + summary(o))
					options = append(options, option)
					byOption[option] = o
				}
				m.openModal(&picker{title: fmt.Sprintf("Which %s? (%d found)", toType, len(live)), options: options,
					choose: func(m *Model, option string) tea.Cmd { return chooseAssociationType(m, from, byOption[option], schema) }})
				return nil
			}}
		}), nil
	}).field("Find", "", "an id, or part of a name, email or deal name")
}

const (
	unlabelled    = "unlabelled (the pair's default type)"
	otherAssocRef = "another type id or label…"
)

// chooseAssociationType offers the types localaws knows between the two
// records' types, then associates them.
func chooseAssociationType(m *Model, from, to hubspotObject, schema hubspotSchema) tea.Cmd {
	options, refs := []string{unlabelled}, map[string]string{unlabelled: ""}
	// The pair's own labels first, then labels configured without a pair.
	for _, loose := range []bool{false, true} {
		for _, info := range schema.AssociationTypes {
			fits := info.FromType == from.Type && info.ToType == to.Type
			if info.Default || (!loose && !fits) || (loose && (info.FromType != "" || info.Label == "")) {
				continue
			}
			option := strconv.Itoa(info.TypeID)
			if info.Label != "" {
				option += " " + info.Label
			}
			if loose {
				option += styleMuted.Render("  (any objects)")
			}
			options = append(options, option)
			refs[option] = strconv.Itoa(info.TypeID)
		}
	}
	options = append(options, otherAssocRef)
	associate := func(m *Model, ref string) tea.Cmd {
		var types []string
		if ref != "" {
			types = []string{ref}
		}
		return m.call(fmt.Sprintf("associating %s %s with %s %s…", from.Type, from.ID, to.Type, to.ID), func(c *client) resultMsg {
			links, err := c.hubspotAssociate(false, from.Type, from.ID, to.Type, to.ID, types)
			if err != nil {
				return resultMsg{err: err}
			}
			text := fmt.Sprintf("associated %s %s → %s %s", from.Type, from.ID, to.Type, to.ID)
			for _, l := range links {
				if l.Type == to.Type && l.ID == to.ID {
					text += " (" + linkTypesText(l.Types) + ")"
				}
			}
			return resultMsg{text: text}
		})
	}
	m.openModal(&picker{title: fmt.Sprintf("Association type from %s to %s", from.Type, to.Type), options: options,
		choose: func(m *Model, option string) tea.Cmd {
			if option != otherAssocRef {
				return associate(m, refs[option])
			}
			m.openModal(newForm(fmt.Sprintf("Association type from %s to %s", from.Type, to.Type), "associate", func(m *Model, f *form) (tea.Cmd, error) {
				if f.value(0) == "" {
					return nil, errors.New("give a type id or label")
				}
				return associate(m, f.value(0)), nil
			}).field("Type id or label", "", "as read from "+from.Type))
			return nil
		}})
	return nil
}

// withLinks loads a record's associations, then hands them to next.
func withLinks(m *Model, o hubspotObject, next func(m *Model, links []hubspotLink) tea.Cmd) tea.Cmd {
	return m.call("loading the associations of "+o.Type+" "+o.ID+"…", func(c *client) resultMsg {
		links, err := c.hubspotLinks(o.Type, o.ID)
		if err != nil {
			return resultMsg{err: err}
		}
		if len(links) == 0 {
			return resultMsg{err: fmt.Errorf("%s %s has no associations", o.Type, o.ID)}
		}
		return resultMsg{text: plural(len(links), "association"), then: func(m *Model) tea.Cmd { return next(m, links) }}
	})
}

// pickLink chooses one of links, straight away when there is one.
func pickLink(m *Model, title string, links []hubspotLink, choose func(m *Model, l hubspotLink) tea.Cmd) tea.Cmd {
	if len(links) == 1 {
		return choose(m, links[0])
	}
	options, byOption := []string{}, map[string]hubspotLink{}
	for _, l := range links {
		option := fmt.Sprintf("%s %s  %s  %s", l.Type, l.ID, linkName(l), styleMuted.Render(linkTypesText(l.Types)))
		options = append(options, option)
		byOption[option] = l
	}
	m.openModal(&picker{title: title, options: options, choose: func(m *Model, option string) tea.Cmd { return choose(m, byOption[option]) }})
	return nil
}

func unassociateRecord(m *Model, r row) tea.Cmd {
	from := r.item.(hubspotObject)
	return withLinks(m, from, func(m *Model, links []hubspotLink) tea.Cmd {
		return pickLink(m, "Unassociate "+from.Type+" "+from.ID+" from…", links, func(m *Model, l hubspotLink) tea.Cmd {
			remove := func(m *Model, types []string, what string) tea.Cmd {
				return m.call("removing "+what+"…", func(c *client) resultMsg {
					if _, err := c.hubspotAssociate(true, from.Type, from.ID, l.Type, l.ID, types); err != nil {
						return resultMsg{err: err}
					}
					return resultMsg{text: fmt.Sprintf("removed %s between %s %s and %s %s", what, from.Type, from.ID, l.Type, l.ID)}
				})
			}
			whole := "the whole association"
			options, refs := []string{whole}, map[string]string{}
			for _, t := range l.Types {
				if t.Default {
					continue // removing it removes the association
				}
				option := strings.TrimSpace(fmt.Sprintf("type %d %s", t.TypeID, t.Label))
				options = append(options, option)
				refs[option] = strconv.Itoa(t.TypeID)
			}
			if len(options) == 1 {
				return remove(m, nil, "the association")
			}
			m.openModal(&picker{title: fmt.Sprintf("Remove what between %s %s and %s %s?", from.Type, from.ID, l.Type, l.ID), options: options,
				choose: func(m *Model, option string) tea.Cmd {
					if option == whole {
						return remove(m, nil, "the association")
					}
					return remove(m, []string{refs[option]}, option)
				}})
			return nil
		})
	})
}

// follow opens a record the shown one is associated with.
func (t *hubspotTab) follow(m *Model, r row) tea.Cmd {
	from := r.item.(hubspotObject)
	return withLinks(m, from, func(m *Model, links []hubspotLink) tea.Cmd {
		return pickLink(m, "Follow which association of "+from.Type+" "+from.ID+"?", links, func(m *Model, l hubspotLink) tea.Cmd {
			if !l.Exists {
				return m.say(l.Type+" "+l.ID+" is not in the local HubSpot", true)
			}
			return t.show(m, hubspotObject{ID: l.ID, Type: l.Type})
		})
	})
}

// The wire shapes of the HubSpot editing endpoints (internal/server).

// hubspotLink is a record associated with the one it was read from.
type hubspotLink struct {
	Type   string            `json:"type"`
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Exists bool              `json:"exists"`
	Types  []hubspotLinkType `json:"types"`
}

// hubspotLinkType is an association type read from the record, and back.
type hubspotLinkType struct {
	TypeID        int    `json:"typeId"`
	Label         string `json:"label"`
	Default       bool   `json:"default"`
	InverseTypeID int    `json:"inverseTypeId"`
}

// hubspotSchema is what the forms offer.
type hubspotSchema struct {
	Types            []string                     `json:"types"`
	Properties       map[string][]hubspotProperty `json:"properties"`
	AssociationTypes []hubspotTypeInfo            `json:"associationTypes"`
}

// hubspotProperty is a configured property definition.
type hubspotProperty struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Type      string `json:"type"`
	FieldType string `json:"fieldType"`
	Options   []struct {
		Value string `json:"value"`
		Label string `json:"label"`
	} `json:"options"`
}

// hubspotTypeInfo is an association type localaws knows.
type hubspotTypeInfo struct {
	TypeID   int    `json:"typeId"`
	FromType string `json:"fromType"`
	ToType   string `json:"toType"`
	Label    string `json:"label"`
	Default  bool   `json:"default"`
}

func (c *client) hubspotSchema() (hubspotSchema, error) {
	var out hubspotSchema
	err := c.call(http.MethodGet, "/hubspot/schema", nil, &out, pollTimeout)
	return out, err
}

// hubspotSearch lists a type's objects whose id or a property value
// contains q.
func (c *client) hubspotSearch(typ, q string) ([]hubspotObject, error) {
	var out []hubspotObject
	err := c.call(http.MethodGet, "/hubspot/objects?"+url.Values{"type": {typ}, "q": {q}}.Encode(), nil, &out, pollTimeout)
	return out, err
}

func (c *client) hubspotCreate(typ, id string, props map[string]string) (hubspotObject, error) {
	var out hubspotObject
	body := map[string]any{"type": typ, "id": id, "properties": props}
	err := c.call(http.MethodPost, "/hubspot/objects", body, &out, pollTimeout)
	return out, err
}

func (c *client) hubspotUpdate(typ, id string, props map[string]string) (hubspotObject, error) {
	var out hubspotObject
	err := c.call(http.MethodPatch, hubspotPath(typ, id), map[string]any{"properties": props}, &out, pollTimeout)
	return out, err
}

func (c *client) hubspotArchive(typ, id string) error {
	return c.call(http.MethodDelete, hubspotPath(typ, id), nil, nil, pollTimeout)
}

func (c *client) hubspotLinks(typ, id string) ([]hubspotLink, error) {
	var out []hubspotLink
	err := c.call(http.MethodGet, hubspotPath(typ, id)+"/associations", nil, &out, pollTimeout)
	return out, err
}

// hubspotAssociate adds association types between two records (none: the
// unlabelled one), or with remove takes them away (none: the association).
// It answers the first record's associations.
func (c *client) hubspotAssociate(remove bool, fromType, fromID, toType, toID string, types []string) ([]hubspotLink, error) {
	path := "/hubspot/associations"
	if remove {
		path += "/remove"
	}
	if types == nil {
		types = []string{}
	}
	body := map[string]any{"fromType": fromType, "fromId": fromID, "toType": toType, "toId": toID, "types": types}
	var out []hubspotLink
	err := c.call(http.MethodPost, path, body, &out, pollTimeout)
	return out, err
}

func hubspotPath(typ, id string) string {
	return "/hubspot/objects/" + url.PathEscape(typ) + "/" + url.PathEscape(id)
}
