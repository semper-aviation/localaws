package stacksync

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/hubspot"
)

// column is one column of a synced table.
type column struct {
	name     string
	typeName string // format_type, without length or precision
	kind     kind
}

// table is a configured table as the database has it.
type table struct {
	schema, name string
	direction    Direction
	// object tables
	objectType string
	propToCol  map[string]string
	colToProp  map[string]string
	skip       map[string]bool
	// association tables
	assoc *AssociationTable

	uuidCol string
	cols    map[string]column
	order   []string // columns in table order
	// problem is why the table is not synced; empty when it is.
	problem string
	// source is "config" or "discovered"; reason is why discovery chose
	// its direction.
	source, reason string
}

func (t *table) qualified() string { return t.schema + "." + t.name }

func (t *table) ident() string { return pgx.Identifier{t.schema, t.name}.Sanitize() }

func (t *table) isAssociation() bool { return t.assoc != nil }

// cast is the SQL that turns parameter n, sent as text, into col's type.
func (t *table) cast(n int, col string) string {
	return fmt.Sprintf("$%d::text::%s", n, t.cols[col].typeName)
}

// splitName reads "schema.table", or "table" in public.
func splitName(name string) (string, string) {
	if schema, table, ok := strings.Cut(name, "."); ok {
		return schema, table
	}
	return "public", name
}

// changeLog is StackSync's change-log table.
type changeLog struct {
	schema, name string
}

func (c changeLog) qualified() string { return c.schema + "." + c.name }

func (c changeLog) ident() string { return pgx.Identifier{c.schema, c.name}.Sanitize() }

// schemaInfo is the configured tables as found in the database.
type schemaInfo struct {
	tables []*table
	log    *changeLog // nil when there is none to read
	// logProblem is why log is nil.
	logProblem string
	// skipped are the tables discovery left out, and why.
	skipped []TableStatus
}

func (sc *schemaInfo) table(qualified string) *table {
	for _, t := range sc.tables {
		if t.qualified() == qualified {
			return t
		}
	}
	return nil
}

// resolve reads the configured tables' columns and checks the config against
// them. A table it cannot use gets a problem and is left out; only a failed
// query is an error.
func resolve(ctx context.Context, conn *pgx.Conn, cfg Config) (*schemaInfo, error) {
	sc := &schemaInfo{}
	if err := findChangeLog(ctx, conn, cfg.ChangeLog, sc); err != nil {
		return nil, err
	}
	source := map[string]string{}
	reason := map[string]string{}
	if cfg.Discover != nil {
		explicit := map[string]bool{}
		for _, o := range cfg.Objects {
			explicit[qualify(o.Table)] = true
		}
		for _, a := range cfg.Associations {
			explicit[qualify(a.Table)] = true
		}
		found, skipped, err := discover(ctx, conn, cfg.Discover, sc.log, sc.logProblem, explicit)
		if err != nil {
			return nil, err
		}
		sc.skipped = skipped
		cfg.Objects, cfg.Associations = slices.Clone(cfg.Objects), slices.Clone(cfg.Associations)
		for _, f := range found {
			source[f.qualified], reason[f.qualified] = "discovered", f.reason
			if f.object != nil {
				cfg.Objects = append(cfg.Objects, *f.object)
			} else {
				cfg.Associations = append(cfg.Associations, *f.assoc)
			}
		}
	}
	for _, o := range cfg.Objects {
		t := &table{direction: o.Direction, objectType: hubspot.NormalizeType(o.Type), propToCol: map[string]string{}, colToProp: map[string]string{}, skip: map[string]bool{}}
		t.schema, t.name = splitName(o.Table)
		t.source, t.reason = cmp.Or(source[t.qualified()], "config"), reason[t.qualified()]
		if err := readColumns(ctx, conn, t); err != nil {
			return nil, err
		}
		if t.problem == "" {
			t.problem = checkObjectTable(t, o)
		}
		sc.tables = append(sc.tables, t)
	}
	for i := range cfg.Associations {
		a := cfg.Associations[i]
		a.From, a.To = hubspot.NormalizeType(a.From), hubspot.NormalizeType(a.To)
		t := &table{direction: a.Direction, assoc: &a}
		t.schema, t.name = splitName(a.Table)
		t.source, t.reason = cmp.Or(source[t.qualified()], "config"), reason[t.qualified()]
		if err := readColumns(ctx, conn, t); err != nil {
			return nil, err
		}
		if t.problem == "" {
			for _, c := range []struct{ what, name string }{{"fromColumn", a.FromColumn}, {"toColumn", a.ToColumn}, {"typeColumn", a.TypeColumn}, {"labelColumn", a.LabelColumn}} {
				if _, ok := t.cols[c.name]; !ok {
					t.problem = fmt.Sprintf("its %s %s is not a column (it has %s)", c.what, c.name, strings.Join(t.order, ", "))
					break
				}
			}
		}
		sc.tables = append(sc.tables, t)
	}
	return sc, nil
}

