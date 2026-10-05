// Package stacksync keeps the HubSpot fake and a project's Postgres mirror
// tables in step both ways, the way StackSync does in production.
//
// HubSpot → database: every change to the fake (its API, the CLI, the
// dashboard) is written to the mapped table: an object's row is updated in
// the columns the change set, or inserted; an archived object's row is
// deleted; an association's rows are made to match the types HubSpot has
// between the two objects. The change-log rows those writes make the
// StackSync triggers log are deleted in the same transaction, so they are not
// sent back.
//
// Database → HubSpot: the change-log table the triggers fill is polled, and
// each row is applied to the fake (create, update, archive, associate),
// a new object's id written back to its row, and the change-log row deleted
// unless a newer change has replaced it meanwhile.
package stacksync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/logx"
)

// Origin tags the sync's own writes to the fake, so they are not written
// back to the database.
const Origin = "stacksync"

// Direction is which way a table is synced.
type Direction string

const (
	Both       Direction = "both"
	ToDatabase Direction = "toDatabase"
	ToHubSpot  Direction = "toHubSpot"
)

func (d Direction) toDatabase() bool { return d == "" || d == Both || d == ToDatabase }
func (d Direction) toHubSpot() bool  { return d == "" || d == Both || d == ToHubSpot }

// Config is what to sync, and where.
type Config struct {
	URL string
	// ChangeLog is "schema.table"; empty finds the one
	// stacksync_logging.change_history_* table.
	ChangeLog    string
	PollInterval time.Duration
	// Discover adds the tables found by convention; Objects and
	// Associations still apply, and win for a table both name.
	Discover     *Discovery
	Objects      []ObjectTable
	Associations []AssociationTable
}

// ObjectTable mirrors one object type. Columns are properties of the same
// name unless Properties renames them (column → property); Skip columns are
// not synced either way.
type ObjectTable struct {
	Table      string
	Type       string
	Properties map[string]string
	Skip       []string
	Direction  Direction
}

// AssociationTable mirrors the associations between two object types: a row
// per type, with the type id and label as read from From.
type AssociationTable struct {
	Table                   string
	From, To                string
	FromColumn, ToColumn    string
	TypeColumn, LabelColumn string
	Direction               Direction
}

// Syncer runs the sync.
type Syncer struct {
	cfg   Config
	api   *hubspot.API
	hs    hubspot.Writer
	state *State
	wake  chan struct{}

	mu sync.Mutex
	// objectTypes and pairTypes are the object types and pairs whose
	// changes are written to the database, from the config (a table found
	// missing is skipped when the change is processed), or with discovery
	// from the tables found; nil until then, which takes every change.
	objectTypes map[string]bool
	pairTypes   map[[2]string]bool
	schema      *schemaInfo
	connected   bool
	lastError   string
	ops         []Op
	failures    map[string]*Failure
}

// Op is one thing the sync did, or failed to do.
type Op struct {
	Time      time.Time `json:"time"`
	Direction string    `json:"direction"` // toDatabase or toHubSpot
	Table     string    `json:"table,omitempty"`
	Action    string    `json:"action"`
	Object    string    `json:"object,omitempty"` // "<type> <id>", or the pair
	Row       string    `json:"row,omitempty"`    // the row's StackSync uuid
	Error     string    `json:"error,omitempty"`
}

// Failure is work that failed and is retried with a growing delay.
type Failure struct {
	Direction string    `json:"direction"`
	Key       string    `json:"key"`
	Error     string    `json:"error"`
	Attempts  int       `json:"attempts"`
	Since     time.Time `json:"since"`
	NextRetry time.Time `json:"nextRetry"`
}

