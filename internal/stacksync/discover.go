package stacksync

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Discovery finds the tables to sync by StackSync's naming convention
// instead of listing them: every table whose name starts with the prefix.
// <prefix>associations_<a>_<b> tables hold associations, the rest objects.
type Discovery struct {
	// Prefix is "prefix" (in public) or "schema.prefix".
	Prefix string
	// Types maps a table's name after the prefix, or an association
	// table's side ("flight_legs" for flight_legs_id), to its object type.
	// Standard objects (deals, contacts, companies, emails, line_items …)
	// need no entry.
	Types map[string]string
	// Properties renames columns of discovered object tables:
	// table → column → property.
	Properties map[string]map[string]string
	// Skip are tables left out.
	Skip []string
}

// standardObjects are HubSpot's own object types, by the names StackSync
// gives their tables and association columns.
var standardObjects = map[string]string{}

// metadataTables mirror HubSpot APIs that are not CRM objects: they are
// seeded rather than synced unless Types names them.
var metadataTables = map[string]bool{}

func init() {
	for _, plural := range []string{"contacts", "companies", "deals", "emails", "line_items", "tickets", "notes", "calls", "meetings", "tasks", "products", "quotes"} {
		standardObjects[plural] = plural
		standardObjects[singular(plural)] = plural
	}
	for _, plural := range []string{"owners", "pipelines", "stages"} {
		metadataTables[plural], metadataTables[singular(plural)] = true, true
	}
}

func singular(name string) string {
	switch {
	case strings.HasSuffix(name, "ies"):
		return strings.TrimSuffix(name, "ies") + "y"
	case strings.HasSuffix(name, "s"):
		return strings.TrimSuffix(name, "s")
	}
	return name
}

func plural(name string) string {
	switch {
	case strings.HasSuffix(name, "s"):
		return name
	case strings.HasSuffix(name, "y"):
		return strings.TrimSuffix(name, "y") + "ies"
	}
	return name + "s"
}

// objectType is the type a table suffix or association side names, and
// why not when there is none.
func (d *Discovery) objectType(name string) (string, string) {
	for _, n := range []string{name, plural(name), singular(name)} {
		if t, ok := d.Types[n]; ok {
			return t, ""
		}
	}
	if metadataTables[name] {
		return "", "HubSpot " + plural(name) + " are not CRM objects: seed the table (add it to hubspot.sync.types to sync it anyway)"
	}
	if t, ok := standardObjects[name]; ok {
		return t, ""
	}
	return "", fmt.Sprintf("no object type for %q: add it to hubspot.sync.types", name)
}

// discovered is what discovery decided for one table.
type discovered struct {
	qualified string
	object    *ObjectTable
	assoc     *AssociationTable
	reason    string // why this direction, or why skipped
}

