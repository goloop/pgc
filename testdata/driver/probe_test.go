//go:build integration

package sample

import (
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestGeneratedScans(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open(pg.DriverName, os.Getenv("PGC_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL TIME ZONE 'Asia/Kathmandu'; SET LOCAL IntervalStyle = 'postgres'"); err != nil {
		t.Fatal(err)
	}
	q := New(db).WithTx(tx)
	const id = "41a78678-ea25-4734-b8aa-68303416a304"
	wall := time.Date(2026, 8, 12, 1, 2, 3, 456789000, time.UTC)
	want := RequiredSample{
		Flag: true, SmallValue: -123, Regular: 456, BigValue: 9007199254740993, ObjectRef: 4294967295,
		Approx: 1.25, Precise: 2.75, Words: "Київ", ShortText: "text", Padded: "abc", AliasName: "entry", Folded: "MiXeD",
		Data: []byte{}, Birthday: wall.Truncate(24 * time.Hour), ClockTime: "09:12:13", ZonedTime: "12:34:56+05:45",
		Wall: wall, Instant: wall.Add(-time.Hour), Elapsed: "2 days", Doc: json.RawMessage("null"), BinDoc: json.RawMessage("{\"k\": 1}"),
		Identifier: id, Amount: "12345678901234567890.00100", Price: "12.34", Address: "2001:db8::1", Block: "192.0.2.0/24",
		Hardware: "00:11:22:33:44:55", LongHardware: "00:11:22:33:44:55:66:77", Shade: ToneDark, Quantity: 17, Span: "[2,5)",
		Flags: []bool{true, false}, SmallList: []int16{-2, 3}, MediumList: []int32{42}, BigList: []int64{9007199254740993},
		Reals: []float32{0.5}, Doubles: []float64{0.125}, Texts: []string{"NULL", "x,y", "", " ", "\\", "\"", "тест"},
		Varchars: []string{}, FixedList: []string{"xyz"}, Names: []string{"name"}, FoldedList: []string{"A", "B"},
		Identifiers: []string{id}, Amounts: []string{"1.20", "-5"},
	}
	got, err := q.StoreRequired(ctx, StoreRequiredParams(want))
	if err != nil {
		t.Fatal(err)
	}
	// Money is formatted according to the server's monetary locale.
	if err := tx.QueryRowContext(ctx, "SELECT (12.34::money)::text").Scan(&want.Price); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("required row\n got %#v\nwant %#v", got, want)
	}
	seen := 0
	for row, err := range q.StreamRequired(ctx) {
		if err != nil || !reflect.DeepEqual(row, want) {
			t.Fatal(row, err)
		}
		seen++
	}
	if seen != 1 {
		t.Fatal(seen)
	}

	if err := q.FillOptional(ctx); err != nil {
		t.Fatal(err)
	}
	empty, err := q.StoreOptional(ctx, StoreOptionalParams{})
	if err != nil || !reflect.DeepEqual(empty, OptionalSample{}) {
		t.Fatal(empty, err)
	}
	items, err := q.ListOptional(ctx)
	if err != nil || len(items) != 2 || !reflect.DeepEqual(items[1], empty) {
		t.Fatal(items, err)
	}
	// Check every nullable field, including JSON null, empty bytea and {}.
	actual, required := reflect.ValueOf(items[0]), reflect.ValueOf(want)
	pointer := os.Getenv("PGC_TEST_NULLABLE") == "pointer"
	for i := range required.NumField() {
		v := actual.Field(i)
		name := actual.Type().Field(i).Name
		switch {
		case v.Kind() == reflect.Slice:
		case pointer:
			if v.Kind() != reflect.Pointer || v.IsNil() {
				t.Fatalf("%s: expected a pointer, got %v", name, v)
			}
			v = v.Elem()
		default:
			if v.Kind() != reflect.Struct || !v.FieldByName("Valid").Bool() {
				t.Fatalf("%s: expected a valid value, got %v", name, v)
			}
			v = v.FieldByName("V")
		}
		if !reflect.DeepEqual(v.Interface(), required.Field(i).Interface()) {
			t.Errorf("%s: %v", name, v)
		}
	}
	again, err := q.StoreOptional(ctx, StoreOptionalParams(items[0]))
	if err != nil || !reflect.DeepEqual(again, items[0]) {
		t.Fatal(again, err)
	}
	if n, err := q.ClearOptional(ctx); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if _, err := q.NullElement(ctx); err == nil {
		t.Fatal("accepted NULL element")
	}
	// Generated text slice adapters reject an unquoted NULL while
	// preserving the identically spelled, quoted value.
	if _, err := tx.ExecContext(ctx, "SET LOCAL array_nulls=off"); err != nil {
		t.Fatal(err)
	}
	var labels stringArray
	if err := tx.QueryRowContext(ctx, "SELECT ARRAY['NULL']::text[]").Scan(&labels); err != nil || len(labels) != 1 || labels[0] != "NULL" {
		t.Fatal(labels, err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT ARRAY[NULL,'NULL']::text[]").Scan(&labels); err == nil || labels != nil {
		t.Fatal("accepted NULL in a string slice", labels, err)
	}
	if _, err := q.Matrix(ctx); err == nil {
		t.Fatal("accepted multiple dimensions")
	}
	if _, err := q.OffsetArray(ctx); err == nil {
		t.Fatal("accepted lower bound")
	}
}
