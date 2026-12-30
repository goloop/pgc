package pg

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goloop/pgc/internal/pgwire"
)

func TestStatementCacheBudget(t *testing.T) {
	cache := statementCache{capacity: 1000}
	if cache.name(strings.Repeat("x", (64<<10)+1)) != "" {
		t.Fatal("oversize SQL received a name")
	}
	for i := range 200 {
		query := fmt.Sprint(i) + strings.Repeat("x", 64000)
		plan := &cacheEntry{Plan: pgwire.Plan{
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
	cache := statementCache{capacity: 2}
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

func TestLocalParameterNeverRetained(t *testing.T) {
	cache := statementCache{capacity: 2}
	const query = "SELECT $1::pg_catalog.custom"
	p := &cacheEntry{Plan: pgwire.Plan{Name: cache.planName(query), Statement: &pgwire.Statement{ParamOIDs: []uint32{65537}}}}
	cache.remember(query, p)
	if cache.lookup(query) != nil || len(cache.pending) != 1 || cache.pending[0] != p.Name {
		t.Fatal("retained database-local parameter type")
	}
}