// discover lists the tables with the prefix and decides each one's type and
// direction: both when one of its triggers writes StackSync's change log, else
// toDatabase. Tables in explicit (configured entries) are left to them.
func discover(ctx context.Context, conn *pgx.Conn, d *Discovery, log *changeLog, logProblem string, explicit map[string]bool) ([]discovered, []TableStatus, error) {
	schema, prefix := splitName(d.Prefix)
	rows, err := conn.Query(ctx, `
		SELECT c.relname, array_agg(a.attname::text ORDER BY a.attnum)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = $1 AND left(c.relname, length($2)) = $2 AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		GROUP BY c.relname ORDER BY c.relname`, schema, prefix)
	if err != nil {
		return nil, nil, err
	}
	type found struct {
		name string
		cols []string
	}
	var tables []found
	var f found
	if _, err := pgx.ForEachRow(rows, []any{&f.name, &f.cols}, func() error {
		tables = append(tables, f)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	logged := map[string]bool{}
	if log != nil {
		// A disabled trigger logs nothing, so it does not count.
		rows, err := conn.Query(ctx, `
			SELECT DISTINCT c.relname FROM pg_trigger tg
			JOIN pg_class c ON c.oid = tg.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_proc p ON p.oid = tg.tgfoid
			WHERE NOT tg.tgisinternal AND tg.tgenabled <> 'D' AND n.nspname = $1 AND strpos(p.prosrc, $2) > 0`, schema, log.name)
		if err != nil {
			return nil, nil, err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, nil, err
		}
		for _, n := range names {
			logged[n] = true
		}
	}

	skip := map[string]bool{}
	for _, s := range d.Skip {
		skip[qualify(s)] = true
	}
	props := map[string]map[string]string{}
	for table, p := range d.Properties {
		props[qualify(table)] = p
	}
	var out []discovered
	var skipped []TableStatus
	seen := map[string]bool{}
	for _, tb := range tables {
		qualified := schema + "." + tb.name
		seen[qualified] = true
		if explicit[qualified] {
			continue
		}
		suffix := strings.TrimPrefix(tb.name, prefix)
		kind, why := "object", ""
		if strings.HasPrefix(suffix, "associations_") {
			kind = "association"
		}
		direction, directionWhy := ToDatabase, "toDatabase: no change-log trigger"
		switch {
		case log == nil:
			directionWhy = "toDatabase: no change log (" + logProblem + ")"
		case logged[tb.name]:
			direction, directionWhy = Both, "both: a trigger writes the change log"
		}
		uuidCol := ""
		for _, c := range tb.cols {
			if strings.HasPrefix(c, "stacksync_record_id_") {
				uuidCol = c
			}
		}
		var entry discovered
		switch {
		case skip[qualified]:
			why = "listed in hubspot.sync.skip"
		case uuidCol == "":
			why = "no stacksync_record_id_* column, so not a StackSync table"
		case kind == "association":
			var sides []string
			for _, c := range tb.cols {
				if strings.HasSuffix(c, "_id") && c != "association_type_id" && c != uuidCol {
					sides = append(sides, c)
				}
			}
			if len(sides) < 2 {
				why = "an association table needs two <object>_id columns"
				break
			}
			from, fromWhy := d.objectType(strings.TrimSuffix(sides[0], "_id"))
			to, toWhy := d.objectType(strings.TrimSuffix(sides[1], "_id"))
			if why = cmp.Or(fromWhy, toWhy); why != "" {
				break
			}
			entry.assoc = &AssociationTable{
				Table: qualified, From: from, To: to, FromColumn: sides[0], ToColumn: sides[1],
				TypeColumn: "association_type_id", LabelColumn: "association_label", Direction: direction,
			}
		case !slices.Contains(tb.cols, "id"):
			why = "no id column (the HubSpot object id)"
		default:
			typ, typeWhy := d.objectType(suffix)
			if why = typeWhy; why != "" {
				break
			}
			entry.object = &ObjectTable{Table: qualified, Type: typ, Properties: props[qualified], Direction: direction}
		}
		if why != "" {
			if metadataTables[suffix] {
				kind = "metadata"
			}
			skipped = append(skipped, TableStatus{Table: qualified, Kind: kind, Direction: "skipped", Source: "discovered", Reason: why})
			continue
		}
		entry.qualified, entry.reason = qualified, directionWhy
		out = append(out, entry)
	}

	// Names in the section that match nothing are mistakes worth showing.
	objects := map[string]bool{}
	for _, e := range out {
		if e.object != nil {
			objects[e.qualified] = true
		}
	}
	for _, table := range sortedKeys(props) {
		if !objects[table] && !explicit[table] {
			skipped = append(skipped, TableStatus{Table: table, Direction: "skipped", Source: "config", Problem: "hubspot.sync.properties names it, but it is not a discovered object table"})
		}
	}
	for _, s := range d.Skip {
		if q := qualify(s); !seen[q] {
			skipped = append(skipped, TableStatus{Table: q, Direction: "skipped", Source: "config", Problem: fmt.Sprintf("hubspot.sync.skip names it, but there is no such table starting %s", d.Prefix)})
		}
	}
	return out, skipped, nil
}

func qualify(name string) string {
	schema, table := splitName(name)
	return schema + "." + table
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
