package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/pgbridge"
)

// These tests run SQL on a real Postgres: a database of their own on the
// server LOCALAWS_TEST_POSTGRES_URL points at (a superuser URL, as the
// pgbridge tests take).

var local = []string{"localhost", "127.0.0.1", "::1"}

// paymentsDB is a fresh database with a payments table shaped like a
// project's, two rows in it.
func paymentsDB(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	admin := os.Getenv("LOCALAWS_TEST_POSTGRES_URL")
	if admin == "" {
		t.Skip("LOCALAWS_TEST_POSTGRES_URL is not set")
	}
	name := uniqueName()
	adminExec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { adminExec(t, admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	conn, err := pgx.Connect(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	if _, err := conn.Exec(context.Background(), `
		CREATE TABLE payments (
		  id bigserial PRIMARY KEY, transfer_id text UNIQUE, status text NOT NULL, amount numeric(12,2) NOT NULL,
		  hold boolean NOT NULL DEFAULT false, details jsonb NOT NULL DEFAULT '{}', note text, updated_at timestamp);
		INSERT INTO payments (transfer_id, status, amount, details) VALUES
		  ('ach_1', 'pending', 125.50, '{"rail": "ach"}'), ('ach_2', 'pending', 9.99, '{}');`); err != nil {
		t.Fatal(err)
	}
	return u.String(), conn
}

var dbCounter struct {
	sync.Mutex
	n int
}

func uniqueName() string {
	dbCounter.Lock()
	defer dbCounter.Unlock()
	dbCounter.n++
	return fmt.Sprintf("localaws_scenarios_%d_%d", os.Getpid(), dbCounter.n)
}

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

func queryString(t *testing.T, conn *pgx.Conn, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func dbRunner(t *testing.T, dbURL, config string) *Runner {
	t.Helper()
	return New(mustSet(t, config), Deps{DB: DB{URL: dbURL, AllowedHosts: local}})
}

func sqlOut(t *testing.T, run Run, step int) map[string]any {
	t.Helper()
	out, ok := run.Steps[step].Output.(map[string]any)
	if !ok {
		t.Fatalf("step %d output = %#v (run %s: %s)", step, run.Steps[step].Output, run.Status, run.Error)
	}
	return out
}

func TestSQLSteps(t *testing.T) {
	dbURL, conn := paymentsDB(t)
	r := dbRunner(t, dbURL, `{
	  "ach-status": {"params": {"transferId": {"required": true}, "status": {"default": "settled"}}, "steps": [
	    {"id": "update", "sql": "UPDATE payments SET status = :status, updated_at = now() WHERE transfer_id = :transferId RETURNING id, status, amount, hold, details, note"},
	    {"sql": "UPDATE payments SET note = 'after ' || {{steps.update.rows.0.id}} || ' ' || ({{steps.update.rows.0.details}}::jsonb->>'rail') WHERE id = {{steps.update.rows.0.id}}"}
	  ]},
	  "note": {"params": {"text": {}}, "steps": [{"sql": "UPDATE payments SET note = :text WHERE transfer_id = 'ach_2'"}]},
	  "two": {"steps": [{"sql": ["UPDATE payments SET status = 'posted' WHERE transfer_id = 'ach_2'", "UPDATE payments SET status = NULL WHERE transfer_id = 'ach_2'"]}]},
	  "bad": {"steps": [{"sql": "UPDATE paymnts SET status = 'x'"}]}
	}`)

	t.Run("parameters are bound and RETURNING rows become JSON", func(t *testing.T) {
		run := runToEnd(t, r, "ach-status", map[string]string{"transferId": "ach_1"}, false)
		if run.Status != StatusSucceeded {
			t.Fatalf("run failed: %s", run.Error)
		}
		rows := sqlOut(t, run, 0)["rows"].([]any)
		want := map[string]any{"id": json.Number("1"), "status": "settled", "amount": json.Number("125.50"), "hold": false,
			"details": map[string]any{"rail": "ach"}, "note": nil}
		if len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
			t.Fatalf("rows = %#v", rows)
		}
		if run.Steps[0].Summary != "1 row returned, 1 row affected" {
			t.Errorf("summary = %q", run.Steps[0].Summary)
		}
		if run.Steps[1].Summary != "1 row affected" {
			t.Errorf("summary = %q", run.Steps[1].Summary)
		}
		if got := queryString(t, conn, `SELECT status || ' ' || note FROM payments WHERE id = 1`); got != "settled after 1 ach" {
			t.Fatalf("payment 1 is %q", got)
		}
	})

	t.Run("a value is never SQL", func(t *testing.T) {
		evil := `x'; UPDATE payments SET status = 'hacked'; --`
		if run := runToEnd(t, r, "note", map[string]string{"text": evil}, false); run.Status != StatusSucceeded {
			t.Fatalf("run failed: %s", run.Error)
		}
		if got := queryString(t, conn, `SELECT note FROM payments WHERE transfer_id = 'ach_2'`); got != evil {
			t.Fatalf("note = %q", got)
		}
		if got := queryString(t, conn, `SELECT count(*)::text FROM payments WHERE status = 'hacked'`); got != "0" {
			t.Fatalf("%s payments hacked", got)
		}
	})

	t.Run("statements share one transaction", func(t *testing.T) {
		run := runToEnd(t, r, "two", nil, false)
		if run.Status != StatusFailed || !strings.Contains(run.Error, "statement 1: ") || !strings.Contains(run.Error, `null value in column "status"`) {
			t.Fatalf("run %s: %s", run.Status, run.Error)
		}
		if got := queryString(t, conn, `SELECT status FROM payments WHERE transfer_id = 'ach_2'`); got != "pending" {
			t.Fatalf("the first statement committed: status %q", got)
		}
	})

	t.Run("a Postgres error stops the run", func(t *testing.T) {
		run := runToEnd(t, r, "bad", nil, false)
		if run.Status != StatusFailed || !strings.Contains(run.Error, `relation "paymnts" does not exist (SQLSTATE 42P01)`) {
			t.Fatalf("run %s: %s", run.Status, run.Error)
		}
	})

	t.Run("a dry run shows the change and rolls it back", func(t *testing.T) {
		run := runToEnd(t, r, "ach-status", map[string]string{"transferId": "ach_2", "status": "returned"}, true)
		if run.Status != StatusSucceeded || stepStatuses(run) != "ok,ok" {
			t.Fatalf("run %s (%s): %s", run.Status, stepStatuses(run), run.Error)
		}
		out := sqlOut(t, run, 0)
		if out["rolledBack"] != true || out["rows"].([]any)[0].(map[string]any)["status"] != "returned" {
			t.Fatalf("output = %v", out)
		}
		if !strings.HasSuffix(run.Steps[1].Summary, "rolled back (dry run)") {
			t.Errorf("summary = %q", run.Steps[1].Summary)
		}
		if got := queryString(t, conn, `SELECT status FROM payments WHERE transfer_id = 'ach_2'`); got != "pending" {
			t.Fatalf("a dry run changed the payment to %q", got)
		}
	})

	t.Run("a SELECT changes nothing", func(t *testing.T) {
		r := dbRunner(t, dbURL, `{"read": {"steps": [{"sql": "SELECT id FROM payments ORDER BY id"}]}}`)
		run := runToEnd(t, r, "read", nil, false)
		if run.Steps[0].Summary != "2 rows returned, 0 rows affected" {
			t.Fatalf("summary = %q (%s)", run.Steps[0].Summary, run.Error)
		}
	})

	t.Run("choices come from a query", func(t *testing.T) {
		got, err := r.Choices(context.Background(), Param{Query: "SELECT transfer_id, 'payment ' || id || ' · ' || amount FROM payments ORDER BY id"})
		if err != nil {
			t.Fatal(err)
		}
		want := []Choice{{Value: "ach_1", Label: "payment 1 · 125.50"}, {Value: "ach_2", Label: "payment 2 · 9.99"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("choices = %+v", got)
		}
		if _, err := r.Choices(context.Background(), Param{Query: "DELETE FROM payments RETURNING transfer_id"}); err == nil || !strings.Contains(err.Error(), "read-only transaction") {
			t.Fatalf("a choices query wrote: %v", err)
		}
	})
}

func TestWaitUntilOnPostgres(t *testing.T) {
	dbURL, conn := paymentsDB(t)
	r := dbRunner(t, dbURL, `{
	  "settles": {"params": {"transferId": {"default": "ach_1"}}, "steps": [
	    {"wait": {"until": "SELECT status = 'settled', id FROM payments WHERE transfer_id = :transferId", "timeoutSeconds": 10, "intervalSeconds": 0.05}},
	    {"sql": "UPDATE payments SET note = 'seen' WHERE id = {{steps.0.row.id}} RETURNING id"}
	  ]},
	  "never": {"steps": [{"wait": {"until": "SELECT 1 FROM payments WHERE status = 'never'", "timeoutSeconds": 0.3, "intervalSeconds": 0.05}}]}
	}`)
	started, err := r.Start("settles", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got, _ := r.Get(started.ID); got.Steps[0].Status != StepRunning {
		t.Fatalf("the wait is %s before the payment settled", got.Steps[0].Status)
	}
	if _, err := conn.Exec(context.Background(), `UPDATE payments SET status = 'settled' WHERE transfer_id = 'ach_1'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run, err := r.Wait(ctx, started.ID)
	if err != nil || run.Status != StatusSucceeded {
		t.Fatalf("run %s: %s %v", run.Status, run.Error, err)
	}
	if got := queryString(t, conn, `SELECT note FROM payments WHERE transfer_id = 'ach_1'`); got != "seen" {
		t.Fatalf("note = %q", got)
	}

	run = runToEnd(t, r, "never", nil, false)
	if run.Status != StatusFailed || !strings.Contains(run.Error, "did not hold within 300ms") {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
}

// triggerTable makes payments invoke a function on every status change, the
// way a project's trigger calls aws_lambda.invoke on RDS.
func triggerTable(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), `
		CREATE FUNCTION notify_payment() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  PERFORM aws_lambda.invoke(aws_commons.create_lambda_function_arn('payment-update-notifications-sandbox', 'us-east-2'),
		    row_to_json(NEW), 'Event');
		  RETURN NEW;
		END $$;
		CREATE CONSTRAINT TRIGGER payment_update AFTER UPDATE ON payments
		  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION notify_payment();`); err != nil {
		t.Fatal(err)
	}
}

func TestSQLStepsListTheTriggerInvocations(t *testing.T) {
	settings := pgbridge.Settings{AllowedHosts: local, Functions: []string{"payment-update-notifications-sandbox"}, Environment: "sandbox"}
	config := `{"settle": {"steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE transfer_id = 'ach_1'"}]}}`
	for _, immediate := range []bool{false, true} {
		t.Run(fmt.Sprintf("immediate %v", immediate), func(t *testing.T) {
			dbURL, conn := paymentsDB(t)
			settings.Immediate = immediate
			got, err := pgbridge.Install(context.Background(), dbURL, settings)
			if err != nil {
				t.Fatal(err)
			}
			if got != immediate {
				t.Skipf("dblink is not available here (immediate = %v)", got)
			}
			triggerTable(t, conn)
			r := dbRunner(t, dbURL, config)

			run := runToEnd(t, r, "settle", nil, true)
			want := []any{map[string]any{"id": json.Number("1"), "function": "payment-update-notifications-sandbox", "invocationType": "Event"}}
			if out := sqlOut(t, run, 0); !reflect.DeepEqual(out["triggered"], want) {
				t.Fatalf("dry run triggered %#v", out["triggered"])
			}
			if run.Steps[0].Summary != "1 row affected, 1 trigger invocation (not run); rolled back (dry run)" {
				t.Errorf("summary = %q", run.Steps[0].Summary)
			}
			// Nothing a dry run recorded survives it, even through dblink.
			if n := queryString(t, conn, `SELECT count(*)::text FROM localaws.lambda_invocations`); n != "0" {
				t.Fatalf("%s invocations recorded by a dry run", n)
			}
			if mode := queryString(t, conn, `SELECT value FROM localaws.settings WHERE key = 'dispatch'`); (mode == "immediate") != immediate {
				t.Fatalf("dispatch is %s after a dry run", mode)
			}

			run = runToEnd(t, r, "settle", nil, false)
			out := sqlOut(t, run, 0)
			list, _ := out["triggered"].([]any)
			if run.Status != StatusSucceeded || len(list) != 1 {
				t.Fatalf("run %s: %s, triggered %v", run.Status, run.Error, out["triggered"])
			}
			id := list[0].(map[string]any)["id"].(json.Number).String()
			if got := queryString(t, conn, `SELECT function_arn || ' ' || status FROM localaws.lambda_invocations WHERE id = $1`, id); got != "payment-update-notifications-sandbox:us-east-2 pending" {
				t.Fatalf("invocation %s is %q", id, got)
			}
		})
	}
}
