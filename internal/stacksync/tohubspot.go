package stacksync

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const toHubSpot = "toHubSpot"

// logRow is one change-log entry.
type logRow struct {
	key        string // the row's uuid
	schema     string
	table      string
	operation  string
	newVal     *string
	stamp      time.Time
	tableIndex int
}

func (r logRow) failureKey() string { return r.schema + "." + r.table + "/" + r.key }

// skipError is a change that cannot be applied however often it is tried:
// it is reported and its change-log row is deleted.
type skipError struct{ error }

// pollChangeLog applies the logged database changes to HubSpot, oldest
// first, objects before the associations between them.
func (s *Syncer) pollChangeLog(ctx context.Context, conn *pgx.Conn, sc *schemaInfo) error {
	if sc.log == nil {
		return nil
	}
	var names []string
	index := map[string]int{}
	for i, t := range sc.tables {
		if t.problem == "" && t.direction.toHubSpot() {
			names = append(names, t.qualified())
			index[t.qualified()] = i
			if t.isAssociation() {
				index[t.qualified()] += len(sc.tables)
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	waiting := s.waiting(toHubSpot)
	if waiting == nil {
		waiting = []string{}
	}
	rows, err := conn.Query(ctx, `
		SELECT primary_key, schema_name, table_name, coalesce(operation, ''), new_val::text, "timestamp"
		FROM `+sc.log.ident()+`
		WHERE schema_name || '.' || table_name = ANY($1)
		  AND NOT (schema_name || '.' || table_name || '/' || primary_key = ANY($2))
		ORDER BY "timestamp", primary_key
		LIMIT 200`, names, waiting)
	if err != nil {
		return err
	}
	var batch []logRow
	var r logRow
	if _, err := pgx.ForEachRow(rows, []any{&r.key, &r.schema, &r.table, &r.operation, &r.newVal, &r.stamp}, func() error {
		r.tableIndex = index[r.schema+"."+r.table]
		batch = append(batch, r)
		return nil
	}); err != nil {
		return err
	}
	// Writes in one transaction share a timestamp: objects go first, so an
	// association's objects exist when it is made.
	sort.SliceStable(batch, func(i, j int) bool {
		if !batch[i].stamp.Equal(batch[j].stamp) {
			return batch[i].stamp.Before(batch[j].stamp)
		}
		return batch[i].tableIndex < batch[j].tableIndex
	})
	for _, r := range batch {
		t := sc.table(r.schema + "." + r.table)
		err := s.push(ctx, conn, sc, t, r)
		var skip skipError
		switch {
		case err == nil:
			s.succeeded(r.failureKey())
		case errors.As(err, &skip):
			s.succeeded(r.failureKey())
			s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: "skip " + r.operation, Row: r.key, Error: skip.Error()})
			if err := markDone(ctx, conn, sc, r); err != nil {
				if connectionLost(ctx, conn, err) {
					return err
				}
				s.fail(toHubSpot, r.failureKey(), err)
			}
		case connectionLost(ctx, conn, err):
			return err
		default:
			s.fail(toHubSpot, r.failureKey(), err)
			s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: r.operation, Row: r.key, Error: err.Error()})
		}
	}
	return nil
}

// markDone deletes a change-log row, unless a newer change has replaced it
// since it was read: that one is applied on a later poll.
func markDone(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, r logRow) error {
	_, err := conn.Exec(ctx, `DELETE FROM `+sc.log.ident()+` WHERE primary_key = $1 AND schema_name = $2 AND table_name = $3 AND "timestamp" = $4`, r.key, r.schema, r.table, r.stamp)
	return err
}

func (s *Syncer) push(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, r logRow) error {
	switch r.operation {
	case "TRUNCATE":
		return skipError{fmt.Errorf("%s was truncated; StackSync does not archive HubSpot records for a TRUNCATE, so neither does localaws", t.qualified())}
	case "INSERT", "UPDATE", "DELETE":
	default:
		return skipError{fmt.Errorf("unknown change-log operation %q", r.operation)}
	}
	if t.isAssociation() {
		return s.pushAssociation(ctx, conn, sc, t, r)
	}
	return s.pushObject(ctx, conn, sc, t, r)
}

