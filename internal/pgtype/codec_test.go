package pgtype

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/netip"
	"reflect"
	"testing"
	"time"
)

func TestValues(t *testing.T) {
	for _, tc := range []struct {
		id   uint32
		p    string
		want any
	}{
		{boolean, "t", true}, {boolean, "f", false},
		{int2OID, "-32768", int64(-32768)}, {int4OID, "2147483647", int64(2147483647)},
		{int8OID, "9223372036854775807", int64(math.MaxInt64)}, {oid, "4294967295", int64(math.MaxUint32)},
		{float4, "1.25", 1.25}, {float8, "-Infinity", math.Inf(-1)},
		{numeric, "10000000000000000000.0010", "10000000000000000000.0010"},
		{790, "$123.00", "$123.00"}, {text, "", ""}, {bytea, "\\x", []byte{}},
		{bytea, "\\x00ff", []byte{0, 255}}, {bytea, "a\\000\\\\\\377", []byte{'a', 0, '\\', 255}},
		{jsonOID, "null", []byte("null")}, {jsonb, "{}", []byte("{}")},
		{timestamp, "infinity", "infinity"}, {date, "-infinity", "-infinity"},
		{timeOID, "15:00:00", "15:00:00"}, {timetz, "15:00:00-04", "15:00:00-04"},
		{1186, "1 day", "1 day"}, {1009, "{}", "{}"}, {3904, "[3,7)", "[3,7)"}, {999999, "label", "label"},
	} {
		got, err := Decode(tc.id, []byte(tc.p))
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%d %q = %#v, %v, want %#v", tc.id, tc.p, got, err, tc.want)
		}
		if null, err := Decode(tc.id, nil); null != nil || err != nil {
			t.Fatal(null, err)
		}
	}
	for _, tc := range []struct {
		id uint32
		p  string
	}{
		{boolean, "maybe"}, {oid, "-1"}, {oid, "4294967296"}, {int2OID, "32768"}, {int4OID, "2147483648"},
		{int8OID, "9223372036854775808"}, {float4, "1e80"}, {float8, "nanx"}, {bytea, "\\xz"}, {bytea, "\\400"},
		{timestamptz, "9999999-12-31 23:59:59-01"},
		{date, "0000-01-01"}, {date, "2022-02-29"}, {date, "2020-01-01 00:00:00"},
		{timestamp, "2020-03-02 11:12:13+01"}, {timestamptz, "2020-03-02 11:12:13"},
		{timestamptz, "2020-03-02 11:12:13+02:60"}, {timestamptz, "2020-03-02 11:12:13.1234567890+00"},
	} {
		if _, err := Decode(tc.id, []byte(tc.p)); err == nil {
			t.Errorf("accepted %d %q", tc.id, tc.p)
		}
	}
}

func TestTimeSemantics(t *testing.T) {
	for _, tc := range []struct {
		id   uint32
		text string
		want time.Time
	}{
		{date, "0001-02-29 BC", time.Date(0, 2, 29, 0, 0, 0, 0, time.UTC)},
		{date, "10000-01-02", time.Date(10000, 1, 2, 0, 0, 0, 0, time.UTC)},
		{timestamp, "2026-07-07 01:30:10.001", time.Date(2026, 7, 7, 1, 30, 10, 1000000, time.UTC)},
		{timestamptz, "2026-07-07 01:30:10.000001+05:45", time.Date(2026, 7, 6, 19, 45, 10, 1000, time.UTC)},
		{timestamptz, "1900-01-01 12:00:00-03:30:15", time.Date(1900, 1, 1, 15, 30, 15, 0, time.UTC)},
		{timestamptz, "2020-02-29 01:00:00+02", time.Date(2020, 2, 28, 23, 0, 0, 0, time.UTC)},
	} {
		got, err := Decode(tc.id, []byte(tc.text))
		if err != nil || got != tc.want {
			t.Errorf("%s = %v %v", tc.text, got, err)
		}
		p, err := Lookup(tc.id).Encode(tc.want)
		if err != nil {
			t.Fatal(err)
		}
		if back, err := Decode(tc.id, p); err != nil || back != tc.want {
			t.Errorf("%s = %v %v", p, back, err)
		}
	}
}

