//go:build integration

package pg_test

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationInferredParameters(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE target(v text)")
	const insert = "INSERT INTO target(v) VALUES ($1)"
	run(t, c, insert, "1")
	run(t, c, "ALTER TABLE target ALTER COLUMN v TYPE integer USING v::integer")
	run(t, c, insert, 2)
	run(t, c, insert, 3)
	run(t, c, "ALTER TABLE target ALTER COLUMN v TYPE text")
	// An old integer parameter would also succeed but lose the zeroes.
	run(t, c, insert, "0004")
	var values string
	if err := c.QueryRowContext(ctx, "SELECT array_agg(v ORDER BY v) FROM target").Scan(&values); err != nil || values != "{0004,1,2,3}" {
		t.Fatal(values, err)
	}
	run(t, c, "DROP TABLE target; CREATE TEMP TABLE target(v bytea)")
	run(t, c, insert, []byte{0, 255})
	run(t, c, "DROP TABLE target; CREATE TEMP TABLE target(v text)")
	run(t, c, insert, []byte("plain"))
	if err := c.QueryRowContext(ctx, "SELECT v FROM target").Scan(&values); err != nil || values != "plain" {
		t.Fatal(values, err)
	}
}

func TestIntegrationChangingTimestamp(t *testing.T) {
	for _, mode := range []string{"conservative", "conservative-statement", "shared-connector", "unnamed", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := configured(t, func(cfg *pg.Config) {
				cfg.ConservativePlans = mode == "conservative" || mode == "conservative-statement"
				cfg.ProxyMode = mode == "proxy"
				if mode == "unnamed" {
					cfg.StatementCacheCapacity = -1
				}
			})
			c := session(t, db)
			other := db
			if mode == "shared-connector" {
				db.SetMaxOpenConns(2)
			} else {
				other = database(t)
			}
			ddl := session(t, other)
			table := fmt.Sprintf("stamp_%d", time.Now().UnixNano())
			run(t, ddl, "CREATE TABLE "+table+"(v timestamp)")
			defer run(t, ddl, "DROP TABLE "+table)
			run(t, c, "SET TIME ZONE 'Asia/Kathmandu'")
			value := time.Date(2026, 2, 3, 12, 0, 0, 123000, time.FixedZone("source", 5*3600))
			wall := time.Date(2026, 2, 3, 12, 0, 0, 123000, time.UTC)
			query := "INSERT INTO " + table + " VALUES ($1)"
			exec := func() { run(t, c, query, value) }
			if mode == "conservative-statement" || mode == "shared-connector" {
				stmt, err := c.PrepareContext(ctx, query)
				if err != nil {
					t.Fatal(err)
				}
				defer stmt.Close()
				exec = func() {
					if _, err := stmt.ExecContext(ctx, value); err != nil {
						t.Fatal(err)
					}
				}
			}
			check := func(want time.Time) {
				t.Helper()
				exec()
				var got time.Time
				if err := c.QueryRowContext(ctx, "SELECT v FROM "+table).Scan(&got); err != nil || !got.Equal(want) || got.Location() != time.UTC {
					t.Fatalf("got %v, want %v: %v", got, want, err)
				}
			}
			check(wall)
			// Nothing on c observes either DDL command.
			run(t, ddl, "BEGIN")
			run(t, ddl, "TRUNCATE "+table+"; ALTER TABLE "+table+" ALTER COLUMN v TYPE timestamptz")
			run(t, ddl, "COMMIT")
			check(value.UTC())
			run(t, ddl, "TRUNCATE "+table+"; ALTER TABLE "+table+" ALTER COLUMN v TYPE timestamp")
			check(wall)
		})
	}
}

func TestIntegrationNamespaceChanges(t *testing.T) {
	ctx := t.Context()
	c := session(t, configured(t, func(cfg *pg.Config) { cfg.ConservativePlans = true }))
	ddl := session(t, database(t))
	base := fmt.Sprintf("path_%d", time.Now().UnixNano())
	early, late := base+"_a", base+"_b"
	run(t, ddl, "CREATE SCHEMA "+early+"; CREATE SCHEMA "+late)
	defer run(t, ddl, "DROP SCHEMA "+early+" CASCADE; DROP SCHEMA "+late+" CASCADE")
	run(t, ddl, "CREATE TABLE "+late+".sample(v integer); INSERT INTO "+late+".sample VALUES(42)")
	run(t, c, "SET search_path = "+early+","+late)
	// Create the temporary schema before the first Parse. Adding another
	// temporary object later leaves the list of namespaces unchanged.
	run(t, c, "CREATE TEMP TABLE marker(id int)")
	stmt, err := c.PrepareContext(ctx, "SELECT * FROM sample WHERE $1::boolean")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	check := func(want any) {
		t.Helper()
		var got any
		if err := stmt.QueryRowContext(ctx, true).Scan(&got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v, want %#v: %v", got, want, err)
		}
	}
	check(int64(42))
	run(t, ddl, "CREATE TABLE "+early+".sample(v text); INSERT INTO "+early+".sample VALUES('042')")
	check("042")
	run(t, c, "SELECT pg_catalog.set_config('search_path',$1,false)", late)
	check(int64(42))
	run(t, c, "CREATE TEMP TABLE sample(v bytea); INSERT INTO sample VALUES(decode('00ff','hex'))")
	check([]byte{0, 255})
	run(t, c, "DROP TABLE pg_temp.sample")
	check(int64(42))

	// A type name can be shadowed, even with an explicit cast.
	const cast = "SELECT $1::text"
	var v any
	if err := c.QueryRowContext(ctx, cast, "001").Scan(&v); err != nil || v != "001" {
		t.Fatal(v, err)
	}
	run(t, c, "CREATE DOMAIN pg_temp.text AS integer")
	if err := c.QueryRowContext(ctx, cast, "002").Scan(&v); err != nil || v != int64(2) {
		t.Fatal(v, err)
	}
	run(t, c, "DROP DOMAIN pg_temp.text")
	if err := c.QueryRowContext(ctx, cast, "003").Scan(&v); err != nil || v != "003" {
		t.Fatal(v, err)
	}
}

