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
	AllowedHosts  []string
	PendingMaxAge time.Duration
	Lambda        *lambda.Manager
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

// Install puts the shim in place.
func Install(ctx context.Context, rawURL string, allowed []string) error {
	if err := CheckLocal(rawURL, allowed); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, rawURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	var hasRealExtension bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'aws_lambda')`).Scan(&hasRealExtension); err != nil {
		return err
	}
	if hasRealExtension {
		return errors.New("this database has the real aws_lambda extension (it is RDS); refusing to replace it")
	}
	_, err = conn.Exec(ctx, shimSQL)
	return err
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
	if err := Install(ctx, b.URL, b.AllowedHosts); err != nil {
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
	logx.Printf("postgres", "aws_lambda.invoke shim installed on %s; triggers now invoke local functions", Redacted(b.URL))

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
// the shim's "<name>:<region>", a full ARN, or a bare name.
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
