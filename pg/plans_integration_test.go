//go:build integration

package pg_test

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationPlanPolicy(t *testing.T) {
	const q = "WITH found AS (SELECT id FROM tasks WHERE id = $1 AND created <= $2 AND b = $3 AND label = ANY($4)) SELECT id FROM found"
	const list = "SELECT id, created FROM tasks"
	for _, mode := range []string{"default", "conservative", "disabled", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			db := configured(t, func(c *pg.Config) {
				c.ConservativePlans = mode == "conservative"
				c.ProxyMode = mode == "proxy"
				if mode == "disabled" {
					c.StatementCacheCapacity = -1
				}
			})
			ctx := t.Context()
			c := session(t, db)
			run(t, c, `CREATE TEMP TABLE tasks(id bigint, created timestamptz, b bytea, label text);
				INSERT INTO tasks VALUES (9,'2025-01-01 00:00+00',decode('00ff','hex'),'open')`)
			when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for range 2 {
				var id int64
				if err := c.QueryRowContext(ctx, q, 9, when, []byte{0, 255}, []string{"open"}).Scan(&id); err != nil || id != 9 {
					t.Fatal(id, err)
				}
				run(t, c, list)
			}
			if got := plans(t, c); mode != "default" {
				if len(got) != 0 {
					t.Fatal(got)
				}
				return
			} else if !reflect.DeepEqual(got, []string{list, q}) {
				t.Fatal(got)
			}
			// The planner setting applies at execution, without throwing
			// away the existing name or forcing it on other sessions.
			tx, err := c.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			run(t, tx, "SET LOCAL plan_cache_mode = force_custom_plan")
			for range 6 {
				run(t, tx, "SELECT set_config('plan_cache_mode','force_custom_plan',true)")
				run(t, tx, q, 9, when, []byte{0, 255}, []string{"open"})
			}
			var generic, custom int
			err = tx.QueryRowContext(ctx, "SELECT generic_plans, custom_plans FROM pg_prepared_statements WHERE statement LIKE 'WITH found%'").Scan(&generic, &custom)
			if err != nil || generic != 0 || custom != 8 {
				t.Fatal(generic, custom, err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIntegrationResultChangeRetry(t *testing.T) {
	ctx := t.Context()
	c, ddl := session(t, database(t)), session(t, database(t))
	table := fmt.Sprintf("revalidate_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+"(id bigserial PRIMARY KEY, v timestamp)")
	defer run(t, ddl, "DROP TABLE "+table)
	run(t, c, "SET TIME ZONE 'UTC'")
	query := "INSERT INTO " + table + " (v) VALUES($1) RETURNING *"
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	v := time.Date(2026, 2, 3, 12, 0, 0, 0, time.FixedZone("east", 5*3600))
	var id int64
	var got time.Time
	if err = stmt.QueryRowContext(ctx, v).Scan(&id, &got); err != nil || id != 1 || got.Hour() != 12 {
		t.Fatal(id, got, err)
	}
	// Both the encoder and decoder must be selected from the new Parse.
	run(t, ddl, "ALTER TABLE "+table+" ALTER COLUMN v TYPE timestamptz")
	if err = stmt.QueryRowContext(ctx, v).Scan(&id, &got); err != nil || id != 2 || got != v.UTC() {
		t.Fatal(id, got, err)
	}
	run(t, ddl, "ALTER TABLE "+table+" ADD label text DEFAULT 'ok'")
	var label string
	for want := int64(3); want <= 4; want++ {
		err = stmt.QueryRowContext(ctx, v).Scan(&id, &got, &label)
		if err != nil || id != want || got != v.UTC() || label != "ok" {
			t.Fatal(id, got, label, err)
		}
	}
	if names := plans(t, c); !reflect.DeepEqual(names, []string{query}) {
		t.Fatal(names)
	}
}

func TestIntegrationInputChangeAcrossPools(t *testing.T) {
	ctx := t.Context()
	c, ddl := session(t, database(t)), session(t, database(t))
	table := fmt.Sprintf("inferred_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+"(v text)")
	defer run(t, ddl, "DROP TABLE "+table)
	q := "INSERT INTO " + table + " VALUES($1)"
	run(t, c, q, "1")
	run(t, ddl, "ALTER TABLE "+table+" ALTER v TYPE integer USING v::integer")
	if got := plans(t, c); !reflect.DeepEqual(got, []string{q}) {
		t.Fatal("expected the original plan", got)
	}
	// This error does not qualify for a transparent retry. Evict the
	// original name and infer the new type on the next call.
	_, err := c.ExecContext(ctx, q, 2)
	serverFailure(t, err, "42804")
	if got := plans(t, c); len(got) != 0 {
		t.Fatal("stale input type", got)
	}
	run(t, c, q, 3)
	var rows string
	if err := c.QueryRowContext(ctx, "SELECT array_agg(v ORDER BY v) FROM "+table).Scan(&rows); err != nil || rows != "{1,3}" {
		t.Fatal(rows, err)
	}
}

func TestIntegrationResultChangeAcrossPool(t *testing.T) {
	db := database(t)
	db.SetMaxOpenConns(2)
	ctx := t.Context()
	first, second := session(t, db), session(t, db)
	ddl := session(t, database(t))
	table := fmt.Sprintf("pool_shape_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+"(id int); INSERT INTO "+table+" VALUES(1)")
	defer run(t, ddl, "DROP TABLE "+table)
	q := "SELECT * FROM " + table + " WHERE id=$1"
	run(t, first, q, 1)
	run(t, second, q, 1)
	run(t, ddl, "ALTER TABLE "+table+" ADD label text DEFAULT 'ok'")
	tx, err := first.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, q, 1)
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	serverFailure(t, err, "0A000")
	// The first failure is visible to the other physical connection.
	// A retry inside this second transaction would not be possible.
	tx, err = second.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int
	var label string
	if err = tx.QueryRowContext(ctx, q, 1).Scan(&id, &label); err != nil || id != 1 || label != "ok" {
		t.Fatal(id, label, err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

type countedElement int

func (n *countedElement) Value() (driver.Value, error) {
	*n += 1
	return fmt.Sprintf("%03d", *n), nil
}

func TestIntegrationTemporaryPlanLifecycle(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	table := fmt.Sprintf("shadow_%d", time.Now().UnixNano())
	run(t, c, "SET search_path = public")
	run(t, c, "CREATE TABLE public."+table+"(v text)")
	defer run(t, c, "DROP TABLE public."+table)
	run(t, c, "CREATE TEMP TABLE marker(id int)")
	query := "INSERT INTO " + table + " VALUES($1) RETURNING v::text"
	check := func(want string) {
		t.Helper()
		var got string
		if err := c.QueryRowContext(ctx, query, "001").Scan(&got); err != nil || got != want {
			t.Fatal(got, want, err)
		}
	}
	check("001")
	run(t, c, "BEGIN")
	run(t, c, "CREATE TEMP TABLE "+table+"(v int) ON COMMIT DROP")
	check("1")
	run(t, c, "COMMIT")
	check("001")
	// SELECT INTO has a SELECT tag but no row description.
	run(t, c, "SELECT 0 AS v INTO TEMP TABLE "+table)
	check("1")
	run(t, c, "DISCARD TEMP")
	check("001")
}

func TestIntegrationArrayValuerRetry(t *testing.T) {
	c, ddl := session(t, database(t)), session(t, database(t))
	table := fmt.Sprintf("rebind_array_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+"(v integer[])")
	defer run(t, ddl, "DROP TABLE "+table)
	query := "INSERT INTO " + table + " VALUES($1) RETURNING *"
	var count countedElement
	args := []*countedElement{&count}
	var got string
	if err := c.QueryRowContext(t.Context(), query, args).Scan(&got); err != nil || got != "{1}" {
		t.Fatal(got, err)
	}
	// Rebinding changes the element type and the array wire format.
	// Conversion must use the same value on both attempts.
	run(t, ddl, "ALTER TABLE "+table+" ALTER v TYPE text[] USING v::text[]")
	if err := c.QueryRowContext(t.Context(), query, args).Scan(&got); err != nil || got != "{002}" || count != 2 {
		t.Fatal(got, count, err)
	}
}

// A domain check can run before the cached result is revalidated. Even a
// genuine revalidation failure cannot prove that this Bind was harmless.
func TestIntegrationDomainInputNoRetry(t *testing.T) {
	ctx := t.Context()
	c, ddl := session(t, database(t)), session(t, database(t))
	table := fmt.Sprintf("domain_retry_%d", time.Now().UnixNano())
	run(t, ddl, "CREATE TABLE "+table+"(v int)")
	defer run(t, ddl, "DROP TABLE "+table)
	run(t, c, "CREATE TEMP SEQUENCE inputs; CREATE DOMAIN pg_temp.checked AS int CHECK (nextval('inputs') > 0)")
	q := "INSERT INTO " + table + " (v) VALUES ($1::pg_temp.checked) RETURNING *"
	run(t, c, q, 1)
	run(t, ddl, "ALTER TABLE "+table+" ADD label text")
	_, err := c.ExecContext(ctx, q, 2)
	serverFailure(t, err, "0A000")
	if got := plans(t, c); len(got) != 0 {
		t.Fatal(got)
	}
	var checked, inserted int
	if err := c.QueryRowContext(ctx, "SELECT last_value, (SELECT count(*) FROM "+table+") FROM inputs").Scan(&checked, &inserted); err != nil || checked != 2 || inserted != 1 {
		t.Fatal(checked, inserted, err)
	}
	run(t, c, q, 3)
}

func TestIntegrationTransactionalPlans(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "SET TIME ZONE 'UTC'; CREATE TEMP TABLE target(v timestamp)")
	const q = "INSERT INTO target VALUES ($1) RETURNING v"
	stmt, err := c.PrepareContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	instant := time.Date(2026, 2, 3, 12, 0, 0, 0, time.FixedZone("east", 5*3600))
	check := func(s *sql.Stmt, hour int) {
		t.Helper()
		var got time.Time
		if err := s.QueryRowContext(ctx, instant).Scan(&got); err != nil || got.Hour() != hour || got.Location() != time.UTC {
			t.Fatal(got, err)
		}
	}
	check(stmt, 12)
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	shared := tx.StmtContext(ctx, stmt)
	check(shared, 12)
	run(t, tx, "SAVEPOINT before_ddl")
	run(t, tx, "ALTER TABLE target ALTER COLUMN v TYPE timestamptz")
	check(shared, 7)
	run(t, tx, "ROLLBACK TO SAVEPOINT before_ddl")
	check(shared, 12)
	run(t, tx, "ALTER TABLE target ALTER COLUMN v TYPE timestamptz")
	check(shared, 7)
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	check(stmt, 12)
}

func TestIntegrationSessionPlanChanges(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	base := fmt.Sprintf("route_%d", time.Now().UnixNano())
	a, b := base+"_a", base+"_b"
	run(t, c, "CREATE SCHEMA "+a+"; CREATE SCHEMA "+b)
	defer run(t, c, "DROP SCHEMA "+a+" CASCADE; DROP SCHEMA "+b+" CASCADE")
	run(t, c, "CREATE TABLE "+a+".items(v int); CREATE TABLE "+b+".items(v text)")
	run(t, c, "SET search_path TO "+a)
	const q = "INSERT INTO items VALUES ($1)"
	run(t, c, q, "001")
	run(t, c, "BEGIN; SET LOCAL search_path TO "+b)
	run(t, c, q, "002")
	run(t, c, "COMMIT")
	run(t, c, q, "003")
	run(t, c, "SELECT pg_catalog.set_config('search_path', $1, false)", b)
	run(t, c, q, "004")
	run(t, c, "CREATE TEMP TABLE items(v int)")
	run(t, c, q, "005")
	run(t, c, "DROP TABLE pg_temp.items")
	run(t, c, q, "006")
	var first, second string
	err := c.QueryRowContext(ctx, "SELECT (SELECT array_agg(v ORDER BY v) FROM "+a+".items), (SELECT array_agg(v ORDER BY v) FROM "+b+".items)").Scan(&first, &second)
	if err != nil || first != "{1,3}" || second != "{002,004,006}" {
		t.Fatal(first, second, err)
	}
	// The schema command is between two result sets. Its tag must
	// survive both a short read and a later command error.
	for _, tail := range []string{"SELECT 2", "SELECT 1/0"} {
		run(t, c, q, "007")
		rows, err := c.QueryContext(ctx, "SELECT 1; ALTER TABLE items ADD COLUMN note text; "+tail)
		if err != nil {
			t.Fatal(err)
		}
		err = rows.Close()
		if tail == "SELECT 2" {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			serverFailure(t, err, "22012")
		}
		if got := plans(t, c); len(got) != 0 {
			t.Fatal("missed schema tag", got)
		}
		run(t, c, "ALTER TABLE items DROP COLUMN IF EXISTS note")
	}
}
