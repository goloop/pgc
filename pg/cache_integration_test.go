//go:build integration

package pg_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func configured(t *testing.T, change func(*pg.Config)) *sql.DB {
	t.Helper()
	cfg, err := pg.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	change(&cfg)
	db, err := pg.OpenDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func plans(t *testing.T, c *sql.Conn) []string {
	t.Helper()
	rows, err := c.QueryContext(t.Context(), "SELECT statement FROM pg_prepared_statements WHERE name LIKE 'pgc\\_%' ORDER BY statement")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIntegrationPlanLifetime(t *testing.T) {
	ctx := t.Context()
	db := configured(t, func(c *pg.Config) { c.StatementCacheCapacity = 2 })
	const a, b, d = "SELECT $1::int + 1", "SELECT $1::int + 2", "SELECT $1::int + 3"
	for _, q := range []string{a, b, a, d} {
		var v int
		if err := db.QueryRowContext(ctx, q, 10).Scan(&v); err != nil {
			t.Fatal(err)
		}
	}
	c := session(t, db)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{a, d}) {
		t.Fatal(got)
	}
	run(t, c, "DEALLOCATE ALL")
	if _, err := c.ExecContext(ctx, a, 10); err != nil {
		t.Fatal(err)
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{a}) {
		t.Fatal(got)
	}
	run(t, c, "DISCARD ALL")
	if got := plans(t, c); len(got) != 0 {
		t.Fatal(got)
	}
	run(t, c, a, 11)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{a}) {
		t.Fatal(got)
	}
	// DEALLOCATE by name does not include the name in its command tag.
	var name string
	if err := c.QueryRowContext(ctx, "SELECT name FROM pg_prepared_statements").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "pgc_") {
		t.Fatal(name)
	}
	run(t, c, "DEALLOCATE "+name)
	var v int
	if err := c.QueryRowContext(ctx, a, 10).Scan(&v); err != nil || v != 11 {
		t.Fatal(v, err)
	}
	run(t, c, a, 12)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{a}) {
		t.Fatal(got)
	}
}

func TestIntegrationInvalidPlan(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	ddl := session(t, database(t))
	table := fmt.Sprintf("public.evolving_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+" (id int PRIMARY KEY)")
	defer run(t, ddl, "DROP TABLE "+table)
	// The relation is qualified and the input has a fixed type. The
	// result description can still change while the plan is cached.
	query := "INSERT INTO " + table + " VALUES($1::int) RETURNING *"
	var v int
	if err := c.QueryRowContext(ctx, query, 1).Scan(&v); err != nil || v != 1 {
		t.Fatal(v, err)
	}
	run(t, ddl, "ALTER TABLE "+table+" ADD COLUMN label text DEFAULT 'ok'")
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, "SAVEPOINT change")
	var label string
	err = tx.QueryRowContext(ctx, query, 2).Scan(&v, &label)
	var se *pg.Error
	if !errors.As(err, &se) || se.Code != "0A000" || errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "SELECT 1"); !errors.As(err, &se) || se.Code != "25P02" {
		t.Fatal(err)
	}
	run(t, tx, "ROLLBACK TO change")
	if err := tx.QueryRowContext(ctx, query, 2).Scan(&v, &label); err != nil || v != 2 || label != "ok" {
		t.Fatal(v, label, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{query}) {
		t.Fatal(got)
	}
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&v); err != nil || v != 2 {
		t.Fatal(v, err)
	}
}

func TestIntegrationNoNamedStatements(t *testing.T) {
	for _, proxy := range []bool{false, true} {
		db := configured(t, func(c *pg.Config) {
			c.ProxyMode = proxy
			if !proxy {
				c.StatementCacheCapacity = -1
			}
		})
		c := session(t, db)
		stmt, err := c.PrepareContext(t.Context(), "SELECT $1::bytea,$2::text[]")
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			var bytes []byte
			var text string
			err := stmt.QueryRowContext(t.Context(), []byte{0, 255}, []string{"ok"}).Scan(&bytes, &text)
			if err != nil || !reflect.DeepEqual(bytes, []byte{0, 255}) || text != "{ok}" {
				t.Fatal(bytes, text, err)
			}
		}
		if err := stmt.Close(); err != nil {
			t.Fatal(err)
		}
		if got := plans(t, c); len(got) != 0 {
			t.Fatal(got)
		}
	}
}