// TableStatus is a configured table and whether it is synced.
type TableStatus struct {
	Table      string `json:"table"`
	Kind       string `json:"kind"` // object or association
	ObjectType string `json:"objectType"`
	Direction  string `json:"direction"`
	UUIDColumn string `json:"uuidColumn,omitempty"`
	Problem    string `json:"problem,omitempty"`
	// Source is "config" or "discovered"; Reason is why discovery chose
	// the direction, or skipped the table (direction "skipped").
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Status is the sync's view for the CLI and dashboard.
type Status struct {
	Enabled        bool   `json:"enabled"`
	Reason         string `json:"reason,omitempty"`
	Connected      bool   `json:"connected"`
	ChangeLog      string `json:"changeLog,omitempty"`
	ChangeLogIssue string `json:"changeLogProblem,omitempty"`
	// Discover is the prefix tables are discovered by, if any.
	Discover       string        `json:"discover,omitempty"`
	PollIntervalMs int64         `json:"pollIntervalMs,omitempty"`
	LastError      string        `json:"lastError,omitempty"`
	Tables         []TableStatus `json:"tables"`
	Queued         int           `json:"queuedToDatabase"`
	Failing        []Failure     `json:"failing"`
	Recent         []Op          `json:"recent"`
}

const keepOps = 200

// New makes a syncer and starts collecting the fake's changes; Run applies
// them.
func New(cfg Config, api *hubspot.API, state *State) *Syncer {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}
	cfg.Associations = slices.Clone(cfg.Associations)
	for i := range cfg.Associations {
		a := &cfg.Associations[i]
		a.TypeColumn = cmp.Or(a.TypeColumn, "association_type_id")
		a.LabelColumn = cmp.Or(a.LabelColumn, "association_label")
	}
	s := &Syncer{
		cfg: cfg, api: api, hs: api.As(Origin), state: state, wake: make(chan struct{}, 1),
		failures: map[string]*Failure{},
	}
	if cfg.Discover == nil {
		s.setTypes(cfg.Objects, cfg.Associations)
	}
	api.Observe(s.observe)
	return s
}

// setTypes sets the types whose changes go to the database.
func (s *Syncer) setTypes(objects []ObjectTable, assocs []AssociationTable) {
	objectTypes, pairTypes := map[string]bool{}, map[[2]string]bool{}
	for _, o := range objects {
		if o.Direction.toDatabase() {
			objectTypes[hubspot.NormalizeType(o.Type)] = true
		}
	}
	for _, a := range assocs {
		if a.Direction.toDatabase() {
			from, to := hubspot.NormalizeType(a.From), hubspot.NormalizeType(a.To)
			pairTypes[[2]string{from, to}], pairTypes[[2]string{to, from}] = true, true
		}
	}
	s.mu.Lock()
	s.objectTypes, s.pairTypes = objectTypes, pairTypes
	s.mu.Unlock()
}

// setTypesFrom sets the types from the tables discovery found.
func (s *Syncer) setTypesFrom(sc *schemaInfo) {
	var objects []ObjectTable
	var assocs []AssociationTable
	for _, t := range sc.tables {
		switch {
		case t.problem != "":
		case t.isAssociation():
			assocs = append(assocs, AssociationTable{From: t.assoc.From, To: t.assoc.To, Direction: t.direction})
		default:
			objects = append(objects, ObjectTable{Type: t.objectType, Direction: t.direction})
		}
	}
	s.setTypes(objects, assocs)
}

// takesObject and takesPair report whether a change to the type, or pair,
// goes to the database.
func (s *Syncer) takesObject(typ string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objectTypes == nil || s.objectTypes[typ]
}

func (s *Syncer) takesPair(from, to string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pairTypes == nil || s.pairTypes[[2]string{from, to}]
}

// observe queues a change to the fake for the database. The sync's own
// writes are skipped: they came from the database.
func (s *Syncer) observe(c hubspot.Change) {
	if c.Origin == Origin {
		return
	}
	switch c.Kind {
	case hubspot.ObjectCreated, hubspot.ObjectArchived:
		if s.takesObject(c.ObjectType) {
			s.state.enqueue(item{Key: objectKey(c.ObjectType, c.ObjectID), Type: c.ObjectType, ID: c.ObjectID, Full: true})
		}
	case hubspot.ObjectUpdated:
		if s.takesObject(c.ObjectType) {
			s.state.enqueue(item{Key: objectKey(c.ObjectType, c.ObjectID), Type: c.ObjectType, ID: c.ObjectID, Props: c.Properties})
		}
	case hubspot.AssociationCreated, hubspot.AssociationRemoved:
		if s.takesPair(c.ObjectType, c.ToType) {
			s.state.enqueue(pairItem(c.ObjectType, c.ObjectID, c.ToType, c.ToID))
		}
	default:
		return
	}
	s.poke()
}

func (s *Syncer) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// reconnectDelay is how long Run waits before reconnecting.
var reconnectDelay = 3 * time.Second

