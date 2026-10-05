package scenarios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/semper-aviation/localaws/internal/pgbridge"
)

// DB is the Postgres the scenarios' SQL runs on: the one the trigger bridge
// uses. Only a local database is ever connected to.
type DB struct {
	URL          string
	AllowedHosts []string
	// Off says why there is no database, for the error a SQL step gets.
	Off string
}

const (
	// maxRows is how many rows of each statement a run keeps.
	maxRows = 100
	// statementTimeout bounds each statement of a step.
	statementTimeout = "60s"
)

var errNoDatabase = errors.New("this localaws has no Postgres connection")

func (d DB) connect(ctx context.Context, application string) (*pgx.Conn, error) {
	if d.URL == "" {
		if d.Off != "" {
			return nil, fmt.Errorf("%w: %s", errNoDatabase, d.Off)
		}
		return nil, errNoDatabase
	}
	// The bridge's own check: a scenario must never write to RDS.
	if err := pgbridge.CheckLocal(d.URL, d.AllowedHosts); err != nil {
		return nil, fmt.Errorf("refusing to run scenario SQL: %w", err)
	}
	cfg, err := pgx.ParseConfig(d.URL)
	if err != nil {
		return nil, err
	}
	cfg.RuntimeParams["application_name"] = clipText(application, 63)
	return pgx.ConnectConfig(ctx, cfg)
}

// statementResult is what one statement did.
type statementResult struct {
	Command       string           `json:"command"`
	RowsAffected  int64            `json:"rowsAffected"`
	Columns       []string         `json:"columns,omitempty"`
	Rows          []map[string]any `json:"rows"`
	RowsTruncated bool             `json:"rowsTruncated,omitempty"`
}

// triggered is an invocation a trigger recorded through the aws_lambda
// shim while the step ran.
type triggered struct {
	ID             int64  `json:"id"`
	Function       string `json:"function"`
	InvocationType string `json:"invocationType"`
}

// sqlOutput is a SQL step's output. Rows are the last statement's that
// returned any columns, so {{steps.N.rows.0.id}} reads a RETURNING clause.
type sqlOutput struct {
	Statements   []statementResult `json:"statements"`
	Rows         []map[string]any  `json:"rows"`
	RowsAffected int64             `json:"rowsAffected"`
	Triggered    []triggered       `json:"triggered"`
	RolledBack   bool              `json:"rolledBack,omitempty"`
}

type boundStatement struct {
	sql  string
	args []any
}

// execSQL runs the statements in one transaction, and rolls it back for a
// dry run. Deferred constraints and triggers are fired before the end, so
// the invocations they would make are listed, and a dry run reports what
// committing would raise.
func (d DB) execSQL(ctx context.Context, application string, statements []boundStatement, dryRun bool) (sqlOutput, error) {
	out := sqlOutput{Statements: []statementResult{}, Rows: []map[string]any{}, Triggered: []triggered{}}
	conn, err := d.connect(ctx, application)
	if err != nil {
		return out, err
	}
	defer conn.Close(context.Background())
	tx, err := conn.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+statementTimeout+"'"); err != nil {
		return out, err
	}
	var shim bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('localaws.lambda_invocations') IS NOT NULL AND to_regclass('localaws.settings') IS NOT NULL`).Scan(&shim); err != nil {
		return out, err
	}
	var before int64
	if shim {
		if dryRun {
			// With postgres.immediate the shim records over a loopback
			// connection that survives the rollback; for this transaction
			// only, record in it instead.
			if _, err := tx.Exec(ctx, `UPDATE localaws.settings SET value = 'after_commit' WHERE key = 'dispatch'`); err != nil {
				return out, err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM localaws.lambda_invocations`).Scan(&before); err != nil {
			return out, err
		}
	}
	for i, st := range statements {
		res, err := runStatement(ctx, tx, st)
		if err != nil {
			if len(statements) > 1 {
				return out, fmt.Errorf("statement %d: %w", i, describe(err))
			}
			return out, describe(err)
		}
		out.Statements = append(out.Statements, res)
		out.RowsAffected += res.RowsAffected
		if len(res.Columns) > 0 {
			out.Rows = res.Rows
		}
	}
	if _, err := tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return out, describe(err)
	}
	if shim {
		rows, err := tx.Query(ctx, `
			SELECT id, localaws.function_name(function_arn), invocation_type
			FROM localaws.lambda_invocations WHERE id > $1 ORDER BY id LIMIT 100`, before)
		if err != nil {
			return out, err
		}
		got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (triggered, error) {
			var t triggered
			err := row.Scan(&t.ID, &t.Function, &t.InvocationType)
			return t, err
		})
		if err != nil {
			return out, err
		}
		out.Triggered = append(out.Triggered, got...)
	}
	if dryRun {
		out.RolledBack = true
		return out, tx.Rollback(ctx)
	}
	return out, describe(tx.Commit(ctx))
}