func TestIntegrationCachedBinary(t *testing.T) {
	c := session(t, database(t))
	const q = "SELECT $1::smallint, $2::int, $3::bigint, $4::pg_catalog.oid, true, false, $5::bigint, $6::pg_catalog.bytea, $7::pg_catalog.bytea, $8::numeric, $9::pg_catalog.jsonb"
	want := []any{int64(-32768), int64(2147483647), int64(-9223372036854775808), int64(4294967295), true, false, nil, []byte{}, []byte{0, 255}, "3.1200", []byte("null")}
	for range 3 {
		got := make([]any, len(want))
		dst := make([]any, len(want))
		for i := range dst {
			dst[i] = &got[i]
		}
		err := c.QueryRowContext(t.Context(), q, -32768, 2147483647, int64(-9223372036854775808), uint32(4294967295), nil, "\\x", "\\x00ff", "3.1200", "null").Scan(dst...)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%#v %v", got, err)
		}
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
}

func TestIntegrationHostSelection(t *testing.T) {
	c, err := pg.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	backup := pg.Endpoint{Host: c.Host, Port: c.Port}
	c.Fallbacks = []pg.Endpoint{backup}
	c.Host, c.Port = "127.0.0.1", 1
	c.ConnectTimeout = 2 * time.Second
	for _, target := range []string{"any", "primary", "read-write", "read-only", "standby", "prefer-standby"} {
		c.TargetSessionAttrs = target
		db, err := pg.OpenDB(c)
		if err != nil {
			t.Fatal(err)
		}
		err = db.PingContext(t.Context())
		db.Close()
		reject := target == "read-only" || target == "standby"
		if (err != nil) != reject {
			t.Fatal(target, err)
		}
	}
	c.TargetSessionAttrs = "read-only"
	c.RuntimeParams["default_transaction_read_only"] = "on"
	db, err := pg.OpenDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationScriptInvalidation(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	const q = "SELECT $1::int"
	run(t, c, q, 1)
	// A command error after DEALLOCATE must not mask the earlier tag.
	_, err := c.ExecContext(ctx, "DEALLOCATE ALL; SET no_such_option = 1")
	var se *pg.Error
	if !errors.As(err, &se) || se.Code != "42704" {
		t.Fatal(err)
	}
	if got := plans(t, c); len(got) != 0 {
		t.Fatal(got)
	}
	run(t, c, q, 2)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal(got)
	}
}

func TestIntegrationEvictedHandle(t *testing.T) {
	ctx := t.Context()
	db := configured(t, func(c *pg.Config) { c.StatementCacheCapacity = 1 })
	c := session(t, db)
	const query = "SELECT $1::int"
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for i := range 3 {
		run(t, c, "SELECT $1::int+1", i)
		var value int
		if err := stmt.QueryRowContext(ctx, i).Scan(&value); err != nil || value != i {
			t.Fatal(value, err)
		}
		if got := plans(t, c); !reflect.DeepEqual(got, []string{query}) {
			t.Fatal(got)
		}
	}
}

func TestIntegrationCachedBytesOwnership(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	const query = "VALUES ($1::pg_catalog.bytea, $2::pg_catalog.jsonb), ($3::pg_catalog.bytea, $4::pg_catalog.jsonb)"
	for range 2 {
		rows, err := c.QueryContext(ctx, query, "\\x0000000a", "[10]", "\\x0000000b", "[11]")
		if err != nil {
			t.Fatal(err)
		}
		var raw []byte
		var doc any
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		if err := rows.Scan(&raw, &doc); err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := c.PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(raw, []byte{0, 0, 0, 10}) || !reflect.DeepEqual(doc, []byte("[10]")) {
			t.Fatal(raw, doc)
		}
	}
	if got := plans(t, c); !reflect.DeepEqual(got, []string{query}) {
		t.Fatal(got)
	}
}

func TestIntegrationReplacedParameterType(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE marker(id int); CREATE TYPE pg_temp.shade AS ENUM ('blue')")
	const query = "SELECT cardinality($1::pg_temp.shade[])"
	// The initial scalar encoding needs no catalog lookup. A later slice
	// requires the type that was dropped between executions.
	run(t, c, query, "{blue}")
	run(t, c, "DROP TYPE pg_temp.shade; CREATE TYPE pg_temp.shade AS ENUM ('green')")
	args := []string{"green"}
	// The first use after replacement must already see the new OID.
	run(t, c, query, args)
	if got := plans(t, c); !reflect.DeepEqual(got, []string{query}) {
		t.Fatal("replacement not cached", got)
	}
	var correct bool
	if err := c.QueryRowContext(ctx, "SELECT parameter_types[1] = 'pg_temp.shade[]'::regtype FROM pg_prepared_statements").Scan(&correct); err != nil || !correct {
		t.Fatal("stale parameter type retained", err)
	}
	var count int
	if err := c.QueryRowContext(ctx, query, args).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}