func TestTimeParameterPrecision(t *testing.T) {
	type stamp time.Time
	end := time.Date(2026, 10, 26, 23, 59, 59, 999999999, time.FixedZone("", 19800))
	bc := time.Date(0, 2, 29, 12, 0, 0, 123456789, time.UTC)
	for _, tc := range []struct {
		id    uint32
		value any
		want  string
	}{
		{timestamp, end, "2026-10-26 23:59:59.999999"},
		{timestamptz, sql.NullTime{Time: end, Valid: true}, "2026-10-26 18:29:59.999999+00:00:00"},
		{timeOID, stamp(end), "23:59:59.999999"},
		{timetz, &end, "23:59:59.999999+05:30:00"},
		{timestamp, time.Unix(0, -1).UTC(), "1969-12-31 23:59:59.999999"},
		{timestamptz, time.Unix(0, -1001).UTC(), "1969-12-31 23:59:59.999998+00:00:00"},
		{timestamp, bc, "0001-02-29 12:00:00.123456 BC"},
		{timestamptz, bc, "0001-02-29 12:00:00.123456+00:00:00 BC"},
		{timeOID, time.Unix(0, 999).UTC(), "00:00:00"},
		{timeOID, time.Unix(0, 1500).UTC(), "00:00:00.000001"},
		{1115, []time.Time{end, bc}, `{"2026-10-26 23:59:59.999999","0001-02-29 12:00:00.123456 BC"}`},
		{1185, []*time.Time{&end, nil}, `{"2026-10-26 18:29:59.999999+00:00:00",NULL}`},
		{1183, []stamp{stamp(end)}, `{"23:59:59.999999"}`},
		{1270, []sql.NullTime{{Time: end, Valid: true}}, `{"23:59:59.999999+05:30:00"}`},
		{date, end, "2026-10-26"},
		{text, end, "2026-10-26 23:59:59.999999999+05:30:00"},
		{timeOID, "23:59:59.999999999", "23:59:59.999999999"},
	} {
		p, err := Lookup(tc.id).EncodeParameter(tc.value)
		if err != nil || p.Binary || string(p.Data) != tc.want {
			t.Errorf("%s %T: got %q (binary %v, %v), want %q", Name(tc.id), tc.value, p.Data, p.Binary, err, tc.want)
		}
	}
}

type valuedSlice []string

func (v valuedSlice) Value() (driver.Value, error) { return "{adapter}", nil }

type valuedBytes []byte

func (v valuedBytes) Value() (driver.Value, error) { return []byte(v), nil }

type invalidValue int

func (invalidValue) Value() (driver.Value, error) { return []int{1}, nil }

type brokenValue struct{ err error }

func (v brokenValue) Value() (driver.Value, error) { return nil, v.err }

