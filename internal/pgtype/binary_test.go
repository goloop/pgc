package pgtype

import (
	"encoding/binary"
	"math"
	"reflect"
	"testing"
)

func TestBinaryMatchesText(t *testing.T) {
	for _, tc := range []struct {
		id         uint32
		wire, text string
	}{
		{boolean, "\x00", "f"}, {boolean, "\x01", "t"},
		{int2OID, "\x80\x00", "-32768"}, {int2OID, "\x7f\xff", "32767"},
		{int4OID, "\x80\x00\x00\x00", "-2147483648"}, {int4OID, "\x7f\xff\xff\xff", "2147483647"},
		{int8OID, "\x80\x00\x00\x00\x00\x00\x00\x00", "-9223372036854775808"},
		{int8OID, "\x7f\xff\xff\xff\xff\xff\xff\xff", "9223372036854775807"},
		{oid, "\xff\xff\xff\xff", "4294967295"},
		{bytea, "", "\\x"}, {bytea, "\x00\xff", "\\x00ff"},
	} {
		a, err := DecodeBinary(tc.id, []byte(tc.wire))
		b, textErr := Decode(tc.id, []byte(tc.text))
		if !Binary(tc.id, true) || err != nil || textErr != nil || !reflect.DeepEqual(a, b) {
			t.Errorf("%d: %#v vs %#v (%v %v)", tc.id, a, b, err, textErr)
		}
		if v, err := DecodeBinary(tc.id, nil); v != nil || err != nil {
			t.Fatal(v, err)
		}
	}
	for _, id := range []uint32{float4, float8, numeric, text, timeOID, timetz, uuid, jsonb, 1007, 999999} {
		if Binary(id, true) {
			t.Fatalf("unexpected binary format for %d", id)
		}
	}
	for _, id := range []uint32{boolean, int2OID, int4OID, int8OID, oid, date, timestamp, timestamptz, jsonb} {
		if _, err := DecodeBinary(id, []byte{2}); err == nil {
			t.Errorf("invalid binary %d", id)
		}
	}
}

func TestBinaryCalendar(t *testing.T) {
	if Binary(timestamp, false) || Binary(timestamptz, false) {
		t.Fatal("unconfirmed timestamp format")
	}
	for _, tc := range []struct {
		id   uint32
		n    int64
		text string
	}{
		{date, math.MinInt32, "-infinity"},
		{date, math.MaxInt32, "infinity"},
		{date, -2451545, "4714-11-24 BC"},
		{date, -1, "1999-12-31"},
		{date, 0, "2000-01-01"},
		{date, 2145031948, "5874897-12-31"},
		{date, -2451546, ""},
		{date, 2145031949, ""},
		{timestamp, math.MinInt64, "-infinity"},
		{timestamp, math.MaxInt64, "infinity"},
		{timestamp, -211813488000000000, "4714-11-24 00:00:00 BC"},
		{timestamp, -946684800000001, "1969-12-31 23:59:59.999999"},
		{timestamp, -1, "1999-12-31 23:59:59.999999"},
		{timestamp, 0, "2000-01-01 00:00:00"},
		{timestamp, 9223371331199999999, "294276-12-31 23:59:59.999999"},
		{timestamp, -211813488000000001, ""},
		{timestamp, 9223371331200000000, ""},
		{timestamptz, math.MinInt64, "-infinity"},
		{timestamptz, math.MaxInt64, "infinity"},
		{timestamptz, -211813488000000000, "4714-11-23 12:00:00-12 BC"},
		{timestamptz, -1, "2000-01-01 05:44:59.999999+05:45"},
		{timestamptz, 1, "1999-12-31 16:00:00.000001-08"},
		{timestamptz, 9223371331199999999, "294277-01-01 13:59:59.999999+14"},
	} {
		wire := binary.BigEndian.AppendUint64(nil, uint64(tc.n))
		if tc.id == date {
			wire = wire[4:]
		}
		if !Binary(tc.id, true) {
			t.Fatalf("text only: %d", tc.id)
		}
		if v, err := DecodeBinary(tc.id, nil); v != nil || err != nil {
			t.Fatal(v, err)
		}
		got, err := DecodeBinary(tc.id, wire)
		if tc.text == "" {
			if err == nil {
				t.Fatal("accepted invalid date or timestamp", tc.n)
			}
			continue
		}
		want, textErr := Decode(tc.id, []byte(tc.text))
		if err != nil || textErr != nil || got != want {
			t.Errorf("type %d value %d: %v (%v), text %v (%v)", tc.id, tc.n, got, err, want, textErr)
		}
	}
}

func BenchmarkInt8Text(b *testing.B) {
	for b.Loop() {
		if _, err := Decode(int8OID, []byte("9223372036854775807")); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInt8Binary(b *testing.B) {
	for b.Loop() {
		if _, err := DecodeBinary(int8OID, []byte{127, 255, 255, 255, 255, 255, 255, 255}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkArrayParameter(b *testing.B) {
	t := Lookup(1009)
	values := []string{"first", "a,b", "NULL", "quote\"", ""}
	for b.Loop() {
		if _, err := t.Encode(values); err != nil {
			b.Fatal(err)
		}
	}
}