func TestIntegrationDomainAndEnumChanges(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "SET TIME ZONE 'UTC'; CREATE TEMP TABLE marker(id int); CREATE DOMAIN pg_temp.moment AS timestamp")
	const q = "SELECT ($1::pg_temp.moment[])[1]"
	value := time.Date(2026, 2, 3, 12, 0, 0, 0, time.FixedZone("source", 5*3600))
	wall := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)
	check := func(want time.Time) {
		t.Helper()
		var got time.Time
		if err := c.QueryRowContext(ctx, q, []time.Time{value}).Scan(&got); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	check(wall)
	run(t, c, "BEGIN; SAVEPOINT before_type; DROP DOMAIN pg_temp.moment; CREATE DOMAIN pg_temp.moment AS timestamptz")
	check(value.UTC())
	run(t, c, "ROLLBACK TO before_type")
	check(wall)
	run(t, c, "COMMIT")
	run(t, c, "CREATE TYPE pg_temp.tone AS ENUM ('blue')")
	const enum = "SELECT $1::pg_temp.tone[]"
	run(t, c, enum, []string{"blue"})
	run(t, c, "ALTER TYPE pg_temp.tone RENAME VALUE 'blue' TO 'green'")
	var got string
	if err := c.QueryRowContext(ctx, enum, []string{"green"}).Scan(&got); err != nil || got != "{green}" {
		t.Fatal(got, err)
	}
	run(t, c, "DROP TYPE pg_temp.tone; CREATE DOMAIN pg_temp.tone AS bytea")
	if err := c.QueryRowContext(ctx, enum, [][]byte{{0, 255}}).Scan(&got); err != nil || got != "{\"\\\\x00ff\"}" {
		t.Fatal(got, err)
	}
}

func TestIntegrationResultRevalidation(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	const q = "SELECT * FROM pg_temp.items WHERE $1::boolean"
	run(t, c, "CREATE TEMP TABLE items (old integer); INSERT INTO items VALUES (3)")
	check := func(name, typ string, want any) {
		t.Helper()
		rows, err := c.QueryContext(ctx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.ColumnTypes()
		if err != nil || len(cols) != 1 || cols[0].Name() != name || cols[0].DatabaseTypeName() != typ || cols[0].ScanType() != reflect.TypeOf(want) {
			t.Fatal("stale column metadata", cols, err)
		}
		var got any
		if !rows.Next() || rows.Scan(&got) != nil || !reflect.DeepEqual(got, want) || rows.Next() || rows.Err() != nil {
			t.Fatal(got, rows.Err())
		}
	}
	for range 2 {
		check("old", "INT4", int64(3))
	}
	for _, tc := range []struct {
		ddl, name, typ string
		want           any
	}{
		{"ALTER TABLE items RENAME COLUMN old TO renamed", "renamed", "INT4", int64(3)},
		{"ALTER TABLE items ALTER COLUMN renamed TYPE text", "renamed", "TEXT", "3"},
		{"DROP TABLE items; CREATE TEMP TABLE items(raw bytea); INSERT INTO items VALUES(decode('ff','hex'))", "raw", "BYTEA", []byte{255}},
	} {
		run(t, c, tc.ddl)
		if got := plans(t, c); len(got) > 0 {
			t.Fatal("stale result plan", got)
		}
		for range 2 {
			check(tc.name, tc.typ, tc.want)
		}
	}
}

func TestIntegrationFunctionOverload(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	schema := fmt.Sprintf("overload_%d", time.Now().UnixNano())
	run(t, c, "CREATE SCHEMA "+schema)
	defer run(t, c, "DROP SCHEMA "+schema+" CASCADE")
	query := "SELECT " + schema + ".which($1::int)"
	check := func(want string) {
		t.Helper()
		var got string
		if err := c.QueryRowContext(ctx, query, 1).Scan(&got); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	run(t, c, "CREATE FUNCTION "+schema+".which(bigint) RETURNS text LANGUAGE SQL AS $$ SELECT 'wide' $$")
	check("wide")
	run(t, c, "CREATE FUNCTION "+schema+".which(integer) RETURNS text LANGUAGE SQL AS $$ SELECT 'exact' $$")
	check("exact")
	run(t, c, "DROP FUNCTION "+schema+".which(integer)")
	check("wide")
}

func TestIntegrationPrepareAfterDDL(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	const q = "SELECT * FROM pg_temp.checked WHERE $1::boolean"
	run(t, c, "CREATE TEMP TABLE checked (v int)")
	stmt, err := c.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	run(t, c, "DROP TABLE checked")
	_, err = c.PrepareContext(ctx, q)
	serverFailure(t, err, "42P01")
	if got := plans(t, c); len(got) != 0 {
		t.Fatal("stale plan after Prepare", got)
	}
	run(t, c, "CREATE TEMP TABLE checked(v text); INSERT INTO checked VALUES('new')")
	var got string
	if err = stmt.QueryRowContext(ctx, true).Scan(&got); err != nil || got != "new" {
		t.Fatal(got, err)
	}
}
