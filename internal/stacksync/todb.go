package stacksync

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/hubspot"
)

const toDatabase = "toDatabase"

// drainToDatabase writes the queued HubSpot changes to the database. A
// change that fails is queued again, merged with any newer one, and retried
// later; only a lost connection ends the session.
func (s *Syncer) drainToDatabase(ctx context.Context, conn *pgx.Conn, sc *schemaInfo) error {
	for _, it := range s.state.take(s.due) {
		var err error
		if it.isObject() {
			err = s.writeObject(ctx, conn, sc, it)
		} else {
			err = s.writePair(ctx, conn, sc, it)
		}
		if err == nil {
			s.succeeded(it.Key)
			continue
		}
		s.state.enqueue(it)
		if connectionLost(ctx, conn, err) {
			return err
		}
		s.fail(toDatabase, it.Key, err)
		s.record(Op{Direction: toDatabase, Action: "write", Object: describe(it), Error: err.Error()})
	}
	return nil
}

func describe(it item) string {
	if it.isObject() {
		return it.Type + " " + it.ID
	}
	return it.FromType + " " + it.FromID + " ↔ " + it.ToType + " " + it.ToID
}

// writeObject writes an object's current state to each table that mirrors
// its type: the row is deleted once the object is archived.
func (s *Syncer) writeObject(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, it item) error {
	obj, ok := s.api.Lookup(it.Type, it.ID)
	for _, t := range sc.tables {
		if t.problem != "" || t.isAssociation() || t.objectType != it.Type || !t.direction.toDatabase() {
			continue
		}
		var err error
		if !ok || obj.Archived {
			err = s.deleteObjectRows(ctx, conn, sc, t, it.ID)
		} else {
			err = s.upsertObjectRow(ctx, conn, sc, t, obj, it)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", t.qualified(), err)
		}
	}
	return nil
}

// assignment is a column and the text to cast to it (nil for NULL).
type assignment struct {
	col   string
	value *string
}

// assignments converts properties to the table's columns, skipping the ones
// it has no column for.
func assignments(t *table, obj hubspot.Object, props []string) ([]assignment, error) {
	sort.Strings(props)
	var out []assignment
	seen := map[string]bool{}
	for _, p := range props {
		col, ok := t.column(p)
		if !ok || seen[col] {
			continue
		}
		seen[col] = true
		v, err := toColumn(t.cols[col].kind, obj.Properties[p])
		if err != nil {
			return nil, fmt.Errorf("property %s (column %s, %s): %w", p, col, t.cols[col].typeName, err)
		}
		out = append(out, assignment{col, v})
	}
	return out, nil
}

func (s *Syncer) upsertObjectRow(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, obj hubspot.Object, it item) error {
	id, err := toColumn(t.cols["id"].kind, obj.ID)
	if err != nil {
		return fmt.Errorf("object id: %w", err)
	}
	all := make([]string, 0, len(obj.Properties))
	for p := range obj.Properties {
		all = append(all, p)
	}
	insert, err := assignments(t, obj, all)
	if err != nil {
		return err
	}
	update := insert
	if !it.Full {
		if update, err = assignments(t, obj, slices.Clone(it.Props)); err != nil {
			return err
		}
	}
	uuidCol := ident(t.uuidCol)
	var written []string
	action := "update"
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+uuidCol+`::text FROM `+t.ident()+` WHERE id = `+t.cast(1, "id")+` FOR UPDATE`, *id)
		if err != nil {
			return err
		}
		uuids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(uuids) == 0 {
			// Inserted with the columns HubSpot has values for; the
			// table's defaults fill the rest (its uuid among them).
			action = "insert"
			cols, values, args := []string{"id"}, []string{t.cast(1, "id")}, []any{*id}
			for _, a := range insert {
				args = append(args, a.value)
				cols = append(cols, ident(a.col))
				values = append(values, t.cast(len(args), a.col))
			}
			var uuid string
			if err := tx.QueryRow(ctx, `INSERT INTO `+t.ident()+` (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(values, ", ")+`) RETURNING `+uuidCol+`::text`, args...).Scan(&uuid); err != nil {
				return err
			}
			written = []string{uuid}
			return suppressEcho(ctx, tx, sc, t, written, nil)
		}
		written = uuids
		if len(update) == 0 {
			action = ""
			return nil
		}
		pending, err := pendingChanges(ctx, tx, sc, t, uuids)
		if err != nil {
			return err
		}
		sets, args := []string{}, []any{uuids}
		for _, a := range update {
			args = append(args, a.value)
			sets = append(sets, ident(a.col)+" = "+t.cast(len(args), a.col))
		}
		if _, err := tx.Exec(ctx, `UPDATE `+t.ident()+` SET `+strings.Join(sets, ", ")+` WHERE `+uuidCol+` = ANY($1::uuid[])`, args...); err != nil {
			return err
		}
		return suppressEcho(ctx, tx, sc, t, uuids, pending)
	})
	if err != nil {
		return err
	}
	for _, uuid := range written {
		s.state.setObjectID(t.qualified(), uuid, obj.ID)
	}
	if action != "" {
		s.record(Op{Direction: toDatabase, Table: t.qualified(), Action: action, Object: obj.Type + " " + obj.ID, Row: strings.Join(written, ",")})
	}
	return nil
}

func (s *Syncer) deleteObjectRows(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, objectID string) error {
	id, err := toColumn(t.cols["id"].kind, objectID)
	if err != nil {
		return fmt.Errorf("object id: %w", err)
	}
	var uuids []string
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `DELETE FROM `+t.ident()+` WHERE id = `+t.cast(1, "id")+` RETURNING `+ident(t.uuidCol)+`::text`, *id)
		if err != nil {
			return err
		}
		if uuids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		return suppressEcho(ctx, tx, sc, t, uuids, nil)
	})
	if err != nil {
		return err
	}
	for _, uuid := range uuids {
		s.state.forgetObject(t.qualified(), uuid)
	}
	if len(uuids) > 0 {
		s.record(Op{Direction: toDatabase, Table: t.qualified(), Action: "delete", Object: t.objectType + " " + objectID, Row: strings.Join(uuids, ",")})
	}
	return nil
}

// pendingChanges are the rows among uuids with a change logged that the
// sync has not sent to HubSpot yet. They are locked, so the poller cannot
// take them while this transaction writes.
func pendingChanges(ctx context.Context, tx pgx.Tx, sc *schemaInfo, t *table, uuids []string) (map[string]bool, error) {
	if sc.log == nil || len(uuids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT primary_key FROM `+sc.log.ident()+` WHERE schema_name = $1 AND table_name = $2 AND primary_key = ANY($3) FOR UPDATE`, t.schema, t.name, uuids)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	pending := map[string]bool{}
	for _, k := range keys {
		pending[k] = true
	}
	return pending, nil
}