func (s *Syncer) pushObject(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, r logRow) error {
	if r.operation == "DELETE" {
		id := s.state.objectID(t.qualified(), r.key)
		if id == "" {
			return skipError{errors.New("no HubSpot id is known for the deleted row, so nothing was archived")}
		}
		s.hs.Archive(t.objectType, id)
		s.state.forgetObject(t.qualified(), r.key)
		s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: "archive", Object: t.objectType + " " + id, Row: r.key})
		return markDone(ctx, conn, sc, r)
	}
	if r.newVal == nil {
		return skipError{errors.New("the change has no new_val")}
	}
	row, err := decodeRow(*r.newVal)
	if err != nil {
		return skipError{fmt.Errorf("reading new_val: %w", err)}
	}
	props, absent := rowProperties(t, row)
	id := toProperty(row["id"])
	backfill := id == ""
	if backfill {
		// Created on an earlier try whose write-back failed.
		id = s.state.objectID(t.qualified(), r.key)
	}
	if id != "" {
		if obj, ok := s.api.Lookup(t.objectType, id); ok && !obj.Archived {
			for _, p := range absent {
				if obj.Properties[p] != "" {
					props[p] = ""
				}
			}
		}
	}
	action := "update"
	if id == "" {
		obj, err := s.hs.Create(t.objectType, props)
		if err != nil {
			return err
		}
		id, action = obj.ID, "create"
		// Kept before the id is written back, so a retry does not create
		// the object twice.
		s.state.setObjectID(t.qualified(), r.key, id)
	} else {
		before, existed := s.api.Lookup(t.objectType, id)
		if _, err := s.hs.Put(t.objectType, id, props); err != nil {
			return err
		}
		if !existed || before.Archived {
			action = "create"
		}
		s.state.setObjectID(t.qualified(), r.key, id)
	}
	s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: action, Object: t.objectType + " " + id, Row: r.key})
	if !backfill {
		return markDone(ctx, conn, sc, r)
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM `+sc.log.ident()+` WHERE primary_key = $1 AND schema_name = $2 AND table_name = $3 AND "timestamp" = $4`, r.key, r.schema, r.table, r.stamp)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+t.ident()+` SET id = `+t.cast(1, "id")+` WHERE `+ident(t.uuidCol)+` = $2::uuid AND id IS NULL`, id, r.key); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// A newer change is waiting; the trigger merged the id into
			// it, and it updates the object on the next poll.
			return nil
		}
		return suppressEcho(ctx, tx, sc, t, []string{r.key}, nil)
	})
}

// rowProperties are a row's properties, and the ones whose column is NULL:
// json_strip_nulls leaves those out, and they are cleared in HubSpot when it
// has a value for them.
func rowProperties(t *table, row map[string]any) (map[string]any, []string) {
	props := map[string]any{}
	var absent []string
	for _, col := range t.order {
		if col == "id" || col == t.uuidCol || t.skip[col] {
			continue
		}
		if v, ok := row[col]; ok {
			props[t.colToProp[col]] = toProperty(v)
		} else {
			absent = append(absent, t.colToProp[col])
		}
	}
	return props, absent
}

func (s *Syncer) pushAssociation(ctx context.Context, conn *pgx.Conn, sc *schemaInfo, t *table, r logRow) error {
	a := t.assoc
	old, had := s.state.link(t.qualified(), r.key)
	if r.operation == "DELETE" {
		if !had {
			return skipError{errors.New("the deleted row's objects are not known, so no association was removed")}
		}
		if err := s.unlink(ctx, conn, t, r.key, old); err != nil {
			return err
		}
		s.state.forgetLink(t.qualified(), r.key)
		s.afterPush(t, old)
		return markDone(ctx, conn, sc, r)
	}
	if r.newVal == nil {
		return skipError{errors.New("the change has no new_val")}
	}
	row, err := decodeRow(*r.newVal)
	if err != nil {
		return skipError{fmt.Errorf("reading new_val: %w", err)}
	}
	l := Link{From: toProperty(row[a.FromColumn]), To: toProperty(row[a.ToColumn])}
	if l.From == "" || l.To == "" {
		return skipError{fmt.Errorf("the row has no %s or %s yet", a.FromColumn, a.ToColumn)}
	}
	if v := toProperty(row[a.TypeColumn]); v != "" {
		if l.TypeID, err = strconv.ParseInt(v, 10, 64); err != nil {
			return skipError{fmt.Errorf("%s %q is not a type id", a.TypeColumn, v)}
		}
	}
	if had && old != l {
		if err := s.unlink(ctx, conn, t, r.key, old); err != nil {
			return err
		}
		s.afterPush(t, old)
	}
	var typeIDs []int
	if l.TypeID != 0 {
		typeIDs = []int{int(l.TypeID)}
	}
	s.hs.Associate(a.From, l.From, a.To, l.To, typeIDs)
	s.state.setLink(t.qualified(), r.key, l)
	s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: "associate", Object: describeLink(t, l), Row: r.key})
	s.afterPush(t, l)
	return markDone(ctx, conn, sc, r)
}

// unlink removes the association a row stood for, unless another row of
// the table still stands for it.
func (s *Syncer) unlink(ctx context.Context, conn *pgx.Conn, t *table, uuid string, l Link) error {
	a := t.assoc
	var typeArg *string
	if l.TypeID != 0 {
		v := strconv.FormatInt(l.TypeID, 10)
		typeArg = &v
	}
	var others bool
	err := conn.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE %s = %s AND %s = %s AND %s IS NOT DISTINCT FROM %s AND %s <> $4::uuid)`,
		t.ident(), ident(a.FromColumn), t.cast(1, a.FromColumn), ident(a.ToColumn), t.cast(2, a.ToColumn), ident(a.TypeColumn), t.cast(3, a.TypeColumn), ident(t.uuidCol)),
		l.From, l.To, typeArg, uuid).Scan(&others)
	if err != nil || others {
		return err
	}
	var typeIDs []int
	if l.TypeID != 0 {
		typeIDs = []int{int(l.TypeID)}
	}
	s.hs.Unassociate(a.From, l.From, a.To, l.To, typeIDs)
	s.record(Op{Direction: toHubSpot, Table: t.qualified(), Action: "unassociate", Object: describeLink(t, l), Row: uuid})
	return nil
}

// afterPush brings the table's rows for the pair back in line with HubSpot,
// which may have changed more than the row did: it adds the unlabelled type
// to every association, and removing that type removes the labels too.
func (s *Syncer) afterPush(t *table, l Link) {
	if t.direction.toDatabase() {
		s.state.enqueue(pairItem(t.assoc.From, l.From, t.assoc.To, l.To))
	}
}

func describeLink(t *table, l Link) string {
	out := t.assoc.From + " " + l.From + " → " + t.assoc.To + " " + l.To
	if l.TypeID != 0 {
		out += " (type " + strconv.FormatInt(l.TypeID, 10) + ")"
	}
	return out
}