func readColumns(ctx context.Context, conn *pgx.Conn, t *table) error {
	rows, err := conn.Query(ctx, `
		SELECT a.attname, format_type(a.atttypid, NULL), ty.typcategory::text
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_type ty ON ty.oid = a.atttypid
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p') AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, t.schema, t.name)
	if err != nil {
		return err
	}
	t.cols = map[string]column{}
	for rows.Next() {
		var c column
		var category string
		if err := rows.Scan(&c.name, &c.typeName, &category); err != nil {
			rows.Close()
			return err
		}
		c.kind = kindOf(c.typeName, category)
		t.cols[c.name] = c
		t.order = append(t.order, c.name)
		if strings.HasPrefix(c.name, "stacksync_record_id_") {
			t.uuidCol = c.name
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case len(t.cols) == 0:
		t.problem = "the table does not exist"
	case t.uuidCol == "":
		t.problem = "it has no stacksync_record_id_* column (StackSync's row uuid)"
	}
	return nil
}

func checkObjectTable(t *table, o ObjectTable) string {
	if _, ok := t.cols["id"]; !ok {
		return "it has no id column (the HubSpot object id)"
	}
	var unknown []string
	for col, prop := range o.Properties {
		if _, ok := t.cols[col]; !ok {
			unknown = append(unknown, "properties."+col)
			continue
		}
		t.colToProp[col] = prop
	}
	for _, col := range o.Skip {
		if _, ok := t.cols[col]; !ok {
			unknown = append(unknown, "skip "+col)
		}
		t.skip[col] = true
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Sprintf("%s name no column (it has %s)", strings.Join(unknown, ", "), strings.Join(t.order, ", "))
	}
	for _, col := range t.order {
		if col == "id" || col == t.uuidCol || t.skip[col] {
			continue
		}
		prop, ok := t.colToProp[col]
		if !ok {
			prop = col
			t.colToProp[col] = prop
		}
		t.propToCol[prop] = col
	}
	return ""
}

// column is the column a property is written to: a renamed one, else the
// one of its name, which Postgres truncates to 63 bytes.
func (t *table) column(prop string) (string, bool) {
	if col, ok := t.propToCol[prop]; ok {
		return col, true
	}
	if len(prop) > 63 {
		col, ok := t.propToCol[prop[:63]]
		return col, ok && t.colToProp[col] == prop[:63]
	}
	return "", false
}

var changeLogColumns = []string{"primary_key", "schema_name", "table_name", "operation", "new_val", "timestamp"}

func findChangeLog(ctx context.Context, conn *pgx.Conn, configured string, sc *schemaInfo) error {
	var log changeLog
	if configured != "" {
		log.schema, log.name = splitName(configured)
	} else {
		rows, err := conn.Query(ctx, `
			SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'stacksync_logging' AND c.relname LIKE 'change\_history\_%' AND c.relkind IN ('r', 'p')
			ORDER BY 1`)
		if err != nil {
			return err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(names) != 1 {
			sc.logProblem = fmt.Sprintf("found %d stacksync_logging.change_history_* tables; set hubspot.sync.changeLog", len(names))
			if len(names) > 1 {
				sc.logProblem += " to one of " + strings.Join(names, ", ")
			}
			return nil
		}
		log = changeLog{"stacksync_logging", names[0]}
	}
	rows, err := conn.Query(ctx, `
		SELECT a.attname FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped`, log.schema, log.name)
	if err != nil {
		return err
	}
	have, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(have) == 0 {
		sc.logProblem = fmt.Sprintf("the change log %s does not exist", log.qualified())
		return nil
	}
	for _, col := range changeLogColumns {
		if !slices.Contains(have, col) {
			sc.logProblem = fmt.Sprintf("the change log %s has no %s column", log.qualified(), col)
			return nil
		}
	}
	sc.log = &log
	return nil
}
