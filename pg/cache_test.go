package pg

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goloop/pgc/internal/pgwire"
)

func TestStatementCacheBudget(t *testing.T) {
	cache := statementCache{capacity: 1000}
	if cache.name(strings.Repeat("x", (64<<10)+1)) != "" {
		t.Fatal("oversize SQL received a name")
	}
	for i := range 200 {
		query := fmt.Sprint(i) + strings.Repeat("x", 64000)
		plan := &cacheEntry{parsedAt: time.Now(), Plan: pgwire.Plan{
			Name: cache.name(query),
			Statement: &pgwire.Statement{
				ParamOIDs: []uint32{23, 1007},
				Columns:   []pgwire.Column{{Name: "value", TypeOID: 23}},
			},
		}}
		cache.remember(query, plan)
		if cache.bytes > maxPlanBytes || cache.lookup(query) != plan || len(plan.Formats) != 1 || plan.Formats[0] != 1 {
			t.Fatal("cache limit or format selection", i, cache.bytes)
		}
	}
	if len(cache.pending) == 0 || len(cache.pending)+cache.order.Len() != 200 || len(cache.entries) != cache.order.Len() {
		t.Fatal("missing eviction", len(cache.pending), cache.order.Len())
	}
	cache.clear()
	if cache.serial != 200 || cache.order.Len() != 0 || len(cache.entries)+len(cache.pending)+cache.bytes != 0 {
		t.Fatal("discard left stale entries or reused a name")
	}
}

func TestNamedStatementEligibility(t *testing.T) {
	cache := statementCache{capacity: 2, conservative: true}
	for _, q := range []string{
		" SELECT $1::INT + 2; ",
		"SELECT $1::pg_catalog.int4 AS n,$2 :: pg_catalog.text",
		"SELECT * FROM app.items WHERE items.id=$1::bigint",
		"INSERT INTO pg_temp.t VALUES ($1::integer) RETURNING *",
		"UPDATE app.t SET n=$1::integer WHERE t.id=$2::bigint",
		"DELETE FROM app.t WHERE t.id=$1::bigint",
		"VALUES($1::boolean),($2::boolean)",
	} {
		if cache.planName(q) == "" {
			t.Errorf("expected a reusable plan for %q", q)
		}
	}
	for _, q := range []string{
		"INSERT INTO app.t VALUES ($1)", "SELECT $1::int,$2",
		"SELECT $1::int,$1", "SELECT * FROM t WHERE $1::boolean",
		"INSERT INTO values VALUES($1::int)", "UPDATE t SET n=$1::int",
		"SELECT $1::int4", "SELECT $1::text", "SELECT $1::app.state",
		"SELECT $1::integerish", "SELECT $1::timestampz", "SELECT $1::pg_catalog",
		"SELECT app.f($1::int)", "SELECT * FROM app.f ($1::int)",
		"SELECT $1, '$1::int'", "SELECT $1 /* ::integer */",
		"SELECT $1::int -- + $2", "SELECT $$ $1::int $$, $2",
		"SELECT $1::int; SELECT $2::int", "SELECT $1::\"int\"",
		"SELECT $1::int AS \"ad hoc\"", "SELECT $1::int FROM a.b JOIN c ON true",
	} {
		if cache.planName(q) != "" {
			t.Errorf("unexpected persistent plan for %q", q)
		}
	}
}

func TestConservativeLocalParameterNeverRetained(t *testing.T) {
	cache := statementCache{capacity: 2, conservative: true}
	const query = "SELECT $1::pg_catalog.custom"
	p := cache.newPlan(query)
	p.Statement = &pgwire.Statement{ParamOIDs: []uint32{65537}}
	cache.remember(query, p)
	if cache.lookup(query) != nil || len(cache.pending) != 1 || cache.pending[0] != p.Name {
		t.Fatal("retained database-local parameter type")
	}
}

func TestPlanAgeFromParse(t *testing.T) {
	const query = "WITH t AS (SELECT * FROM items WHERE id=$1) SELECT * FROM t"
	s := statementCache{capacity: 2}
	p := s.newPlan(query)
	if p.Name == "" || p.parsedAt.IsZero() {
		t.Fatal("missing name or Parse time")
	}
	p.Statement = &pgwire.Statement{ParamOIDs: []uint32{23}}
	p.parsedAt = time.Now().Add(-maxPlanAge / 2)
	start := p.parsedAt
	s.remember(query, p)
	for range 3 {
		if s.lookup(query) != p || p.parsedAt != start {
			t.Fatal("use extended the lifetime of a plan")
		}
	}
	p.parsedAt = time.Now().Add(-maxPlanAge)
	if s.lookup(query) != nil || s.bytes != 0 || s.order.Len() != 0 || !reflect.DeepEqual(s.pending, []string{p.Name}) {
		t.Fatal("expired name was not retired")
	}
	if next := s.newPlan(query); next.Name == p.Name || next.Name == "" {
		t.Fatal("missing replacement")
	}
}

func TestArgumentFreePolicy(t *testing.T) {
	s := statementCache{capacity: 1}
	for _, query := range []string{
		"SELECT 1", " (select now()) ; ", "/* query */ WITH t AS (VALUES(1)) TABLE t",
		"-- latest\nSELECT * FROM items", "delete from items", "insert into items default values",
	} {
		if !s.cacheQuery(query) {
			t.Error(query)
		}
	}
	for _, query := range []string{
		"SELECT 1; SELECT 2", "SELECT 1; -- comment", "SELECT 1; COMMIT;",
		"SELECT ';'", "BEGIN", "COPY t TO STDOUT", "RESET ALL", "DISCARD ALL", "/*",
		"SELECT * FROM pg_catalog.PG_PREPARED_STATEMENTS", "SELECT " + strings.Repeat("x", maxQueryBytes),
	} {
		if s.cacheQuery(query) {
			t.Error(query)
		}
	}
	s.conservative = true
	if s.cacheQuery("SELECT 1") || s.planName("WITH t AS (SELECT $1) TABLE t") != "" {
		t.Fatal("conservative mode admitted an unchecked statement")
	}
}

func TestSessionChangeDetection(t *testing.T) {
	for _, query := range []string{"set_config", "SELECT pg_catalog.SeT_ConFig('search_path', $1, true)", "a___set_config('a', 'b', false)"} {
		if !setsConfig(query) {
			t.Error(query)
		}
	}
	for _, query := range []string{"SET plan_cache_mode = auto", " SET LOCAL plan_cache_mode TO force_custom_plan; ", "reset plan_cache_mode"} {
		if !keepPlansOnSet(query) {
			t.Error(query)
		}
	}
	for _, query := range []string{"SET search_path TO a", "RESET ALL", "SET role 'x'", "SET plan_cache_mode=auto; SET search_path TO a"} {
		if keepPlansOnSet(query) {
			t.Error(query)
		}
	}
	for _, query := range []string{"SELECT set_config('plan_cache_mode', $1, true)", "SELECT pg_catalog.set_config ('statement_timeout', '30s', true)"} {
		if setsConfig(query) {
			t.Error(query)
		}
	}
	for _, query := range []string{
		"SELECT set_config($1, $2, true)", "SELECT set_config('plan_cache_mode'||'x', $1, true)",
		"SELECT set_config('plan_cache_mode', $1, true), set_config('role', $2, true)",
	} {
		if !setsConfig(query) {
			t.Error(query)
		}
	}
}
