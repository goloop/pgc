//go:build integration

package pg_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationWrappedServerError(t *testing.T) {
	c := session(t, database(t))
	_, err := c.ExecContext(t.Context(), `DO $$ BEGIN
		RAISE EXCEPTION USING ERRCODE = 'P0001', MESSAGE = 'limit_reached',
			DETAIL = 'no space left', HINT = 'free some space', CONSTRAINT = 'quota';
	END $$`)
	wrapped := fmt.Errorf("save: %w", err)
	var state interface{ SQLState() string }
	var server *pg.Error
	if !errors.As(wrapped, &state) || state.SQLState() != "P0001" ||
		!errors.As(wrapped, &server) || server.Code != state.SQLState() ||
		server.Message != "limit_reached" || server.Detail != "no space left" ||
		server.Hint != "free some space" || server.ConstraintName != "quota" {
		t.Fatalf("server diagnostic: %#v (%v)", server, wrapped)
	}
}

func TestIntegrationTransactions(t *testing.T) {
	ctx := t.Context()
	db := database(t)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, `CREATE TEMP TABLE payments(id int CONSTRAINT payment_key PRIMARY KEY, note text);
		INSERT INTO payments VALUES (1,'initial'); SAVEPOINT transfer`)
	_, err = tx.ExecContext(ctx, "INSERT INTO payments VALUES ($1,$2)", 1, "again")
	var se *pg.Error
	if !errors.As(err, &se) || se.SQLState() != "23505" || se.ConstraintName != "payment_key" ||
		se.TableName != "payments" || se.SchemaName == "" || se.Routine == "" || se.Detail == "" || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatalf("violation: %#v", err)
	}
	run(t, tx, "ROLLBACK TO SAVEPOINT transfer; RELEASE SAVEPOINT transfer")
	r := run(t, tx, "INSERT INTO payments VALUES ($1,$2)", 2, "ok")
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := r.LastInsertId(); err == nil {
		t.Fatal("unexpected insert id")
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM payments").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT 1 / 0"); !errors.As(err, &se) || se.SQLState() != "22012" {
		t.Fatal(err)
	}
	if err := tx.Commit(); !errors.Is(err, pg.ErrTxRolledBack) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatal(err)
	}

	tx, err = pg.BeginDeferrable(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var iso, ro, def string
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation'),
		current_setting('transaction_read_only'),current_setting('transaction_deferrable')`).Scan(&iso, &ro, &def); err != nil ||
		iso != "serializable" || ro != "on" || def != "on" {
		t.Fatal(iso, ro, def, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelLinearizable}); err == nil {
		t.Fatal("accepted unsupported isolation")
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationPrepareAndReset(t *testing.T) {
	ctx := t.Context()
	cfg, err := pg.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StrictReset = true
	cfg.RuntimeParams["application_name"] = "original"
	db, err := pg.OpenDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	cfg.RuntimeParams["application_name"] = "mutated"
	stmt, err := db.PrepareContext(ctx, "SELECT $1::int + 1")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	c := session(t, db)
	var pid int
	var who string
	var canChangeRole bool
	if err := c.QueryRowContext(ctx, "SELECT pg_backend_pid(),current_user,pg_has_role('pg_read_all_data','SET')").
		Scan(&pid, &who, &canChangeRole); err != nil {
		t.Fatal(err)
	}
	run(t, c, `CREATE TEMP TABLE should_vanish(id int); SET application_name='changed';
		SELECT pg_advisory_lock(8123412); LISTEN channel_a; PREPARE sample AS SELECT 1`)
	if canChangeRole && who != "pg_read_all_data" {
		run(t, c, "SET ROLE pg_read_all_data")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	var app, after string
	var other, locks, listeners, plans int
	var gone bool
	err = db.QueryRowContext(ctx, `SELECT pg_backend_pid(), current_user, current_setting('application_name'), to_regclass('pg_temp.should_vanish') IS NULL,
		(SELECT count(*) FROM pg_locks WHERE pid=pg_backend_pid() AND locktype='advisory'),
		(SELECT count(*) FROM pg_listening_channels()),(SELECT count(*) FROM pg_prepared_statements)`).
		Scan(&other, &after, &app, &gone, &locks, &listeners, &plans)
	if err != nil || pid != other || after != who || app != "original" || !gone || locks+listeners+plans != 0 {
		t.Fatal(pid, other, who, after, app, gone, locks, listeners, plans, err)
	}
	for i := range 3 {
		var n int
		if err := stmt.QueryRowContext(ctx, i).Scan(&n); err != nil || n != i+1 {
			t.Fatal(n, err)
		}
	}
	if _, err := stmt.ExecContext(ctx); err == nil {
		t.Fatal("missing argument accepted")
	}
	if _, err := db.PrepareContext(ctx, "SELECT nosuchcolumn"); err == nil {
		t.Fatal("invalid statement prepared")
	}
}

func TestIntegrationCancellation(t *testing.T) {
	db := database(t)
	for i := range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		_, err := db.ExecContext(ctx, "SELECT pg_sleep(3)")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("deadline %d: %v", i, err)
		}
		if err := db.PingContext(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 20 {
		ctx, cancel := context.WithCancel(t.Context())
		stop := time.AfterFunc(time.Millisecond, cancel)
		_, err := db.ExecContext(ctx, "SELECT pg_sleep(0.001)")
		stop.Stop()
		cancel()
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("race %d: %v", i, err)
		}
		if err := db.PingContext(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntegrationDisconnect(t *testing.T) {
	ctx := t.Context()
	db := database(t)
	killer := database(t)
	var pid int
	if err := db.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var killed bool
	if err := killer.QueryRowContext(ctx, "SELECT pg_terminate_backend($1,2000)", pid).Scan(&killed); err != nil || !killed {
		t.Fatal(killed, err)
	}
	var newPID int
	if err := db.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&newPID); err != nil || pid == newPID {
		t.Fatal(pid, newPID, err)
	}
	_, err := db.ExecContext(ctx, "SELECT pg_terminate_backend(pg_backend_pid())")
	if err == nil || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationStatementExecution(t *testing.T) {
	ctx := t.Context()
	db := database(t)
	c := session(t, db)
	run(t, c, "CREATE TEMP TABLE sample_stmt (v int)")
	stmt, err := c.PrepareContext(ctx, "INSERT INTO sample_stmt SELECT generate_series(1,$1::int)")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := 1; i <= 3; i++ {
		result, err := stmt.ExecContext(ctx, i)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != int64(i) {
			t.Fatal(n, err)
		}
	}
	read, err := c.PrepareContext(ctx, "SELECT count(*) FROM sample_stmt")
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	var count int
	if err := read.QueryRowContext(ctx).Scan(&count); err != nil || count != 6 {
		t.Fatal(count, err)
	}
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := read.ExecContext(ctx); err == nil {
		t.Fatal("closed statement accepted arguments")
	}
}

func TestIntegrationDriverMethods(t *testing.T) {
	var d pg.Driver
	c, err := d.Open(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tx, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	stmt, err := c.Prepare("SELECT $1::integer")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	if _, err := stmt.Exec([]driver.Value{int64(1)}); err != nil {
		t.Fatal(err)
	}
	rows, err := stmt.Query([]driver.Value{int64(2)})
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]driver.Value, 1)
	if err := rows.Next(dst); err != nil || dst[0] != int64(2) {
		t.Fatal(dst, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Prepare("SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
}

func TestIntegrationTransactionIsolation(t *testing.T) {
	ctx := t.Context()
	db := database(t)
	for level, expected := range map[sql.IsolationLevel]string{
		sql.LevelReadUncommitted: "read uncommitted",
		sql.LevelReadCommitted:   "read committed",
		sql.LevelRepeatableRead:  "repeatable read",
		sql.LevelSerializable:    "serializable",
	} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: level, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var iso, ro string
		err = tx.QueryRowContext(ctx, "SELECT current_setting('transaction_isolation'),current_setting('transaction_read_only')").Scan(&iso, &ro)
		if err != nil || iso != expected || ro != "on" {
			t.Fatal(iso, ro, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntegrationDeferredViolation(t *testing.T) {
	db := database(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, "CREATE TEMP TABLE deferred_check(v int CONSTRAINT duplicate_v UNIQUE DEFERRABLE INITIALLY DEFERRED); INSERT INTO deferred_check VALUES(1),(1)")
	err = tx.Commit()
	var se *pg.Error
	if !errors.As(err, &se) || se.ConstraintName != "duplicate_v" || errors.Is(err, pg.ErrTxRolledBack) || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationCancelledRows(t *testing.T) {
	db := database(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The first row exceeds the server's output buffer. The second is
	// still running when the caller abandons the open portal.
	rows, err := db.QueryContext(ctx, "SELECT i, repeat('a',16384), pg_sleep(CASE WHEN i=2 THEN $1::float8 ELSE 0 END) FROM generate_series(1,2) AS i", 5)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	cancel()
	if rows.Next() || !errors.Is(rows.Err(), context.Canceled) {
		t.Fatalf("cancelled stream: %v", rows.Err())
	}
	// With a one-connection pool, the next call also waits for the old
	// stream to release its connection. It must not receive a late cancel.
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationUnfinishedTransaction(t *testing.T) {
	db := database(t)
	var before, after int
	for _, q := range []string{"BEGIN", "BEGIN; SELECT 1/0"} {
		c := session(t, db)
		if err := c.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ExecContext(t.Context(), q); (err == nil) != (q == "BEGIN") {
			t.Fatal(q, err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&after); err != nil || before == after {
			t.Fatalf("reused an unfinished transaction after %q: %d %d %v", q, before, after, err)
		}
	}
}

func TestIntegrationSharedStatement(t *testing.T) {
	db := database(t)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	stmt, err := db.PrepareContext(t.Context(), "SELECT $1::int, $2::text[]")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stmt.Close() })
	for worker := range 8 {
		t.Run(fmt.Sprintf("worker-%d", worker), func(t *testing.T) {
			t.Parallel()
			for n := range 8 {
				var id int
				var value string
				want := fmt.Sprintf("w%d_%d", worker, n)
				err := stmt.QueryRowContext(t.Context(), worker, []string{want}).Scan(&id, &value)
				if err != nil || worker != id || value != "{"+want+"}" {
					t.Fatal(id, value, err)
				}
			}
		})
	}
}
