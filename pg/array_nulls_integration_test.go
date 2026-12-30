//go:build integration

package pg_test

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationArrayNulls(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	word, empty := "NULL", ""
	for _, setting := range []string{"on", "off"} {
		run(t, c, "SET array_nulls="+setting)
		for _, typ := range []string{"text", "varchar", "bpchar"} {
			query := "SELECT a,a[1],a[2],a[3],$2::int FROM (SELECT $1::" + typ + "[] AS a) t"
			for _, input := range []any{
				[]*string{nil, &word, &empty},
				[]any{nil, "NULL", ""},
				[]sql.NullString{{}, {String: word, Valid: true}, {String: empty, Valid: true}},
			} {
				var raw, literal, blank string
				var missing sql.NullString
				var n int
				err := c.QueryRowContext(ctx, query, input, 7).Scan(&raw, &missing, &literal, &blank, &n)
				if err != nil || raw != "{NULL,\"NULL\",\"\"}" || missing.Valid || literal != "NULL" || blank != "" || n != 7 {
					t.Fatalf("%s %s %T: %q %#v %q %q %d, %v", setting, typ, input, raw, missing, literal, blank, n, err)
				}
			}
		}
		var emptyArray, missing sql.NullString
		if err := c.QueryRowContext(ctx, "SELECT $1::text[],$2::text[]", []string{}, []string(nil)).Scan(&emptyArray, &missing); err != nil || !emptyArray.Valid || emptyArray.String != "{}" || missing.Valid {
			t.Fatal(emptyArray, missing, err)
		}
		// The server still emits distinct tokens for null and literal
		// elements, irrespective of the text input setting.
		var raw any
		if err := c.QueryRowContext(ctx, "SELECT ARRAY[NULL,'NULL','null','']::text[]").Scan(&raw); err != nil || raw != "{NULL,\"NULL\",\"null\",\"\"}" {
			t.Fatal(raw, err)
		}
	}
}

func TestIntegrationArrayNullsLocal(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "SET array_nulls=on; CREATE TEMP TABLE marker(id int); CREATE TYPE pg_temp.tone AS ENUM ('NULL')")
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const q = "SELECT $1::pg_temp.tone[]"
	input := []any{nil, "NULL"}
	check := func() {
		t.Helper()
		var got string
		if err := tx.QueryRowContext(ctx, q, input).Scan(&got); err != nil || got != "{NULL,\"NULL\"}" {
			t.Fatal(got, err)
		}
	}
	check()
	run(t, tx, "SAVEPOINT flag")
	run(t, tx, "SELECT set_config('array_nulls',$1,true)", "off")
	_, err = tx.ExecContext(ctx, q, input)
	if err == nil || !strings.Contains(err.Error(), "array_nulls") || errors.Is(err, driver.ErrBadConn) || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	// Conversion failed locally. The transaction and its setting survive.
	var setting, literal string
	if err := tx.QueryRowContext(ctx, "SELECT current_setting('array_nulls'),($1::pg_temp.tone[])[1]", []string{"NULL"}).Scan(&setting, &literal); err != nil || setting != "off" || literal != "NULL" {
		t.Fatal(setting, literal, err)
	}
	run(t, tx, "ROLLBACK TO flag")
	check()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
