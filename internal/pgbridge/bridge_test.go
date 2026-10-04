package pgbridge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
)

func TestCheckLocal(t *testing.T) {
	allowed := []string{"localhost", "127.0.0.1", "::1"}
	cases := []struct {
		url string
		ok  bool
	}{
		{"postgres://u:p@localhost:5433/db", true},
		{"postgres://u:p@127.0.0.1:5433/db", true},
		{"postgres://u:p@[::1]:5433/db", true},
		{"postgres://u:p@127.0.0.2:5433/db", true}, // loopback range
		{"postgres://u:p@goodwin-postgres-sandbox.ctiggowopy8z.us-east-2.rds.amazonaws.com:5432/db", false},
		{"postgres://u:p@10.0.6.12:5432/db", false},
	}
	for _, c := range cases {
		if err := CheckLocal(c.url, allowed); (err == nil) != c.ok {
			t.Errorf("CheckLocal(%q) = %v, want ok=%v", c.url, err, c.ok)
		}
	}
}

func TestURLFromEnv(t *testing.T) {
	got, err := URLFromEnv(map[string]string{
		"POSTGRES_HOST": "localhost", "POSTGRES_PORT": "5433", "POSTGRES_USERNAME": "goodwin",
		"POSTGRES_PASSWORD": "p@ss word", "POSTGRES_DATABASE_NAME": "postgres_local", "POSTGRES_SSL": "false",
	})
	want := "postgres://goodwin:p%40ss%20word@localhost:5433/postgres_local?sslmode=disable"
	if err != nil || got != want {
		t.Fatalf("URLFromEnv = %q, %v; want %q", got, err, want)
	}
}

// functionNameCases hold for FunctionName and the shim's
// localaws.function_name alike.
var functionNameCases = map[string]string{
	"payment-update-notifications-sandbox:us-east-2":                          "payment-update-notifications-sandbox",
	"arn:aws:lambda:us-east-2:776188173690:function:quote-response-approvals": "quote-response-approvals",
	"arn:aws:lambda:us-east-2:776188173690:function:fn:live":                  "fn",
	"bare-name": "bare-name",
}

func TestFunctionName(t *testing.T) {
	for in, want := range functionNameCases {
		if got := FunctionName(in); got != want {
			t.Errorf("FunctionName(%q) = %q, want %q", in, got, want)
		}
	}
}

// The tests below install the shim on a real Postgres. Each gets its own
// database on the server LOCALAWS_TEST_POSTGRES_URL points at, which must
// connect as a superuser and accept password logins (they add a role), e.g.
// postgres://postgres:localaws@127.0.0.1:5441/postgres?sslmode=disable for
// `docker run -p 127.0.0.1:5441:5432 -e POSTGRES_PASSWORD=localaws postgres:16`.

// projectFunctions mirrors a project whose triggers call two of its own
// functions and one that lives in another repository.
var projectFunctions = Settings{
	AllowedHosts:      []string{"localhost", "127.0.0.1", "::1"},
	Functions:         []string{"payment-update-notifications-sandbox", "quote-response-approvals-sandbox"},
	ExternalFunctions: []string{"payment-rails-ingester-sandbox"},
	Environment:       "sandbox",
}

