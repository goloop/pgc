//go:build integration

package pg_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"testing"

	"github.com/goloop/pgc/pg"
)

func serverFailure(t *testing.T, err error, code string) {
	t.Helper()
	var se *pg.Error
	if !errors.As(err, &se) || se.SQLState() != code || errors.Is(err, driver.ErrBadConn) || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatalf("expected definite server error %s, got %v", code, err)
	}
}

func TestIntegrationMissingStatement(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE FUNCTION pg_temp.forget_plan() RETURNS void LANGUAGE plpgsql AS $$ BEGIN EXECUTE 'DEALLOCATE ALL'; END $$")
	const q = "SELECT $1::int+5"
	stmt, err := c.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	// A function can remove the name without a visible DEALLOCATE tag.
	const drop = "SELECT pg_temp.forget_plan(); SELECT 1"
	run(t, c, drop)
	var v int
	if err := stmt.QueryRowContext(ctx, 1).Scan(&v); err != nil || v != 6 {
		t.Fatal(v, err)
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
	run(t, c, drop)
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, "SAVEPOINT mark")
	_, err = tx.ExecContext(ctx, q, 2)
	serverFailure(t, err, "26000")
	_, err = tx.ExecContext(ctx, "SELECT 1")
	serverFailure(t, err, "25P02")
	run(t, tx, "ROLLBACK TO mark")
	if err := tx.QueryRowContext(ctx, q, 3).Scan(&v); err != nil || v != 8 {
		t.Fatal(v, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
}

func TestIntegrationMissingNameDuringExecute(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE events (id int); CREATE TEMP SEQUENCE visits")
	run(t, c, "CREATE FUNCTION pg_temp.reject_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('visits'); EXECUTE 'EXECUTE missing_nested_plan'; RETURN NEW; END $$")
	// Install the trigger before warming the plan. Creating it later
	// would invalidate the very name this test needs to exercise.
	run(t, c, "CREATE TRIGGER reject_event BEFORE INSERT ON events FOR EACH ROW WHEN (NEW.id = 2) EXECUTE FUNCTION pg_temp.reject_event()")
	const q = "INSERT INTO pg_temp.events VALUES ($1::int)"
	run(t, c, q, 1)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
	_, err := c.ExecContext(ctx, q, 2)
	serverFailure(t, err, "26000")
	var n int
	if err := c.QueryRowContext(ctx, "SELECT last_value FROM visits").Scan(&n); err != nil || n != 1 {
		t.Fatal("unexpected trigger executions", n, err)
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{"SELECT last_value FROM visits"}) {
		t.Fatal("failed insert retained", got)
	}
}

func TestIntegrationParameterTypeEviction(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE evolving(v text)")
	const q = "INSERT INTO pg_temp.evolving VALUES ($1::pg_catalog.text)"
	run(t, c, q, "1")
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
	run(t, c, "ALTER TABLE evolving ALTER COLUMN v TYPE integer USING v::integer")
	_, err := c.ExecContext(ctx, q, 2)
	serverFailure(t, err, "42804")
	if got := plans(t, c); len(got) > 0 {
		t.Fatal("cached a failed description", got)
	}
	run(t, c, "ALTER TABLE evolving ALTER COLUMN v TYPE text")
	run(t, c, q, "03")
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
}

func TestIntegrationDiscardTags(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	const q = "SELECT $1::int"
	for _, cmd := range []string{"DISCARD PLANS", "DEALLOCATE unrelated", "DEALLOCATE ALL", "DISCARD ALL"} {
		run(t, c, q, 1)
		if cmd == "DEALLOCATE unrelated" {
			run(t, c, "PREPARE unrelated AS SELECT 1")
		}
		rows, err := c.QueryContext(ctx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		if got := plans(t, c); len(got) != 0 {
			t.Fatal(cmd, got)
		}
		run(t, c, q, 2)
		if rows.Next() || rows.Err() != nil {
			t.Fatal(cmd, rows.Err())
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
			t.Fatal(cmd, got)
		}
	}
	// Closing an earlier result must still consume the remaining tags.
	rows, err := c.QueryContext(ctx, "SELECT 1; DEALLOCATE ALL; SELECT 2")
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, q, 3)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
