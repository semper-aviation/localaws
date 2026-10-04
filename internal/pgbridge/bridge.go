// Package pgbridge gives a local Postgres the RDS "invoke a Lambda from a
// trigger" ability: it installs shim.sql and runs the recorded invocations.
package pgbridge

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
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

// CheckLocal refuses anything but an allowed (local) host, so the shim can
// never replace aws_lambda.invoke on RDS.
func CheckLocal(rawURL string, allowed []string) error {
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return err
	}
	host := cfg.Host
	if strings.HasPrefix(host, "/") {
		return nil // unix socket
	}
	if slices.Contains(allowed, host) {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing to install the aws_lambda shim on %s: only local databases (%s) are allowed", host, strings.Join(allowed, ", "))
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

// Redacted hides the password for logging.
func Redacted(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<unparseable url>"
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

// Run installs the shim, then processes invocations until ctx is done,
// reconnecting if the database restarts.
func (b *Bridge) Run(ctx context.Context) {
	first := true
	for ctx.Err() == nil {
		err := b.session(ctx, first)
		first = false
		if ctx.Err() != nil {
			return
		}
		logx.Warnf("postgres", "%v; reconnecting in 3s", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (b *Bridge) session(ctx context.Context, first bool) error {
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

	if first {
		if err := b.expireStale(ctx, conn); err != nil {
			return err
		}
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
	id      int64
	arn     string
	payload string
}

func (b *Bridge) drain(ctx context.Context, conn *pgx.Conn) error {
	rows, err := conn.Query(ctx, `
		UPDATE localaws.lambda_invocations
		SET status = 'running', started_at = now()
		WHERE id IN (
			SELECT id FROM localaws.lambda_invocations
			WHERE status = 'pending' ORDER BY id
			FOR UPDATE SKIP LOCKED LIMIT 100)
		RETURNING id, function_arn, payload::text`)
	if err != nil {
		return err
	}
	var batch []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.arn, &c.payload); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortFunc(batch, func(a, b claimed) int { return int(a.id - b.id) })
	for _, c := range batch {
		b.dispatch(c)
	}
	return nil
}

func (b *Bridge) dispatch(c claimed) {
	name := FunctionName(c.arn)
	source := fmt.Sprintf("postgres trigger (localaws.lambda_invocations #%d)", c.id)
	err := b.Lambda.InvokeAsync(name, []byte(c.payload), source, func(res *lambda.Result) {
		status, message := "succeeded", ""
		if res.Failed() {
			status, message = "failed", res.ErrorType+": "+res.ErrorMessage
		}
		b.finish(c.id, status, res.RequestID, message)
	})
	if errors.Is(err, lambda.ErrUnknownFunction) && b.Settings.external(name) {
		logx.Printf("postgres", "trigger invocation #%d for %s not run: it is in postgres.externalFunctions", c.id, name)
		b.finish(c.id, "unrouted", "", name+" is in postgres.externalFunctions: it runs in AWS, not in this project")
		return
	}
	if err != nil {
		logx.Warnf("postgres", "trigger invocation #%d for %s not run: %v", c.id, name, err)
		b.finish(c.id, "unrouted", "", err.Error())
	}
}

func (b *Bridge) finish(id int64, status, requestID, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, b.URL)
	if err != nil {
		logx.Warnf("postgres", "recording invocation #%d: %v", id, err)
		return
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `
		UPDATE localaws.lambda_invocations
		SET status = $2, finished_at = now(), request_id = NULLIF($3, ''), error = NULLIF($4, '')
		WHERE id = $1`, id, status, requestID, message)
	if err != nil {
		logx.Warnf("postgres", "recording invocation #%d: %v", id, err)
	}
}

// FunctionName extracts the function from what the trigger passed:
// the shim's "<name>:<region>", a full ARN, or a bare name. The shim's
// localaws.function_name must match it.
func FunctionName(arn string) string {
	if strings.HasPrefix(arn, "arn:") {
		if i := strings.Index(arn, ":function:"); i >= 0 {
			name := arn[i+len(":function:"):]
			if j := strings.Index(name, ":"); j >= 0 {
				name = name[:j]
			}
			return name
		}
	}
	if i := strings.LastIndex(arn, ":"); i >= 0 {
		return arn[:i]
	}
	return arn
}
