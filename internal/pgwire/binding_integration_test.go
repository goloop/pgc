//go:build integration

package pgwire

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// Revalidation uses a named statement's original parameter types. A Bind
// can still succeed when the resulting assignment cast loses an offset.
func TestIntegrationFixedParameterTypes(t *testing.T) {
	ctx := t.Context()
	c, _ := dialIntegration(t)
	if err := c.Exec("SET TIME ZONE 'UTC'; CREATE TEMP TABLE moments(v timestamp)"); err != nil {
		t.Fatal(err)
	}
	const query = "INSERT INTO moments VALUES ($1)"
	old := Plan{Name: "old"}
	if err := c.Prepare(ctx, &old, query); err != nil {
		t.Fatal(err)
	}
	if err := c.Exec("ALTER TABLE moments ALTER COLUMN v TYPE timestamptz"); err != nil {
		t.Fatal(err)
	}
	fresh := Plan{Name: "fresh"}
	if err := c.Prepare(ctx, &fresh, query); err != nil {
		t.Fatal(err)
	}
	if old.Statement.ParamOIDs[0] != 1114 || fresh.Statement.ParamOIDs[0] != 1184 {
		t.Fatal(old.Statement.ParamOIDs, fresh.Statement.ParamOIDs)
	}
	for _, p := range []*Plan{&old, &fresh} {
		s, err := c.Execute(ctx, p, query, [][]byte{[]byte("2026-02-03 12:00+05")})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Drain(); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := c.Query("SELECT name,parameter_types::oid[] FROM pg_prepared_statements ORDER BY name")
	if err != nil || len(rows) != 2 || rows[0][1].S != "{1184}" || rows[1][1].S != "{1114}" {
		t.Fatal(rows, err)
	}
	rows, err = c.Query("SELECT extract(hour FROM v) FROM moments ORDER BY v")
	if err != nil || len(rows) != 2 || rows[0][0].S != "7" || rows[1][0].S != "12" {
		t.Fatal(rows, err)
	}
	t.Log("named Bind accepted OID 1114 after ALTER, UTC hour 12. Fresh OID 1184 wrote UTC hour 7")
}

func TestIntegrationDescribeHoldsLocks(t *testing.T) {
	c, _ := dialIntegration(t)
	ddl, _ := dialIntegration(t)
	table := fmt.Sprintf("bind_lock_%d", time.Now().UnixNano())
	if err := ddl.Exec("CREATE TABLE " + table + "(v timestamp)"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ddl.Exec("DROP TABLE " + table); err != nil {
			t.Error(err)
		}
	}()
	if err := ddl.Exec("SET lock_timeout='100ms'"); err != nil {
		t.Fatal(err)
	}
	query := "INSERT INTO " + table + " VALUES ($1)"
	b, err := c.DescribeForBind(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	alter := "ALTER TABLE " + table + " ALTER COLUMN v TYPE timestamptz"
	var se *ServerError
	if err := ddl.Exec(alter); !errors.As(err, &se) || se.Code != "55P03" {
		t.Fatalf("expected a lock timeout, got %v", err)
	}
	if c.Ready() || b.Statement().ParamOIDs[0] != 1114 {
		t.Fatal("lost description or lock")
	}
	s, err := b.Execute([][]byte{[]byte("2026-02-03 12:00")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Drain(); err != nil {
		t.Fatal(err)
	}
	if err := ddl.Exec(alter); err != nil {
		t.Fatal(err)
	}
	next, err := c.DescribeForBind(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.Statement().ParamOIDs[0] != 1184 {
		t.Fatal(next.Statement())
	}
	if err := next.Close(); err != nil || !c.Ready() {
		t.Fatal("abandoned binding", err)
	}
	t.Log("concurrent ALTER received 55P03 before Bind, succeeded after Sync. Next Parse inferred 1184")
}
