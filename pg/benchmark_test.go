package pg_test

import (
	"context"
	"os"
	"testing"

	"github.com/goloop/pgc/pg"
)

func BenchmarkRoundTrip(b *testing.B) {
	const stable = "SELECT $1::bigint, $2::pg_catalog.text"
	for _, tc := range []struct {
		name, query string
		capacity    int
		strict      bool
	}{
		{"unnamed", stable, -1, false},
		{"inferred", "SELECT $1::bigint, $2::text", 128, false},
		{"cached", stable, 128, false},
		{"strict", stable, 128, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			dsn := os.Getenv("PGC_DATABASE_URL")
			if dsn == "" {
				b.Skip("PGC_DATABASE_URL is not set")
			}
			cfg, err := pg.ParseConfig(dsn)
			if err != nil {
				b.Fatal(err)
			}
			cfg.StatementCacheCapacity = tc.capacity
			cfg.StrictReset = tc.strict
			db, err := pg.OpenDB(cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			if err := db.PingContext(ctx); err != nil {
				b.Fatal(err)
			}
			var n int64
			var text string
			for b.Loop() {
				if err := db.QueryRowContext(ctx, tc.query, 42, "hello").Scan(&n, &text); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