// suppressEcho deletes the change-log rows the triggers made for this
// transaction's writes, so they are not sent back to HubSpot. A row that
// had a change pending before keeps its entry: the trigger merged the two,
// and the database's change still has to reach HubSpot.
func suppressEcho(ctx context.Context, tx pgx.Tx, sc *schemaInfo, t *table, uuids []string, pending map[string]bool) error {
	if sc.log == nil {
		return nil
	}
	var echo []string
	for _, u := range uuids {
		if !pending[u] {
			echo = append(echo, u)
		}
	}
	if len(echo) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM `+sc.log.ident()+` WHERE schema_name = $1 AND table_name = $2 AND primary_key = ANY($3)`, t.schema, t.name, echo)
	return err
}

// writePair makes an association table's rows for two objects match the
// types HubSpot has between them, read from the table's first object: one
// row per type, labelled as HubSpot labels it.
func (s *Syncer) writePair(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, it item) error {
	for _, t := range sc.tables {
		if t.problem != "" || !t.isAssociation() || !t.direction.toDatabase() {
			continue
		}
		a := t.assoc
		var fromID, toID string
		switch {
		case a.From == it.FromType && a.To == it.ToType:
			fromID, toID = it.FromID, it.ToID
		case a.From == it.ToType && a.To == it.FromType:
			fromID, toID = it.ToID, it.FromID
		default:
			continue
		}
		types, linked := s.api.Linked(a.From, fromID, a.To, toID)
		if err := s.reconcile(ctx, conn, sc, t, fromID, toID, types, linked); err != nil {
			return fmt.Errorf("%s: %w", t.qualified(), err)
		}
	}
	return nil
}

type assocRow struct {
	uuid   string
	typeID *string
	label  *string
}

func (s *Syncer) reconcile(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, fromID, toID string, types []hubspot.AssociationType, linked bool) error {
	a := t.assoc
	from, err := toColumn(t.cols[a.FromColumn].kind, fromID)
	if err != nil {
		return err
	}
	to, err := toColumn(t.cols[a.ToColumn].kind, toID)
	if err != nil {
		return err
	}
	type want struct {
		typeID int64 // 0: a row with no type id
		label  *string
	}
	var wanted []want
	for _, at := range types {
		w := want{typeID: int64(at.TypeID)}
		if label := s.api.Label(at.TypeID); label != "" {
			w.label = &label
		}
		wanted = append(wanted, w)
	}
	if linked && len(wanted) == 0 {
		wanted = []want{{}} // associated, with no type this localaws knows
	}
	uuidCol := ident(t.uuidCol)
	fromCol, toCol, typeCol, labelCol := ident(a.FromColumn), ident(a.ToColumn), ident(a.TypeColumn), ident(a.LabelColumn)
	var inserted, updated, deleted []string
	links := map[string]Link{}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		inserted, updated, deleted = nil, nil, nil
		rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT %s::text, %s::text, %s::text FROM %s WHERE %s = %s AND %s = %s ORDER BY %s FOR UPDATE`,
			uuidCol, typeCol, labelCol, t.ident(), fromCol, t.cast(1, a.FromColumn), toCol, t.cast(2, a.ToColumn), uuidCol), *from, *to)
		if err != nil {
			return err
		}
		var existing []assocRow
		var r assocRow
		if _, err := pgx.ForEachRow(rows, []any{&r.uuid, &r.typeID, &r.label}, func() error {
			existing = append(existing, r)
			return nil
		}); err != nil {
			return err
		}
		uuids := make([]string, len(existing))
		for i, r := range existing {
			uuids[i] = r.uuid
		}
		pending, err := pendingChanges(ctx, tx, sc, t, uuids)
		if err != nil {
			return err
		}
		used := make([]bool, len(existing))
		// match finds an unused row of the wanted type (a NULL type id for 0).
		match := func(w want) int {
			for i, r := range existing {
				if !used[i] && (r.typeID == nil) == (w.typeID == 0) && parseTypeID(r.typeID) == w.typeID {
					return i
				}
			}
			return -1
		}
		var unmatched []want
		for _, w := range wanted {
			i := match(w)
			if i < 0 {
				unmatched = append(unmatched, w)
				continue
			}
			used[i] = true
			links[existing[i].uuid] = Link{From: fromID, To: toID, TypeID: w.typeID}
			if !sameText(existing[i].label, w.label) {
				if _, err := tx.Exec(ctx, `UPDATE `+t.ident()+` SET `+labelCol+` = `+t.cast(1, a.LabelColumn)+` WHERE `+uuidCol+` = $2::uuid`, w.label, existing[i].uuid); err != nil {
					return err
				}
				updated = append(updated, existing[i].uuid)
			}
		}
		for _, w := range unmatched {
			var typeArg *string
			if w.typeID != 0 {
				v := strconv.FormatInt(w.typeID, 10)
				typeArg = &v
			}
			// A row with no type id stands in for the type HubSpot now has.
			if i := match(want{}); i >= 0 {
				used[i] = true
				if _, err := tx.Exec(ctx, `UPDATE `+t.ident()+` SET `+typeCol+` = `+t.cast(1, a.TypeColumn)+`, `+labelCol+` = `+t.cast(2, a.LabelColumn)+` WHERE `+uuidCol+` = $3::uuid`, typeArg, w.label, existing[i].uuid); err != nil {
					return err
				}
				updated = append(updated, existing[i].uuid)
				links[existing[i].uuid] = Link{From: fromID, To: toID, TypeID: w.typeID}
				continue
			}
			var uuid string
			if err := tx.QueryRow(ctx, fmt.Sprintf(`INSERT INTO %s (%s, %s, %s, %s) VALUES (%s, %s, %s, %s) RETURNING %s::text`,
				t.ident(), fromCol, toCol, typeCol, labelCol, t.cast(1, a.FromColumn), t.cast(2, a.ToColumn), t.cast(3, a.TypeColumn), t.cast(4, a.LabelColumn), uuidCol),
				*from, *to, typeArg, w.label).Scan(&uuid); err != nil {
				return err
			}
			inserted = append(inserted, uuid)
			links[uuid] = Link{From: fromID, To: toID, TypeID: w.typeID}
		}
		for i, r := range existing {
			if !used[i] {
				deleted = append(deleted, r.uuid)
			}
		}
		if len(deleted) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM `+t.ident()+` WHERE `+uuidCol+` = ANY($1::uuid[])`, deleted); err != nil {
				return err
			}
		}
		// A deleted row's entry goes whatever was pending: the row is gone.
		for _, uuid := range deleted {
			delete(pending, uuid)
		}
		return suppressEcho(ctx, tx, sc, t, slices.Concat(inserted, updated, deleted), pending)
	})
	if err != nil {
		return err
	}
	for uuid, l := range links {
		s.state.setLink(t.qualified(), uuid, l)
	}
	for _, uuid := range deleted {
		s.state.forgetLink(t.qualified(), uuid)
	}
	pair := a.From + " " + fromID + " → " + a.To + " " + toID
	for _, list := range []struct {
		action string
		uuids  []string
	}{{"insert", inserted}, {"update", updated}, {"delete", deleted}} {
		if len(list.uuids) > 0 {
			s.record(Op{Direction: toDatabase, Table: t.qualified(), Action: list.action, Object: pair, Row: strings.Join(list.uuids, ",")})
		}
	}
	return nil
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// parseTypeID reads a type id column (0 for NULL or a value that is not one).
func parseTypeID(v *string) int64 {
	if v == nil {
		return 0
	}
	n, _ := strconv.ParseInt(*v, 10, 64)
	return n
}