// Run syncs until ctx is done, reconnecting when the database goes away.
func (s *Syncer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.session(ctx)
		if ctx.Err() != nil {
			break
		}
		s.mu.Lock()
		s.connected, s.lastError = false, err.Error()
		s.mu.Unlock()
		logx.Warnf("hubspot-sync", "%v; reconnecting in %s", err, reconnectDelay)
		select {
		case <-ctx.Done():
		case <-time.After(reconnectDelay):
		}
	}
	s.mu.Lock()
	s.connected = false
	s.mu.Unlock()
}

func (s *Syncer) session(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.cfg.URL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	sc, err := resolve(ctx, conn, s.cfg)
	if err != nil {
		return fmt.Errorf("reading the synced tables: %w", err)
	}
	for _, t := range sc.tables {
		if t.problem != "" {
			logx.Warnf("hubspot-sync", "not syncing %s: %s", t.qualified(), t.problem)
		}
	}
	if sc.log == nil {
		logx.Warnf("hubspot-sync", "database changes are not sent to HubSpot: %s", sc.logProblem)
	}
	if s.cfg.Discover != nil {
		s.setTypesFrom(sc)
	}
	if err := s.loadIDs(ctx, conn, sc); err != nil {
		return fmt.Errorf("reading the synced rows' HubSpot ids: %w", err)
	}
	s.mu.Lock()
	s.schema, s.connected, s.lastError = sc, true, ""
	s.mu.Unlock()
	logx.Printf("hubspot-sync", "syncing %d table(s) with the local HubSpot", countSynced(sc))

	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if s.state.needsReload() {
			if err := s.loadIDs(ctx, conn, sc); err != nil {
				return err
			}
		}
		if err := s.drainToDatabase(ctx, conn, sc); err != nil {
			return err
		}
		if err := s.pollChangeLog(ctx, conn, sc); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

func countSynced(sc *schemaInfo) int {
	n := 0
	for _, t := range sc.tables {
		if t.problem == "" {
			n++
		}
	}
	return n
}

// loadIDs reads the HubSpot ids of the rows in the tables, so a row's DELETE
// can be applied though the change log carries only its uuid. An entry the
// table does not show is kept while the row has a change waiting: a DELETE,
// or the write-back of an id the sync has already created the object for.
func (s *Syncer) loadIDs(ctx context.Context, conn *pgx.Conn, sc *schemaInfo) error {
	for _, t := range sc.tables {
		if t.problem != "" {
			continue
		}
		keep := map[string]bool{}
		if sc.log != nil {
			rows, err := conn.Query(ctx, `SELECT primary_key FROM `+sc.log.ident()+` WHERE schema_name = $1 AND table_name = $2`, t.schema, t.name)
			if err != nil {
				return err
			}
			uuids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, u := range uuids {
				keep[u] = true
			}
		}
		uuidCol := pgx.Identifier{t.uuidCol}.Sanitize()
		if !t.isAssociation() {
			rows, err := conn.Query(ctx, `SELECT `+uuidCol+`::text, id::text FROM `+t.ident()+` WHERE id IS NOT NULL`)
			if err != nil {
				return err
			}
			ids := map[string]string{}
			var uuid, id string
			_, err = pgx.ForEachRow(rows, []any{&uuid, &id}, func() error {
				ids[uuid] = id
				return nil
			})
			if err != nil {
				return err
			}
			s.state.replaceObjects(t.qualified(), ids, keep)
			continue
		}
		a := t.assoc
		rows, err := conn.Query(ctx, fmt.Sprintf(`SELECT %s::text, %s::text, %s::text, %s::text FROM %s WHERE %s IS NOT NULL AND %s IS NOT NULL`,
			uuidCol, ident(a.FromColumn), ident(a.ToColumn), ident(a.TypeColumn), t.ident(), ident(a.FromColumn), ident(a.ToColumn)))
		if err != nil {
			return err
		}
		links := map[string]Link{}
		var uuid, from, to string
		var typeID *string
		_, err = pgx.ForEachRow(rows, []any{&uuid, &from, &to, &typeID}, func() error {
			links[uuid] = Link{From: from, To: to, TypeID: parseTypeID(typeID)}
			return nil
		})
		if err != nil {
			return err
		}
		s.state.replaceLinks(t.qualified(), links, keep)
	}
	return nil
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

// record logs an op for the status endpoint.
func (s *Syncer) record(op Op) {
	op.Time = time.Now().UTC()
	s.mu.Lock()
	s.ops = append(s.ops, op)
	if len(s.ops) > keepOps {
		s.ops = s.ops[len(s.ops)-keepOps:]
	}
	s.mu.Unlock()
	if op.Error != "" {
		logx.Warnf("hubspot-sync", "%s %s %s %s: %s", op.Direction, op.Action, op.Table, op.Object, op.Error)
	}
}

// fail records a failure and when to try again: 0.5s, 1s, 2s … up to 30s.
func (s *Syncer) fail(direction, key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.failures[key]
	if !ok {
		f = &Failure{Direction: direction, Key: key, Since: time.Now().UTC()}
		s.failures[key] = f
	}
	f.Attempts++
	f.Error = err.Error()
	delay := min(500*time.Millisecond<<min(f.Attempts-1, 10), 30*time.Second)
	f.NextRetry = time.Now().UTC().Add(delay)
}

func (s *Syncer) succeeded(key string) {
	s.mu.Lock()
	delete(s.failures, key)
	s.mu.Unlock()
}

// due reports whether key may be tried now.
func (s *Syncer) due(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.failures[key]
	return !ok || !time.Now().Before(f.NextRetry)
}

// waiting lists the keys of a direction not due yet.
func (s *Syncer) waiting(direction string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var out []string
	for key, f := range s.failures {
		if f.Direction == direction && now.Before(f.NextRetry) {
			out = append(out, key)
		}
	}
	return out
}

// connectionLost reports whether err broke the session rather than one
// row: then the session reconnects instead of retrying the row.
func connectionLost(ctx context.Context, conn *pgx.Conn, err error) bool {
	if ctx.Err() != nil || conn.IsClosed() {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return false
	}
	ping, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Ping(ping) != nil
}

// Status reports the sync's state; limit caps the recent ops (0: 50).
func (s *Syncer) Status(limit int) Status {
	if limit <= 0 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{
		Enabled: true, Connected: s.connected, LastError: s.lastError, ChangeLog: s.cfg.ChangeLog,
		PollIntervalMs: s.cfg.PollInterval.Milliseconds(), Tables: []TableStatus{}, Failing: []Failure{}, Recent: []Op{},
		Queued: s.state.queued(),
	}
	if s.cfg.Discover != nil {
		st.Discover = s.cfg.Discover.Prefix
	}
	if s.schema != nil {
		if s.schema.log != nil {
			st.ChangeLog = s.schema.log.qualified()
		}
		st.ChangeLogIssue = s.schema.logProblem
		for _, t := range s.schema.tables {
			ts := TableStatus{Table: t.qualified(), Kind: "object", ObjectType: t.objectType, Direction: string(cmp.Or(t.direction, Both)), UUIDColumn: t.uuidCol, Problem: t.problem, Source: t.source, Reason: t.reason}
			if t.isAssociation() {
				ts.Kind, ts.ObjectType = "association", t.assoc.From+"/"+t.assoc.To
			}
			st.Tables = append(st.Tables, ts)
		}
		st.Tables = append(st.Tables, s.schema.skipped...)
	} else {
		for _, o := range s.cfg.Objects {
			st.Tables = append(st.Tables, TableStatus{Table: o.Table, Kind: "object", ObjectType: hubspot.NormalizeType(o.Type), Direction: string(cmp.Or(o.Direction, Both))})
		}
		for _, a := range s.cfg.Associations {
			st.Tables = append(st.Tables, TableStatus{Table: a.Table, Kind: "association", ObjectType: hubspot.NormalizeType(a.From) + "/" + hubspot.NormalizeType(a.To), Direction: string(cmp.Or(a.Direction, Both))})
		}
	}
	for _, f := range s.failures {
		st.Failing = append(st.Failing, *f)
	}
	sort.Slice(st.Failing, func(i, j int) bool { return st.Failing[i].Since.Before(st.Failing[j].Since) })
	for i := len(s.ops) - 1; i >= 0 && len(st.Recent) < limit; i-- {
		st.Recent = append(st.Recent, s.ops[i])
	}
	return st
}