func TestParameters(t *testing.T) {
	type label string
	type count int32
	var nilValue *valuedSlice
	x := label("one")
	ptr := &x
	when := time.Date(2025, 3, 2, 1, 2, 3, 4000, time.FixedZone("", 5*3600))
	for _, tc := range []struct {
		id   uint32
		v    any
		want string
	}{
		{1009, valuedSlice{"ignored"}, "{adapter}"}, {1009, valuedSlice(nil), "{adapter}"},
		{1009, []label{"", "NULL", "a, b", "x\\y", "a\"b"}, "{\"\",\"NULL\",\"a, b\",\"x\\\\y\",\"a\\\"b\"}"},
		{1009, []*label{&x, nil}, "{\"one\",NULL}"}, {1007, []count{1, 2}, "{\"1\",\"2\"}"},
		{1007, []uint8{0, 255}, "{\"0\",\"255\"}"}, {1007, []byte{}, "{}"},
		{1007, valuedBytes("{1,2}"), "{1,2}"}, {bytea, valuedBytes{0, 255}, "\\x00ff"},
		{1007, []int32{}, "{}"}, {1001, [][]byte{{0, 255}, {}, nil}, "{\"\\\\x00ff\",\"\\\\x\",NULL}"},
		{1000, []bool{false, true}, "{\"false\",\"true\"}"}, {text, &ptr, "one"},
		{int8OID, count(-4), "-4"}, {oid, uint32(math.MaxUint32), "4294967295"},
		{float4, float32(0.1), "0.1"}, {float8, math.Inf(1), "Infinity"},
		{jsonb, json.RawMessage("null"), "null"}, {jsonOID, sql.Null[json.RawMessage]{V: json.RawMessage("{}"), Valid: true}, "{}"},
		{bytea, []byte{}, "\\x"}, {text, "", ""}, {uuid, [16]byte{}, "00000000000000000000000000000000"},
		{869, net.IPv4(1, 2, 3, 4), "1.2.3.4"}, {650, netip.MustParsePrefix("10.0.0.0/8"), "10.0.0.0/8"},
		{timestamp, when, "2025-03-02 01:02:03.000004"}, {date, when, "2025-03-02"},
		{timeOID, when, "01:02:03.000004"}, {timetz, when, "01:02:03.000004+05:00:00"},
	} {
		got, err := Lookup(tc.id).Encode(tc.v)
		if got == nil || err != nil || string(got) != tc.want {
			t.Errorf("%d %T => %q %v, want %q", tc.id, tc.v, got, err, tc.want)
		}
	}
	for _, v := range []any{nil, nilValue, &nilValue, sql.NullString{}, valuedBytes(nil), []int(nil), json.RawMessage(nil), []byte(nil)} {
		if p, err := Lookup(text).Encode(v); err != nil || p != nil {
			t.Errorf("NULL %T => %q %v", v, p, err)
		}
	}
	var cycle any
	cycle = &cycle
	for _, v := range []any{invalidValue(4), cycle, "x\x00y", []int{1}, map[string]bool{}} {
		if _, err := Lookup(text).Encode(v); err == nil {
			t.Errorf("accepted %T", v)
		}
	}
	want := errors.New("value error")
	if _, err := Lookup(1009).Encode([]brokenValue{{want}}); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if _, err := Lookup(1007).Encode([][]int{{1}}); err == nil {
		t.Fatal("accepted nested slice")
	}
}

func TestArrayBindFormats(t *testing.T) {
	p, err := Lookup(1009).EncodeParameter([]any{nil, "NULL", ""})
	if err != nil || !p.Binary || p.NullTokens || !bytes.Equal(p.Data, []byte{
		0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 25, 0, 0, 0, 3, 0, 0, 0, 1,
		255, 255, 255, 255, 0, 0, 0, 4, 'N', 'U', 'L', 'L', 0, 0, 0, 0,
	}) {
		t.Fatal(p, err)
	}
	for _, tc := range []struct {
		typ     Type
		value   any
		literal string
		nulls   bool
	}{
		{Lookup(1009), valuedBytes("{NULL}"), "{NULL}", false},
		{Lookup(1009), valuedSlice{"a"}, "{adapter}", false},
		{Lookup(1007), []any{nil, 2}, "{NULL,\"2\"}", true},
		{Type{OID: 65537, Element: text, Delimiter: ','}, []any{"NULL", nil}, "{\"NULL\",NULL}", true},
		{Type{OID: 65537, Element: text, Delimiter: ','}, []string{"NULL"}, "{\"NULL\"}", false},
	} {
		got, err := tc.typ.EncodeParameter(tc.value)
		if err != nil || got.Binary || got.NullTokens != tc.nulls || string(got.Data) != tc.literal {
			t.Fatal(got, err)
		}
	}
}

