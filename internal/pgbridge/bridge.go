// Package pgbridge gives a local Postgres the RDS "invoke a Lambda from a
// trigger" ability: it installs shim.sql and runs the recorded invocations.
package pgbridge

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
)

//go:embed shim.sql
var shimSQL string

const channel = "localaws_lambda_invoke"

// Bridge listens for trigger invocations and runs them.
type Bridge struct {
	URL           string
	Settings      Settings
	PendingMaxAge time.Duration
	Lambda        *lambda.Manager

	// recovered is set once a session has cleaned up after the previous
	// process (failAbandoned, expireStale); Run's goroutine owns it.
	recovered bool

	mu         sync.Mutex
	inflight   map[int64]bool // claimed and not yet recorded
	stopped    bool
	statusConn *pgx.Conn
}

// Settings are what Install records for the shim.
type Settings struct {
	AllowedHosts []string
	// Functions are the functions localaws runs; ExternalFunctions exist in
	// AWS but not in this project, so their invocations are recorded as
	// unrouted. A trigger naming any other function raises, as on RDS;
	// with neither list, nothing is refused.
	Functions         []string
	ExternalFunctions []string
	// Environment is the suffix a function name may leave off, as
	// lambda.Manager.Resolve allows.
	Environment string
	// Immediate records each invocation over a dblink loopback connection,
	// so it is delivered before the write commits and survives a rollback.
	Immediate bool
}

// external reports whether name is one of ExternalFunctions, matched the
// way the shim matches it.
func (s Settings) external(name string) bool {
	return slices.Contains(s.ExternalFunctions, name) || slices.Contains(s.ExternalFunctions, name+"-"+s.Environment)
}

