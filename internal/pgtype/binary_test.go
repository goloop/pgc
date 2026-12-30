package pgtype

import (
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
		if !Binary(tc.id) || err != nil || textErr != nil || !reflect.DeepEqual(a, b) {
			t.Errorf("%d: %#v vs %#v (%v %v)", tc.id, a, b, err, textErr)
		}
		if v, err := DecodeBinary(tc.id, nil); v != nil || err != nil {
			t.Fatal(v, err)
		}
	}
	for _, id := range []uint32{float4, float8, numeric, text, date, timestamp, timestamptz, uuid, jsonb, 1007, 999999} {
		if Binary(id) {
			t.Fatalf("unexpected binary format for %d", id)
		}
	}
	for _, id := range []uint32{boolean, int2OID, int4OID, int8OID, oid, jsonb} {
		if _, err := DecodeBinary(id, []byte{2}); err == nil {
			t.Errorf("invalid binary %d", id)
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