func TestColumnMetadata(t *testing.T) {
	if n, ok := Length(varchar, 19); !ok || n != 15 {
		t.Fatal(n, ok)
	}
	if n, ok := Length(text, -1); !ok || n != math.MaxInt64 {
		t.Fatal(n, ok)
	}
	if p, s, ok := PrecisionScale(numeric, (8<<16)+2046+4); !ok || p != 8 || s != -2 {
		t.Fatal(p, s, ok)
	}
	if Name(1009) != "TEXT[]" || Name(999999) != "" || ScanType(999999) != reflect.TypeFor[string]() {
		t.Fatal("unexpected metadata")
	}
}

func FuzzCodec(f *testing.F) {
	for _, seed := range []string{
		"", "t", "NaN", "-4", "Infinity", "\\x00ff", "\\377", "2024-02-29",
		"1970-01-01 00:00:00", "1969-12-31 23:59:59.999999999",
		"0001-02-29 12:00:00.123456789+00 BC", "2023-12-31 23:59:59.12345+04:30",
		"9999999-12-31 23:59:59-01", "{}", "null", "x\\,\"", "a\x00b",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, p []byte) {
		if len(p) > 65536 {
			t.Skip()
		}
		for _, id := range []uint32{boolean, int2OID, int4OID, int8OID, oid, float4, float8, numeric, bytea, date, timestamp, timestamptz, jsonOID, jsonb, text, 1009, 999999} {
			if Binary(id, true) {
				if value, err := DecodeBinary(id, p); err == nil {
					encoded, err := Lookup(id).Encode(value)
					if err != nil {
						t.Fatal(err)
					}
					other, err := Decode(id, encoded)
					if err != nil || !reflect.DeepEqual(other, value) {
						t.Fatalf("binary %d: %#v, text %#v, %v", id, value, other, err)
					}
				}
			}
			v, err := Decode(id, p)
			if err == nil && !driver.IsValue(v) {
				t.Fatalf("%d returned %T", id, v)
			}
			if err != nil {
				continue
			}
			switch v.(type) {
			case bool, int64, float64, time.Time:
				encoded, err := Lookup(id).Encode(v)
				if err != nil {
					t.Fatal(err)
				}
				back, err := Decode(id, encoded)
				// Fuzz input may carry finer fractions than the server stores.
				if stamp, ok := v.(time.Time); ok {
					v = stamp.Truncate(time.Microsecond)
				}
				if err != nil || !sameValue(v, back) {
					t.Fatalf("%d %q: %v encoded as %q, decoded to %v (%v)", id, p, v, encoded, back, err)
				}
			}
		}
		encoded, err := Lookup(bytea).Encode(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(bytea, encoded)
		if err != nil || p != nil && !bytes.Equal(p, got.([]byte)) || p == nil && got != nil {
			t.Fatal(err)
		}
		param, err := Lookup(1009).EncodeParameter([]any{nil, string(p)})
		if (err != nil) != bytes.Contains(p, []byte{0}) {
			t.Fatal(err)
		}
		if err == nil && (!param.Binary || len(param.Data) != 28+len(p) ||
			binary.BigEndian.Uint32(param.Data[20:]) != math.MaxUint32 ||
			binary.BigEndian.Uint32(param.Data[24:]) != uint32(len(p)) ||
			!bytes.Equal(param.Data[28:], p)) {
			t.Fatal("invalid binary string array")
		}
		_, err = Lookup(1009).Encode([]string{string(p)})
		if (err != nil) != bytes.Contains(p, []byte{0}) {
			t.Fatal(err)
		}
	})
}

// Compare floating point values by bits to catch loss of a signed zero.
func sameValue(a, b driver.Value) bool {
	if x, ok := a.(float64); ok {
		y, ok := b.(float64)
		return ok && (math.Float64bits(x) == math.Float64bits(y) || math.IsNaN(x) && math.IsNaN(y))
	}
	return a == b
}
