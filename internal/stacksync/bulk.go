package stacksync

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Imported counts what Import loaded, by table.
type Imported map[string]int

// Import loads the tables' rows into HubSpot: for a database restored from
// one whose StackSync kept them in step with the real HubSpot. Rows with no
// id are left to the change log. It does not write to the database.
func (s *Syncer) Import(ctx context.Context) (Imported, error) {
	conn, err := pgx.Connect(ctx, s.cfg.URL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.Background())
	sc, err := resolve(ctx, conn, s.cfg)
	if err != nil {
		return nil, err
	}
	out := Imported{}
	// Objects first, so the associations' objects exist.
	for _, t := range sc.tables {
		if t.problem != "" || t.isAssociation() {
			continue
		}
		rows, err := conn.Query(ctx, `SELECT `+ident(t.uuidCol)+`::text, json_strip_nulls(row_to_json(r))::text FROM `+t.ident()+` r WHERE id IS NOT NULL`)
		if err != nil {
			return out, err
		}
		var uuid, raw string
		_, err = pgx.ForEachRow(rows, []any{&uuid, &raw}, func() error {
			row, err := decodeRow(raw)
			if err != nil {
				return err
			}
			props, _ := rowProperties(t, row)
			id := toProperty(row["id"])
			if _, err := s.hs.Put(t.objectType, id, props); err != nil {
				return fmt.Errorf("%s %s (row %s): %w", t.objectType, id, uuid, err)
			}
			s.state.setObjectID(t.qualified(), uuid, id)
			out[t.qualified()]++
			return nil
		})
		if err != nil {
			return out, fmt.Errorf("%s: %w", t.qualified(), err)
		}
	}
	for _, t := range sc.tables {
		if t.problem != "" || !t.isAssociation() {
			continue
		}
		a := t.assoc
		rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT %s::text, %s::text, %s::text, %s::text FROM %s WHERE %s IS NOT NULL AND %s IS NOT NULL`,
			ident(t.uuidCol), ident(a.FromColumn), ident(a.ToColumn), ident(a.TypeColumn), t.ident(), ident(a.FromColumn), ident(a.ToColumn)))
		if err != nil {
			return out, err
		}
		var uuid, from, to string
		var typeID *string
		_, err = pgx.ForEachRow(rows, []any{&uuid, &from, &to, &typeID}, func() error {
			l := Link{From: from, To: to, TypeID: parseTypeID(typeID)}
			var typeIDs []int
			if l.TypeID != 0 {
				typeIDs = []int{int(l.TypeID)}
			}
			s.hs.Associate(a.From, from, a.To, to, typeIDs)
			s.state.setLink(t.qualified(), uuid, l)
			out[t.qualified()]++
			return nil
		})
		if err != nil {
			return out, fmt.Errorf("%s: %w", t.qualified(), err)
		}
	}
	return out, nil
}

// Export queues every HubSpot object and association of the synced types to
// be written to the tables, and returns how many were queued. Rows HubSpot
// has nothing for are left alone.
func (s *Syncer) Export() int {
	s.mu.Lock()
	objectTypes, pairTypes := s.objectTypes, s.pairTypes
	s.mu.Unlock()
	n := 0
	for typ := range objectTypes {
		for _, obj := range s.api.AllObjects(typ) {
			s.state.enqueue(item{Key: objectKey(typ, obj.ID), Type: typ, ID: obj.ID, Full: true})
			n++
		}
	}
	for _, assoc := range s.api.Associations() {
		if pairTypes[[2]string{assoc.FromType, assoc.ToType}] {
			s.state.enqueue(pairItem(assoc.FromType, assoc.FromID, assoc.ToType, assoc.ToID))
			n++
		}
	}
	s.poke()
	return n
}
