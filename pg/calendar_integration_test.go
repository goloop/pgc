//go:build integration

package pg

import (
	"database/sql/driver"
	"io"
	"os"
	"testing"
	"time"
)

// Query through the driver so the test can check the formats actually
// negotiated on each execution as well as the values presented to Scan.
func TestCalendarResultFormats(t *testing.T) {
	dsn := os.Getenv("PGC_DATABASE_URL")
	if dsn == "" {
		t.Skip("PGC_DATABASE_URL is not set")
	}
	cfg, err := ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConservativePlans, cfg.ProxyMode, cfg.StatementCacheCapacity = false, false, 2
	connector, err := NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := connector.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := raw.(*Conn)
	defer c.Close()

	// Sample the entire finite range, including both endpoints, leap
	// days, the BC boundary, the two epochs and 5- to 7-digit years.
	const query = `WITH samples(n,d,ts) AS (
	VALUES (-10, NULL::date, NULL::timestamp),
		(-9, '-infinity', '-infinity'), (-8, 'infinity', 'infinity'),
		(-7, '5874897-12-31', '294276-12-31 23:59:59.999999'),
		(-6, '0001-02-29 BC', '0001-02-29 23:59:59.999999 BC'),
		(-5, '0001-01-01', '0001-01-01 00:00:00.000001'),
		(-4, '1969-12-31', '1969-12-31 23:59:59.999999'),
		(-3, '1999-12-31', '1999-12-31 23:59:59.999999'),
		(-2, '2000-02-29', '2000-01-01 00:00:00'),
		(-1, '10000-01-01', '10000-01-01 00:00:00.000001')
	UNION ALL
	SELECT n, date '4714-11-24 BC' + (n*2147483493::bigint/$1::int)::int,
		timestamp '4714-11-24 BC' + (n*109203527::bigint/$1)*interval '1 day'
			+ (n*81000007::bigint % 86400000000)*interval '1 microsecond'
	FROM generate_series(0,$1) n
)
SELECT d, ts, ts AT TIME ZONE 'UTC' FROM samples ORDER BY n`
	const steps = 4096
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(steps)}}
	type row [3]driver.Value
	for _, zone := range []string{"UTC", "Asia/Kathmandu", "America/New_York", "Pacific/Kiritimati", "Etc/GMT+12"} {
		if _, err := c.ExecContext(t.Context(), "SET TIME ZONE '"+zone+"'", nil); err != nil {
			t.Fatal(err)
		}
		var text []row
		for pass := range 3 {
			rows, err := c.QueryContext(t.Context(), query, args)
			if err != nil {
				t.Fatal(zone, err)
			}
			for i := range 3 {
				if rows.(*Rows).stream.Binary(i) != (pass > 0) {
					t.Fatalf("%s pass %d column %d: unexpected result format", zone, pass, i)
				}
			}
			count := 0
			for {
				var got row
				err := rows.Next(got[:])
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(zone, pass, count, err)
				}
				if got[1] != got[2] {
					t.Fatalf("%s row %d: UTC timestamp %v, instant %v", zone, count, got[1], got[2])
				}
				if pass == 0 {
					text = append(text, got)
				} else if count >= len(text) || text[count] != got {
					t.Fatalf("%s row %d: binary %v differs from text", zone, count, got)
				}
				count++
			}
			if err := rows.Close(); err != nil || count != steps+11 {
				t.Fatal(zone, pass, count, err)
			}
		}
		t.Logf("%s: %d rows, text and two binary executions", zone, len(text))
	}

	// Make the hot statement expire without slowing down the suite. The
	// next use has to parse again and retire the old server name.
	old := c.cache.lookup(query)
	if old == nil {
		t.Fatal("missing hot plan")
	}
	old.parsedAt = time.Now().Add(-maxPlanAge)
	if _, err := c.ExecContext(t.Context(), query, args); err != nil {
		t.Fatal(err)
	}
	fresh := c.cache.lookup(query)
	if fresh == nil || fresh.Name == old.Name || len(c.cache.pending) != 0 {
		t.Fatal("expired plan survived")
	}
	rows, err := c.QueryContext(t.Context(), "SELECT name FROM pg_prepared_statements", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	dst := make([]driver.Value, 1)
	if err = rows.Next(dst); err != nil || dst[0] != fresh.Name || rows.Next(dst) != io.EOF {
		t.Fatal("unexpected server plan", dst, err)
	}
}