func runStatement(ctx context.Context, tx pgx.Tx, st boundStatement) (statementResult, error) {
	res := statementResult{Rows: []map[string]any{}}
	// Text results: Postgres's own rendering of every type, made JSON below.
	args := append([]any{pgx.QueryResultFormats{pgx.TextFormatCode}}, st.args...)
	rows, err := tx.Query(ctx, st.sql, args...)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	fields := rows.FieldDescriptions()
	for _, f := range fields {
		res.Columns = append(res.Columns, f.Name)
	}
	for rows.Next() {
		if len(res.Rows) >= maxRows {
			res.RowsTruncated = true
			continue
		}
		res.Rows = append(res.Rows, rowValues(fields, rows.RawValues()))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	tag := rows.CommandTag()
	res.Command = tag.String()
	// A SELECT's count is of the rows it returned, which changed nothing.
	if !tag.Select() {
		res.RowsAffected = tag.RowsAffected()
	}
	return res, nil
}

// Type OIDs whose text is already JSON.
const (
	oidBool    = 16
	oidInt8    = 20
	oidInt2    = 21
	oidInt4    = 23
	oidOID     = 26
	oidJSON    = 114
	oidFloat4  = 700
	oidFloat8  = 701
	oidNumeric = 1700
	oidJSONB   = 3802
)

// rowValues makes a text-format row JSON: numbers as numbers, booleans,
// json and jsonb as themselves, everything else as Postgres writes it.
func rowValues(fields []pgconn.FieldDescription, raw [][]byte) map[string]any {
	row := make(map[string]any, len(fields))
	for i, f := range fields {
		if i >= len(raw) || raw[i] == nil {
			row[f.Name] = nil
			continue
		}
		text := string(raw[i])
		switch f.DataTypeOID {
		case oidBool:
			row[f.Name] = text == "t"
		case oidInt2, oidInt4, oidInt8, oidOID, oidFloat4, oidFloat8, oidNumeric:
			if json.Valid(raw[i]) {
				row[f.Name] = json.Number(text)
			} else {
				row[f.Name] = text // NaN, Infinity
			}
		case oidJSON, oidJSONB:
			var v any
			if unmarshalNumbers(raw[i], &v) == nil {
				row[f.Name] = v
			} else {
				row[f.Name] = text
			}
		default:
			row[f.Name] = text
		}
	}
	return row
}

// holds runs a wait condition once, read-only: it holds when the first row's
// first column is neither false nor NULL.
func holds(ctx context.Context, conn *pgx.Conn, st boundStatement) (bool, map[string]any, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+statementTimeout+"'"); err != nil {
		return false, nil, err
	}
	res, err := runStatement(ctx, tx, st)
	if err != nil {
		return false, nil, describe(err)
	}
	if len(res.Rows) == 0 || len(res.Columns) == 0 {
		return false, nil, nil
	}
	first := res.Rows[0][res.Columns[0]]
	return first != nil && first != false, res.Rows[0], nil
}

// choices runs a parameter's choices query, read-only: the first column is
// the value, the second (if any) its label.
func (d DB) choices(ctx context.Context, query string) ([]Choice, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := d.connect(ctx, "localaws scenario choices")
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.Background())
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'"); err != nil {
		return nil, err
	}
	res, err := runStatement(ctx, tx, boundStatement{sql: query})
	if err != nil {
		return nil, describe(err)
	}
	out := make([]Choice, 0, len(res.Rows))
	for _, row := range res.Rows {
		if len(res.Columns) == 0 || row[res.Columns[0]] == nil {
			continue
		}
		c := Choice{Value: stringify(row[res.Columns[0]])}
		if len(res.Columns) > 1 {
			c.Label = stringify(row[res.Columns[1]])
		}
		out = append(out, c)
	}
	return out, nil
}

// describe adds a Postgres error's detail and hint, which say what to fix.
func describe(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	parts := []string{pgErr.Message}
	if pgErr.Detail != "" {
		parts = append(parts, pgErr.Detail)
	}
	if pgErr.Hint != "" {
		parts = append(parts, "hint: "+pgErr.Hint)
	}
	return fmt.Errorf("%s (SQLSTATE %s)", strings.Join(parts, "; "), pgErr.Code)
}