func TestShimOnPostgres(t *testing.T) {
	adminURL(t) // skips without a server
	logx.SetQuiet(true)
	ctx := context.Background()

	t.Run("a function's name is matched in every form a trigger may pass", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		for _, arn := range []string{
			"payment-update-notifications-sandbox",
			"payment-update-notifications-sandbox:us-east-2",
			"arn:aws:lambda:us-east-2:000000000000:function:payment-update-notifications-sandbox",
			"quote-response-approvals:us-east-2",
			"payment-rails-ingester:us-east-2",
		} {
			if err := db.write(ctx, arn, "Event", `{}`); err != nil {
				t.Errorf("writing with %q: %v", arn, err)
			}
		}
		if got := len(db.invocations(t)); got != 5 {
			t.Errorf("recorded %d invocations, want 5", got)
		}
	})

	t.Run("the shim extracts function names exactly as the bridge does", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		for in, want := range functionNameCases {
			var got string
			if err := db.conn.QueryRow(ctx, `SELECT localaws.function_name($1)`, in).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("localaws.function_name(%q) = %q, want %q", in, got, want)
			}
		}
	})

	t.Run("payloads at Lambda's size limits are recorded", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		for _, c := range []struct {
			invocationType string
			bytes          int
		}{
			{"Event", 1048576},
			{"RequestResponse", 6291456},
		} {
			if err := db.write(ctx, "payment-update-notifications-sandbox:us-east-2", c.invocationType, jsonString(c.bytes)); err != nil {
				t.Errorf("%s payload of %d bytes: %v", c.invocationType, c.bytes, err)
			}
		}
		if got := len(db.invocations(t)); got != 2 {
			t.Errorf("recorded %d invocations, want 2", got)
		}
	})

	t.Run("an Event payload one byte over 1 MiB raises RequestEntityTooLargeException and rolls the write back", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		err := db.write(ctx, "payment-update-notifications-sandbox:us-east-2", "Event", jsonString(1048577))
		wantError(t, err, "RequestEntityTooLargeException: the Event payload for payment-update-notifications-sandbox is 1048577 bytes; Lambda accepts at most 1048576")
		db.wantNothingWritten(t)
	})

	t.Run("a RequestResponse payload one byte over 6 MiB raises RequestEntityTooLargeException and rolls the write back", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		err := db.write(ctx, "payment-update-notifications-sandbox:us-east-2", "RequestResponse", jsonString(6291457))
		wantError(t, err, "RequestEntityTooLargeException: the RequestResponse payload for payment-update-notifications-sandbox is 6291457 bytes; Lambda accepts at most 6291456")
		db.wantNothingWritten(t)
	})

	t.Run("a function that does not exist raises ResourceNotFoundException and rolls the write back", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		err := db.write(ctx, "payment-update-notification-sandbox:us-east-2", "Event", `{}`)
		wantError(t, err, "ResourceNotFoundException: Function not found: payment-update-notification-sandbox:us-east-2")
		db.wantNothingWritten(t)
	})

	t.Run("an install that names no functions refuses none", func(t *testing.T) {
		db := installedDatabase(t, Settings{AllowedHosts: projectFunctions.AllowedHosts})
		if err := db.write(ctx, "anything-at-all:us-east-2", "Event", `{}`); err != nil {
			t.Fatal(err)
		}
		if got := len(db.invocations(t)); got != 1 {
			t.Errorf("recorded %d invocations, want 1", got)
		}
	})

	t.Run("an external function is recorded and marked unrouted, not raised", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		for _, arn := range []string{"payment-rails-ingester-sandbox:us-east-2", "payment-rails-ingester:us-east-2"} {
			if err := db.write(ctx, arn, "Event", `{"id":1}`); err != nil {
				t.Fatalf("writing with %q: %v", arn, err)
			}
		}
		manager, err := lambda.NewManager(lambda.Options{DataDir: t.TempDir(), Environment: "sandbox"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(manager.Shutdown)
		bridge := &Bridge{URL: db.url, Settings: projectFunctions, Lambda: manager}
		if err := bridge.drain(ctx, db.conn); err != nil {
			t.Fatal(err)
		}
		want := []invocation{
			{"payment-rails-ingester-sandbox:us-east-2", "unrouted", "payment-rails-ingester-sandbox is in postgres.externalFunctions: it runs in AWS, not in this project"},
			{"payment-rails-ingester:us-east-2", "unrouted", "payment-rails-ingester is in postgres.externalFunctions: it runs in AWS, not in this project"},
		}
		if got := db.invocations(t); !slices.Equal(got, want) {
			t.Errorf("invocations = %+v\nwant %+v", got, want)
		}
	})

	t.Run("by default a rolled-back write records nothing", func(t *testing.T) {
		db := installedDatabase(t, projectFunctions)
		tx, err := db.conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, insertWrite, "payment-update-notifications-sandbox:us-east-2", "Event", `{}`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if got := len(db.invocations(t)); got != 0 {
			t.Errorf("recorded %d invocations after the rollback, want 0", got)
		}
	})

	immediate := projectFunctions
	immediate.Immediate = true

	t.Run("immediate mode records and notifies before the write commits", func(t *testing.T) {
		db := installedDatabase(t, immediate)
		listener := connectTo(t, db.url)
		if _, err := listener.Exec(ctx, "LISTEN "+channel); err != nil {
			t.Fatal(err)
		}
		tx, err := db.conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, insertWrite, "quote-response-approvals-sandbox:us-east-2", "Event", `{"id":7}`); err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := listener.WaitForNotification(waitCtx); err != nil {
			t.Fatalf("no notification while the write was uncommitted: %v", err)
		}
		var arn, payload string
		if err := listener.QueryRow(ctx, `SELECT function_arn, payload::text FROM localaws.lambda_invocations`).Scan(&arn, &payload); err != nil {
			t.Fatalf("invocation not visible while the write was uncommitted: %v", err)
		}
		if arn != "quote-response-approvals-sandbox:us-east-2" || payload != `{"id":7}` {
			t.Errorf("recorded %s %s, want quote-response-approvals-sandbox:us-east-2 {\"id\":7}", arn, payload)
		}
	})

	t.Run("immediate mode keeps the invocation when the write rolls back", func(t *testing.T) {
		db := installedDatabase(t, immediate)
		tx, err := db.conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, insertWrite, "payment-update-notifications-sandbox:us-east-2", "Event", `{}`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		got := db.invocations(t)
		if len(got) != 1 || got[0].arn != "payment-update-notifications-sandbox:us-east-2" || got[0].status != "pending" {
			t.Errorf("invocations after the rollback = %+v, want one pending for payment-update-notifications-sandbox:us-east-2", got)
		}
		var writes int
		if err := db.conn.QueryRow(ctx, `SELECT count(*) FROM writes`).Scan(&writes); err != nil || writes != 0 {
			t.Errorf("writes = %d (%v), want the write rolled back", writes, err)
		}
	})

	t.Run("immediate mode falls back to after-commit with a notice for a role dblink refuses", func(t *testing.T) {
		role := createRole(t) // first, so it is dropped after the database
		db := installedDatabase(t, immediate)
		if _, err := db.conn.Exec(ctx, fmt.Sprintf(`
			GRANT USAGE ON SCHEMA localaws, aws_lambda, aws_commons TO %[1]s;
			GRANT SELECT, INSERT ON ALL TABLES IN SCHEMA localaws TO %[1]s;
			GRANT USAGE ON ALL SEQUENCES IN SCHEMA localaws TO %[1]s;
			GRANT SELECT, INSERT ON writes TO %[1]s;
			GRANT USAGE ON SEQUENCE writes_id_seq TO %[1]s`, role.name)); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var notices []string
		cfg, err := pgx.ParseConfig(role.url(db.url))
		if err != nil {
			t.Fatal(err)
		}
		cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
			mu.Lock()
			defer mu.Unlock()
			notices = append(notices, n.Message)
		}
		app, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { app.Close(ctx) })

		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, insertWrite, "payment-update-notifications-sandbox:us-east-2", "Event", `{}`); err != nil {
			t.Fatalf("the write failed instead of falling back: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if got := len(db.invocations(t)); got != 0 {
			t.Errorf("recorded %d invocations after the rollback, want 0 (after-commit)", got)
		}
		mu.Lock()
		defer mu.Unlock()
		want := "localaws: could not record the invocation of payment-update-notifications-sandbox outside this transaction ("
		if len(notices) != 1 || !strings.HasPrefix(notices[0], want) {
			t.Errorf("notices = %q, want one starting %q", notices, want)
		}
	})

	t.Run("immediate mode falls back to after-commit when the installing role cannot create dblink", func(t *testing.T) {
		role := createRole(t)
		dbURL := role.url(createDatabase(t, role.name))
		on, err := Install(ctx, dbURL, immediate)
		if err != nil {
			t.Fatal(err)
		}
		if on {
			t.Fatal("Install reported immediate dispatch without dblink")
		}
		db := &shimDB{url: dbURL, conn: connectTo(t, dbURL)}
		db.createWrites(t)
		tx, err := db.conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, insertWrite, "payment-update-notifications-sandbox:us-east-2", "Event", `{}`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if got := len(db.invocations(t)); got != 0 {
			t.Errorf("recorded %d invocations after the rollback, want 0 (after-commit)", got)
		}
	})
}

