//go:build integration

package pg_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func databaseURL(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("PGC_DATABASE_URL")
	if dsn == "" {
		t.Skip("PGC_DATABASE_URL is not set")
	}
	return dsn
}

func database(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgc", databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

func session(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func run(t *testing.T, c interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, q string, args ...any) sql.Result {
	t.Helper()
	r, err := c.ExecContext(t.Context(), q, args...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestIntegrationRowsAndMetadata(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	rows, err := c.QueryContext(ctx, `SET application_name='metadata';
		SELECT 7::int4 AS a,'xyz'::varchar(13), 1.50::numeric(18,2), 'a'::text, null::bytea;
		SELECT 2 AS b WHERE false; SELECT 3::int8 AS c`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil || len(types) != 5 {
		t.Fatal(types, err)
	}
	for i, name := range []string{"INT4", "VARCHAR", "NUMERIC", "TEXT", "BYTEA"} {
		if types[i].DatabaseTypeName() != name {
			t.Fatalf("column %d: %s", i, types[i].DatabaseTypeName())
		}
		if _, ok := types[i].Nullable(); ok {
			t.Fatal("guessed nullability")
		}
	}
	if types[0].ScanType() != reflect.TypeFor[int64]() || types[4].ScanType() != reflect.TypeFor[[]byte]() {
		t.Fatal(types)
	}
	if n, ok := types[1].Length(); !ok || n != 13 {
		t.Fatal(n, ok)
	}
	if n, ok := types[3].Length(); !ok || n != math.MaxInt64 {
		t.Fatal(n, ok)
	}
	if p, s, ok := types[2].DecimalSize(); !ok || p != 18 || s != 2 {
		t.Fatal(p, s, ok)
	}
	if !rows.Next() || rows.Next() || !rows.NextResultSet() || rows.Next() {
		t.Fatal(rows.Err())
	}
	if cols, err := rows.Columns(); err != nil || len(cols) != 1 || cols[0] != "b" {
		t.Fatal(cols, err)
	}
	if !rows.NextResultSet() || !rows.Next() {
		t.Fatal(rows.Err())
	}
	var n int
	if err := rows.Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if rows.Next() || rows.NextResultSet() || rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	rows, err = c.QueryContext(ctx, "SELECT 1; SELECT 1/0")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	var se *pg.Error
	if err := rows.Close(); !errors.As(err, &se) || se.Code != "22012" {
		t.Fatal(err)
	}
	if err := c.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationEarlyClose(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	for _, tc := range []struct {
		q    string
		args []any
	}{
		{"SELECT generate_series(1,10000);SELECT 3", nil},
		{"SELECT generate_series(1,$1::int)", []any{10000}},
	} {
		rows, err := c.QueryContext(ctx, tc.q, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal(rows.Err())
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := c.QueryRowContext(ctx, "SELECT 42").Scan(&n); err != nil || n != 42 {
			t.Fatal(n, err)
		}
	}
}

func TestIntegrationTimeZone(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "SET TIME ZONE 'Asia/Kathmandu'")
	wall := time.Date(2026, 7, 15, 4, 3, 2, 123456000, time.UTC)
	instant := wall.Add(-5*time.Hour - 45*time.Minute)
	var stamp, ts, day time.Time
	check := func(err error) {
		t.Helper()
		if err != nil || stamp != wall || !ts.Equal(instant) || ts.Location() != time.UTC || day != wall.Truncate(24*time.Hour) {
			t.Fatal(stamp, ts, day, err)
		}
	}
	check(c.QueryRowContext(ctx, `SELECT '2026-07-15 04:03:02.123456'::timestamp,
		'2026-07-15 04:03:02.123456'::timestamptz, DATE '2026-07-15'`).Scan(&stamp, &ts, &day))
	input := instant.In(time.FixedZone("session", 20700))
	check(c.QueryRowContext(ctx, "SELECT $1::timestamp,$2::timestamptz,$3::date", input, input, input).Scan(&stamp, &ts, &day))
	var pos, neg string
	if err := c.QueryRowContext(ctx, "SELECT 'infinity'::timestamp, '-infinity'::date").Scan(&pos, &neg); err != nil || pos != "infinity" || neg != "-infinity" {
		t.Fatal(pos, neg, err)
	}
}

func TestIntegrationTimePrecision(t *testing.T) {
	c := session(t, database(t))
	run(t, c, "SET TIME ZONE 'UTC'")
	zone := time.FixedZone("", 5*3600+30*60)
	for _, year := range []int{2026, 1969, 0} {
		end := time.Date(year, 12, 31, 23, 59, 59, 999999999, zone)
		wall := time.Date(year, 12, 31, 23, 59, 59, 999999000, time.UTC)
		instant := wall.Add(-5*time.Hour - 30*time.Minute)
		for _, tc := range []struct {
			query string
			arg   any
		}{
			{`SELECT $1::timestamp, $2::timestamptz, $3::time, $4::timetz`, end},
			{`SELECT ($1::timestamp[])[1], ($2::timestamptz[])[1], ($3::time[])[1], ($4::timetz[])[1]`, []time.Time{end}},
		} {
			var stamp, ts time.Time
			var clock, zoned string
			err := c.QueryRowContext(t.Context(), tc.query, tc.arg, tc.arg, tc.arg, tc.arg).Scan(&stamp, &ts, &clock, &zoned)
			if err != nil || stamp != wall || ts != instant || clock != "23:59:59.999999" || zoned != "23:59:59.999999+05:30" {
				t.Errorf("%T %v: got %v, %v, %q, %q, %v", tc.arg, end, stamp, ts, clock, zoned, err)
			}
		}
	}
}

func TestIntegrationTimestampVersion(t *testing.T) {
	c := session(t, database(t))
	run(t, c, `CREATE TEMP TABLE revisions (stamp timestamptz, edits int DEFAULT 0);
		INSERT INTO revisions (stamp) VALUES ('1970-01-01 00:00:00+00'), ('2026-10-26 06:00:00.123456+00')`)
	for _, version := range []time.Time{time.Unix(0, 0).UTC(), time.Date(2026, 10, 26, 6, 0, 0, 123456000, time.UTC)} {
		for _, tc := range []struct {
			delta time.Duration
			want  int64
		}{{-time.Nanosecond, 0}, {0, 1}, {789 * time.Nanosecond, 1}, {time.Microsecond, 0}} {
			arg := version.Add(tc.delta)
			r := run(t, c, "UPDATE revisions SET edits = edits + 1 WHERE stamp = $1", arg)
			if n, err := r.RowsAffected(); err != nil || n != tc.want {
				t.Errorf("version %v, parameter %v: updated %d rows, want %d (%v)", version, arg, n, tc.want, err)
			}
		}
	}
}

type arrayText []byte

func (v arrayText) Value() (driver.Value, error) { return []byte(v), nil }

type names []string

func (names) Value() (driver.Value, error) { return "{chosen}", nil }

func TestIntegrationParameters(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	var label, stringsArray, intsArray, idsArray, provided string
	type code string
	x := code("abc")
	p := &x
	const id = "2ff95861-ba37-4f2b-a49d-813629b26892"
	err := c.QueryRowContext(ctx, `SELECT $1::text,$2::text[],$3::int[],$4::uuid[],$5::text[]`,
		&p, []code{"x", "NULL", "a,b", ""}, []int{1, 2}, []string{id}, names{"ignored"}).Scan(&label, &stringsArray, &intsArray, &idsArray, &provided)
	if err != nil || label != "abc" || stringsArray != `{x,"NULL","a,b",""}` || intsArray != "{1,2}" || idsArray != "{"+id+"}" || provided != "{chosen}" {
		t.Fatal(label, stringsArray, intsArray, idsArray, provided, err)
	}
	var missing, empty []byte
	var document json.RawMessage
	var nullDoc *json.RawMessage
	var exact string
	var a, b *string
	err = c.QueryRowContext(ctx, `SELECT $1::bytea,$2::bytea,$3::jsonb,$4::json,$5::numeric,$6::integer[],$7::text[]`,
		[]byte(nil), []byte{}, json.RawMessage("null"), (*json.RawMessage)(nil), "123456789012345678901.2300", []int{}, []string(nil)).
		Scan(&missing, &empty, &document, &nullDoc, &exact, &a, &b)
	if err != nil || missing != nil || empty == nil || len(empty) != 0 || string(document) != "null" || nullDoc != nil || exact != "123456789012345678901.2300" || a == nil || *a != "{}" || b != nil {
		t.Fatal(missing, empty, document, nullDoc, exact, a, b, err)
	}
	run(t, c, "CREATE TEMP TABLE seed(x int); CREATE TYPE pg_temp.color AS ENUM ('black','white'); CREATE DOMAIN pg_temp.payload AS bytea")
	var colors string
	var payload []byte
	err = c.QueryRowContext(ctx, "SELECT $1::pg_temp.color[], $2::pg_temp.payload", []code{"black", "white"}, []byte{0, 255}).Scan(&colors, &payload)
	if err != nil || colors != "{black,white}" || !bytes.Equal(payload, []byte{0, 255}) {
		t.Fatal(colors, payload, err)
	}
	run(t, c, "SET bytea_output='escape'")
	if err := c.QueryRowContext(ctx, "SELECT $1::bytea", []byte{0, 1, 92, 255}).Scan(&payload); err != nil || !bytes.Equal(payload, []byte{0, 1, 92, 255}) {
		t.Fatal(payload, err)
	}
	for _, v := range []any{sql.Named("bad", 1), []string{"x"}, "bad\x00text"} {
		if _, err := c.ExecContext(ctx, "SELECT $1::text", v); err == nil {
			t.Fatalf("accepted %T", v)
		}
	}
	if err := c.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationNoticeAndLargeField(t *testing.T) {
	cfg, err := pg.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	var notices []string
	cfg.OnNotice = func(e *pg.Error) { notices = append(notices, e.Message) }
	db, err := pg.OpenDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run(t, db, `DO $$ BEGIN RAISE NOTICE 'session event'; END $$`)
	if !strings.Contains(strings.Join(notices, " "), "session event") {
		t.Fatal(notices)
	}
	p := bytes.Repeat([]byte{0, 1, 255}, 1500000)
	var got []byte
	if err := db.QueryRowContext(t.Context(), "SELECT $1::bytea", p).Scan(&got); err != nil || !bytes.Equal(got, p) {
		t.Fatal(len(got), err)
	}
	cfg.MaxMessageBytes = 1024
	small, err := pg.OpenDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	err = small.QueryRowContext(t.Context(), "SELECT repeat('x',2048)").Scan(&got)
	if !errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("oversize: %v", err)
	}
	if err := small.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationArrayParameters(t *testing.T) {
	c := session(t, database(t))
	run(t, c, "SET TIME ZONE 'America/New_York'")
	v := time.Date(2025, 3, 2, 1, 2, 3, 4000, time.FixedZone("source", 20700))
	for _, tc := range []struct {
		typ     string
		arg     any
		literal string
	}{
		{"boolean", []bool{true, false}, "true,false"},
		{"int2", []int16{-1, 2}, "-1,2"},
		{"integer", []uint8{0, 1, 255}, "0,1,255"},
		{"smallint", arrayText("{7,42}"), "7,42"},
		{"int4", []sql.NullInt32{{Int32: 5, Valid: true}, {}}, "5,NULL"},
		{"int8", []int64{math.MaxInt64}, "9223372036854775807"},
		{"oid", []uint32{math.MaxUint32}, "4294967295::oid"},
		{"float4", []float32{1.125}, "1.125"},
		{"float8", []float64{math.Inf(-1), math.NaN()}, "'-Infinity','NaN'"},
		{"numeric", []string{"1.0000", "92000000000000000000.123"}, "1.0000,92000000000000000000.123"},
		{"bytea", [][]byte{{0, 92, 255}, {}, nil}, "decode('005cff','hex'),decode('','hex'),NULL"},
		{"json", []json.RawMessage{json.RawMessage("null"), nil}, "'null',NULL"},
		{"jsonb", []json.RawMessage{json.RawMessage(`{"a":1}`)}, `'{"a":1}'`},
		{"date", []time.Time{v}, "'2025-03-02'"},
		{"timestamp", []time.Time{v}, "'2025-03-02 01:02:03.000004'"},
		{"timestamptz", []time.Time{v}, "'2025-03-02 01:02:03.000004+05:45'"},
		{"time", []time.Time{v}, "'01:02:03.000004'"},
		{"timetz", []time.Time{v}, "'01:02:03.000004+05:45'"},
		{"interval", []string{"2 days"}, "'2 days'"},
		{"inet", []string{"2001:db8::1"}, "'2001:db8::1'"},
		{"cidr", []string{"192.0.2.0/24"}, "'192.0.2.0/24'"},
		{"macaddr", []string{"00:11:22:33:44:55"}, "'00:11:22:33:44:55'"},
		{"macaddr8", []string{"00:11:22:33:44:55:66:77"}, "'00:11:22:33:44:55:66:77'"},
		{"int4range", []string{"[1,4)"}, "'[1,4)'"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			// Compare the server's canonical output for a bound slice with
			// the corresponding literal under the same session settings.
			query := "SELECT $1::" + tc.typ + "[],ARRAY[" + tc.literal + "]::" + tc.typ + "[]"
			var got, want string
			if err := c.QueryRowContext(t.Context(), query, tc.arg).Scan(&got, &want); err != nil || got != want {
				t.Fatal(got, want, err)
			}
		})
	}
}

func TestIntegrationStreamBeyondCatalogBudget(t *testing.T) {
	db := database(t)
	rows, err := db.QueryContext(t.Context(), "SELECT i,repeat('a',1048576) FROM generate_series(1,65) AS i")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var i int
		var data sql.RawBytes
		n++
		if err := rows.Scan(&i, &data); err != nil || n != i || len(data) != 1<<20 {
			t.Fatal(n, i, len(data), err)
		}
	}
	if err := rows.Err(); err != nil || n != 65 {
		t.Fatal(n, err)
	}
}
