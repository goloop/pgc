//go:build integration

package pg_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationBusyStream(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	stmt, err := c.PrepareContext(ctx, "SELECT $1::int")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	rows, err := c.QueryContext(ctx, "SELECT 1 UNION ALL SELECT 2")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	for _, op := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"exec", func(ctx context.Context) error { _, err := c.ExecContext(ctx, "SELECT 3"); return err }},
		{"query", func(ctx context.Context) error { _, err := c.QueryContext(ctx, "SELECT 4"); return err }},
		{"prepared", func(ctx context.Context) error { _, err := stmt.ExecContext(ctx, 5); return err }},
		{"prepare", func(ctx context.Context) error { _, err := c.PrepareContext(ctx, "SELECT 6"); return err }},
		{"begin", func(ctx context.Context) error { _, err := c.BeginTx(ctx, nil); return err }},
		{"ping", c.PingContext},
		{"copy", func(ctx context.Context) error {
			_, err := pg.CopyTo(ctx, c, "COPY (SELECT 7) TO STDOUT", io.Discard)
			return err
		}},
	} {
		deadline, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- op.run(deadline) }()
		select {
		case err := <-done:
			cancel()
			if !errors.Is(err, pg.ErrConnBusy) || errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("%s returned %v", op.name, err)
			}
		case <-time.After(time.Second):
			cancel()
			rows.Close()
			t.Fatalf("%s blocked on open rows", op.name)
		}
	}
	var n int
	if !rows.Next() || rows.Scan(&n) != nil || n != 2 || rows.Next() || rows.Err() != nil {
		t.Fatal(n, rows.Err())
	}
	if err := stmt.QueryRowContext(ctx, 8).Scan(&n); err != nil || n != 8 {
		t.Fatal(n, err)
	}
}

func TestIntegrationCommandRowsRelease(t *testing.T) {
	c := session(t, database(t))
	const q = "SELECT $1::int"
	ctx := t.Context()
	for _, discard := range []string{"DISCARD ALL", "DEALLOCATE ALL"} {
		run(t, c, q, 1)
		rows, err := c.QueryContext(ctx, discard)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		// Begin a transaction so recovery by replay would be forbidden.
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		run(t, tx, q, 2)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		run(t, c, q, 3)
		if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
			t.Fatal(discard, "late close lost the replacement plan", got)
		}
	}
}

func TestIntegrationBusyTransaction(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT $1::int", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if _, err = tx.ExecContext(ctx, "SELECT 2"); !errors.Is(err, pg.ErrConnBusy) || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	run(t, tx, "SELECT 3")
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