// shimDB is a fresh database with the shim installed and a `writes` table
// whose trigger invokes the function each row names, as an RDS trigger would.
type shimDB struct {
	url  string
	conn *pgx.Conn
}

const insertWrite = `INSERT INTO writes (arn, invocation_type, payload) VALUES ($1, $2, $3::json)`

func installedDatabase(t *testing.T, s Settings) *shimDB {
	t.Helper()
	dbURL := createDatabase(t, "")
	if _, err := Install(context.Background(), dbURL, s); err != nil {
		t.Fatal(err)
	}
	db := &shimDB{url: dbURL, conn: connectTo(t, dbURL)}
	db.createWrites(t)
	return db
}

func (db *shimDB) createWrites(t *testing.T) {
	t.Helper()
	if _, err := db.conn.Exec(context.Background(), `
		CREATE TABLE writes (id serial PRIMARY KEY, arn text, invocation_type text, payload json);
		CREATE FUNCTION invoke_for_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  PERFORM aws_lambda.invoke(NEW.arn, NEW.payload, NEW.invocation_type);
		  RETURN NEW;
		END
		$$;
		CREATE TRIGGER writes_invoke AFTER INSERT ON writes FOR EACH ROW EXECUTE FUNCTION invoke_for_write();`); err != nil {
		t.Fatal(err)
	}
}