// CheckLocal refuses anything but allowed (local) hosts, so the shim can
// never replace aws_lambda.invoke on RDS. Every host of a multi-host URL is
// checked: pgx falls back to the next when one is down.
func CheckLocal(rawURL string, allowed []string) error {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return err
	}
	hosts := []string{cfg.Host}
	for _, f := range cfg.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, host := range hosts {
		if !isLocal(host, allowed) {
			return fmt.Errorf("refusing to install the aws_lambda shim on %s: only local databases (%s) are allowed", host, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func isLocal(host string, allowed []string) bool {
	if strings.HasPrefix(host, "/") {
		return true // unix socket
	}
	if slices.Contains(allowed, host) {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// URLFromEnv builds a connection URL from POSTGRES_HOST, _PORT, _USERNAME,
// _PASSWORD, _DATABASE_NAME and _SSL in the env files.
func URLFromEnv(env map[string]string) (string, error) {
	host := env["POSTGRES_HOST"]
	if host == "" {
		return "", errors.New("POSTGRES_HOST is not set in the env files")
	}
	port := env["POSTGRES_PORT"]
	if port == "" {
		port = "5432"
	}
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(env["POSTGRES_USERNAME"], env["POSTGRES_PASSWORD"]),
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + env["POSTGRES_DATABASE_NAME"],
	}
	query := url.Values{}
	if env["POSTGRES_SSL"] == "true" {
		query.Set("sslmode", "require")
	} else {
		query.Set("sslmode", "disable")
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// dsnSecret matches a password or sslpassword in a keyword/value
// connection string, quoted (an unterminated quote runs to the end) or not.
var dsnSecret = regexp.MustCompile(`\b((?:ssl)?password\s*=\s*)(?:'(?:[^'\\]|\\.)*'|'.*|\S+)`)

// Redacted hides the passwords in a connection string, URL or keyword/value
// form, for logging.
func Redacted(raw string) string {
	if !strings.HasPrefix(raw, "postgres://") && !strings.HasPrefix(raw, "postgresql://") {
		return dsnSecret.ReplaceAllString(raw, "${1}xxxxx")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable url>"
	}
	query := u.Query()
	for _, key := range []string{"password", "sslpassword"} {
		if query.Has(key) {
			query.Set(key, "xxxxx")
			u.RawQuery = query.Encode()
		}
	}
	return u.Redacted()
}

// Install puts the shim in place and records s for it. It reports whether
// invocations are dispatched immediately: when s.Immediate is set but dblink
// cannot be used, it warns and falls back to dispatching after the commit.
func Install(ctx context.Context, rawURL string, s Settings) (bool, error) {
	if err := CheckLocal(rawURL, s.AllowedHosts); err != nil {
		return false, err
	}
	conn, err := pgx.Connect(ctx, rawURL)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)
	var hasRealExtension bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'aws_lambda')`).Scan(&hasRealExtension); err != nil {
		return false, err
	}
	if hasRealExtension {
		return false, errors.New("this database has the real aws_lambda extension (it is RDS); refusing to replace it")
	}
	if _, err := conn.Exec(ctx, shimSQL); err != nil {
		return false, err
	}
	immediate := false
	if s.Immediate {
		if err := enableImmediate(ctx, conn); err != nil {
			logx.Warnf("postgres", "postgres.immediate is on, but %v; trigger invocations are delivered after the write commits instead", err)
		} else {
			immediate = true
		}
	}
	dispatch := "after_commit"
	if immediate {
		dispatch = "immediate"
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// Replaced as a whole, so a function removed from the manifest raises.
		if _, err := tx.Exec(ctx, `DELETE FROM localaws.functions`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO localaws.functions (name)
			SELECT DISTINCT unnest($1::text[])
			ON CONFLICT DO NOTHING`, slices.Concat(s.Functions, s.ExternalFunctions)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO localaws.settings (key, value) VALUES ('dispatch', $1), ('environment', $2)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, dispatch, s.Environment)
		return err
	})
	if err != nil {
		return false, err
	}
	return immediate, nil
}

// enableImmediate creates dblink and checks that this role can open the
// loopback connection the shim uses.
func enableImmediate(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS dblink SCHEMA localaws`); err != nil {
		return fmt.Errorf("the dblink extension could not be created (%w)", err)
	}
	if _, err := conn.Exec(ctx, `SELECT localaws.loopback_exec('DO $$BEGIN END$$')`); err != nil {
		return fmt.Errorf("the dblink loopback connection failed (%w)", err)
	}
	return nil
}

// reconnectDelay is how long Run waits before reconnecting.
var reconnectDelay = 3 * time.Second

// interrupted is recorded for an invocation localaws stopped before it
// finished, whether running or waiting to retry.
const interrupted = "localaws stopped before the invocation finished; it was not retried"

// Run installs the shim, then processes invocations until ctx is done,
// reconnecting if the database restarts. Before it returns, it marks the
// invocations still running failed, so call it to completion before shutting
// the Lambda manager down.
func (b *Bridge) Run(ctx context.Context) {
	defer b.stop()
	for ctx.Err() == nil {
		err := b.session(ctx)
		if ctx.Err() != nil {
			return
		}
		logx.Warnf("postgres", "%v; reconnecting in %s", err, reconnectDelay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconnectDelay):
		}
	}
}

func (b *Bridge) session(ctx context.Context) error {
	immediate, err := Install(ctx, b.URL, b.Settings)
	if err != nil {
		return fmt.Errorf("installing the aws_lambda shim on %s: %w", Redacted(b.URL), err)
	}
	conn, err := pgx.Connect(ctx, b.URL)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return err
	}
	when := "once the writing transaction commits"
	if immediate {
		when = "immediately, as RDS does"
	}
	logx.Printf("postgres", "aws_lambda.invoke shim installed on %s; triggers now invoke local functions %s", Redacted(b.URL), when)

	// Until this has succeeded once, nothing may be claimed: a session that
	// failed earlier (the database still starting) must not let the next one
	// replay what was queued while localaws was down.
	if !b.recovered {
		if err := b.failAbandoned(ctx, conn); err != nil {
			return err
		}
		if err := b.expireStale(ctx, conn); err != nil {
			return err
		}
		b.recovered = true
	}
	if err := b.drain(ctx, conn); err != nil {
		return err
	}
	for {
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := conn.WaitForNotification(waitCtx)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// Drain on every notification and every 5s, so nothing is missed
		// while a previous batch was being claimed.
		if err := b.drain(ctx, conn); err != nil {
			return err
		}
	}
}

// failAbandoned fails the invocations a previous localaws process claimed
// but did not finish (it was killed, or could not reach the database as it
// stopped). They are not run again: the function may have done part of its
// work, and replaying it unasked is what expireStale exists to prevent.
func (b *Bridge) failAbandoned(ctx context.Context, conn *pgx.Conn) error {
	tag, err := conn.Exec(ctx, `
		UPDATE localaws.lambda_invocations
		SET status = 'failed', finished_at = now(), error = $1
		WHERE status = 'running'`, interrupted)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		logx.Warnf("postgres", "marked %d trigger invocation(s) failed that a previous localaws left running", n)
	}
	return nil
}

// expireStale skips invocations queued long before localaws started, so a
// restart does not suddenly replay yesterday's triggers.
func (b *Bridge) expireStale(ctx context.Context, conn *pgx.Conn) error {
	tag, err := conn.Exec(ctx, `
		UPDATE localaws.lambda_invocations
		SET status = 'skipped', error = 'queued while localaws was not running'
		WHERE status = 'pending' AND created_at < now() - make_interval(secs => $1)`,
		b.PendingMaxAge.Seconds())
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n > 0 {
		logx.Warnf("postgres", "skipped %d trigger invocation(s) older than %s that were queued while localaws was down", n, b.PendingMaxAge)
	}
	return nil
}

type claimed struct {
	id             int64
	arn            string
	invocationType string
	payload        string
}

// outcome is the final status recorded on an invocation's row.
type outcome struct {
	id                         int64
	status, requestID, message string
}

func (b *Bridge) drain(ctx context.Context, conn *pgx.Conn) error {
	rows, err := conn.Query(ctx, `
		UPDATE localaws.lambda_invocations
		SET status = 'running', started_at = now()
		WHERE id IN (
			SELECT id FROM localaws.lambda_invocations
			WHERE status = 'pending' ORDER BY id
			FOR UPDATE SKIP LOCKED LIMIT 100)
		RETURNING id, function_arn, invocation_type, payload::text`)
	if err != nil {
		return err
	}
	var batch []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.arn, &c.invocationType, &c.payload); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortFunc(batch, func(a, b claimed) int { return cmp.Compare(a.id, b.id) })
	var unrouted []outcome
	for _, c := range batch {
		if o, ok := b.dispatch(c); ok {
			unrouted = append(unrouted, o)
		}
	}
	if len(unrouted) == 0 {
		return nil
	}
	return record(ctx, conn, unrouted)
}

// dispatch starts c and returns its outcome when it cannot be run. Event
// invocations are queued with Lambda's async limit and retries; a
// RequestResponse one runs once with the synchronous limit, as Lambda runs
// it, though nothing waits for it because the shim has already returned.
func (b *Bridge) dispatch(c claimed) (outcome, bool) {
	name := FunctionName(c.arn)
	source := fmt.Sprintf("postgres trigger (localaws.lambda_invocations #%d)", c.id)
	b.track(c.id)
	if c.invocationType == "RequestResponse" {
		go func() {
			res, err := b.Lambda.Invoke(context.Background(), name, []byte(c.payload), source)
			if err != nil {
				b.finish(b.unrouted(c.id, name, err))
				return
			}
			b.finish(resultOutcome(c.id, res))
		}()
		return outcome{}, false
	}
	err := b.Lambda.InvokeAsync(name, []byte(c.payload), source, func(res *lambda.Result) {
		b.finish(resultOutcome(c.id, res))
	})
	if err != nil {
		b.untrack(c.id)
		return b.unrouted(c.id, name, err), true
	}
	return outcome{}, false
}

func resultOutcome(id int64, res *lambda.Result) outcome {
	if res.Failed() {
		return outcome{id, "failed", res.RequestID, res.ErrorType + ": " + res.ErrorMessage}
	}
	return outcome{id, "succeeded", res.RequestID, ""}
}

// unrouted is the outcome of an invocation the manager refused.
func (b *Bridge) unrouted(id int64, name string, err error) outcome {
	if errors.Is(err, lambda.ErrUnknownFunction) && b.Settings.external(name) {
		logx.Printf("postgres", "trigger invocation #%d for %s not run: it is in postgres.externalFunctions", id, name)
		return outcome{id, "unrouted", "", name + " is in postgres.externalFunctions: it runs in AWS, not in this project"}
	}
	logx.Warnf("postgres", "trigger invocation #%d for %s not run: %v", id, name, err)
	return outcome{id, "unrouted", "", err.Error()}
}

func (b *Bridge) track(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inflight == nil {
		b.inflight = map[int64]bool{}
	}
	b.inflight[id] = true
}

func (b *Bridge) untrack(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.inflight, id)
}

// finish records an invocation's outcome, unless stop already recorded it
// as interrupted.
func (b *Bridge) finish(o outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	delete(b.inflight, o.id)
	if err := b.recordLocked([]outcome{o}); err != nil {
		logx.Warnf("postgres", "recording invocation #%d: %v", o.id, err)
	}
}

// stop marks the invocations still running or waiting to retry failed:
// once the Lambda manager shuts down, nothing would record them.
func (b *Bridge) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	if len(b.inflight) > 0 {
		outcomes := make([]outcome, 0, len(b.inflight))
		for id := range b.inflight {
			outcomes = append(outcomes, outcome{id, "failed", "", interrupted})
		}
		if err := b.recordLocked(outcomes); err != nil {
			logx.Warnf("postgres", "recording %d interrupted trigger invocation(s): %v; they are marked failed when localaws next starts", len(outcomes), err)
		} else {
			logx.Warnf("postgres", "marked %d trigger invocation(s) failed: localaws stopped before they finished", len(outcomes))
		}
		clear(b.inflight)
	}
	if b.statusConn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = b.statusConn.Close(ctx)
		b.statusConn = nil
	}
}

// recordLocked writes outcomes over one connection kept for the purpose
// rather than one per outcome. b.mu must be held.
func (b *Bridge) recordLocked(outcomes []outcome) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if b.statusConn != nil {
		if record(ctx, b.statusConn, outcomes) == nil {
			return nil
		}
		// The kept connection may have died with a database restart.
		_ = b.statusConn.Close(ctx)
		b.statusConn = nil
	}
	conn, err := pgx.Connect(ctx, b.URL)
	if err != nil {
		return err
	}
	if err := record(ctx, conn, outcomes); err != nil {
		_ = conn.Close(ctx)
		return err
	}
	b.statusConn = conn
	return nil
}

// record writes outcomes in one statement. Only running rows are updated, so
// a late result never overwrites what failAbandoned or stop recorded.
func record(ctx context.Context, conn *pgx.Conn, outcomes []outcome) error {
	ids := make([]int64, len(outcomes))
	statuses := make([]string, len(outcomes))
	requestIDs := make([]string, len(outcomes))
	messages := make([]string, len(outcomes))
	for i, o := range outcomes {
		ids[i], statuses[i], requestIDs[i], messages[i] = o.id, o.status, o.requestID, o.message
	}
	_, err := conn.Exec(ctx, `
		UPDATE localaws.lambda_invocations i
		SET status = o.status, finished_at = now(), request_id = NULLIF(o.request_id, ''), error = NULLIF(o.error, '')
		FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS o(id, status, request_id, error)
		WHERE i.id = o.id AND i.status = 'running'`, ids, statuses, requestIDs, messages)
	return err
}

// FunctionName extracts the function from what the shim recorded: a name or
// a partial or full ARN, any of them with a qualifier and the shim's
// ":<region>" after it. Function names contain no colon, so the name ends
// at the first one. The shim's localaws.function_name must match it.
func FunctionName(arn string) string {
	if _, after, ok := strings.Cut(arn, ":function:"); ok {
		arn = after
	}
	name, _, _ := strings.Cut(arn, ":")
	return name
}