func (db *shimDB) write(ctx context.Context, arn, invocationType, payload string) error {
	_, err := db.conn.Exec(ctx, insertWrite, arn, invocationType, payload)
	return err
}

type invocation struct {
	arn, status, error string
}

func (db *shimDB) invocations(t *testing.T) []invocation {
	t.Helper()
	rows, err := db.conn.Query(context.Background(), `
		SELECT function_arn, status, coalesce(error, '') FROM localaws.lambda_invocations ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (invocation, error) {
		var inv invocation
		err := row.Scan(&inv.arn, &inv.status, &inv.error)
		return inv, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (db *shimDB) wantNothingWritten(t *testing.T) {
	t.Helper()
	var writes int
	if err := db.conn.QueryRow(context.Background(), `SELECT count(*) FROM writes`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Errorf("%d rows written, want the write rolled back", writes)
	}
	if got := len(db.invocations(t)); got != 0 {
		t.Errorf("recorded %d invocations, want 0", got)
	}
}

// jsonString is a JSON string exactly n bytes long, quotes included.
func jsonString(n int) string {
	return `"` + strings.Repeat("x", n-2) + `"`
}

func wantError(t *testing.T, err error, message string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("err = %v, want a Postgres error %q", err, message)
	}
	if pgErr.Message != message {
		t.Errorf("error = %q, want %q", pgErr.Message, message)
	}
}

func adminURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("LOCALAWS_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("LOCALAWS_TEST_POSTGRES_URL is not set")
	}
	return raw
}

var dbCounter struct {
	sync.Mutex
	n int
}

func uniqueName(prefix string) string {
	dbCounter.Lock()
	defer dbCounter.Unlock()
	dbCounter.n++
	return fmt.Sprintf("%s_%d_%d", prefix, os.Getpid(), dbCounter.n)
}

// createDatabase makes an empty database (owned by owner, if given) and
// returns the admin URL pointed at it; it is dropped when the test ends.
func createDatabase(t *testing.T, owner string) string {
	t.Helper()
	admin := adminURL(t)
	name := uniqueName("localaws_pgbridge")
	stmt := "CREATE DATABASE " + name
	if owner != "" {
		stmt += " OWNER " + owner
	}
	adminExec(t, admin, stmt)
	t.Cleanup(func() { adminExec(t, admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

type testRole struct {
	name, password string
}

// url is rawURL with this role's credentials.
func (r testRole) url(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	u.User = url.UserPassword(r.name, r.password)
	return u.String()
}

// createRole makes a login role that is not a superuser; it is dropped when
// the test ends, after any database created later in the test.
func createRole(t *testing.T) testRole {
	t.Helper()
	admin := adminURL(t)
	role := testRole{name: uniqueName("localaws_app"), password: "localaws-app"}
	adminExec(t, admin, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, role.name, role.password))
	t.Cleanup(func() { adminExec(t, admin, "DROP ROLE IF EXISTS "+role.name) })
	return role
}

// adminExec runs one statement on a connection of its own.
func adminExec(t *testing.T, admin, statement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, statement); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func connectTo(t *testing.T, rawURL string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), rawURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}
