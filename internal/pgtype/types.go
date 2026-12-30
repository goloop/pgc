// Package pgtype converts PostgreSQL values for database/sql. It sends
// text and selected binary parameter and result formats.
// The wire layer supplies type identifiers and preserves SQL NULL.
package pgtype

import (
	"math"
	"reflect"
	"time"
)

const (
	boolean     = 16
	bytea       = 17
	int8OID     = 20
	int2OID     = 21
	int4OID     = 23
	text        = 25
	oid         = 26
	jsonOID     = 114
	float4      = 700
	float8      = 701
	bpchar      = 1042
	varchar     = 1043
	date        = 1082
	timeOID     = 1083
	timestamp   = 1114
	timestamptz = 1184
	timetz      = 1266
	numeric     = 1700
	uuid        = 2950
	jsonb       = 3802
)

// Type describes a parameter. Element is zero for a scalar.
type Type struct {
	OID       uint32 // Scalar or array type identifier.
	Element   uint32 // Element type of an array.
	Delimiter byte   // Array element separator.
}

var names = map[uint32]string{}
var elements = map[uint32]uint32{}

func init() {
	// Built-in identifiers are stable across databases. User-defined types
	// have database-local identifiers, so never add them to these tables.
	for _, t := range []struct {
		id, array uint32
		name      string
	}{
		{boolean, 1000, "BOOL"}, {bytea, 1001, "BYTEA"}, {18, 1002, "CHAR"}, {19, 1003, "NAME"},
		{int8OID, 1016, "INT8"}, {int2OID, 1005, "INT2"}, {int4OID, 1007, "INT4"},
		{text, 1009, "TEXT"}, {oid, 1028, "OID"}, {jsonOID, 199, "JSON"}, {142, 143, "XML"},
		{650, 651, "CIDR"}, {float4, 1021, "FLOAT4"}, {float8, 1022, "FLOAT8"},
		{774, 775, "MACADDR8"}, {790, 791, "MONEY"}, {829, 1040, "MACADDR"}, {869, 1041, "INET"},
		{bpchar, 1014, "BPCHAR"}, {varchar, 1015, "VARCHAR"},
		{date, 1182, "DATE"}, {timeOID, 1183, "TIME"}, {timestamp, 1115, "TIMESTAMP"},
		{timestamptz, 1185, "TIMESTAMPTZ"}, {1186, 1187, "INTERVAL"}, {timetz, 1270, "TIMETZ"},
		{1560, 1561, "BIT"}, {1562, 1563, "VARBIT"}, {numeric, 1231, "NUMERIC"},
		{uuid, 2951, "UUID"}, {3614, 3643, "TSVECTOR"}, {3615, 3645, "TSQUERY"},
		{jsonb, 3807, "JSONB"}, {3904, 3905, "INT4RANGE"}, {3906, 3907, "NUMRANGE"},
		{3908, 3909, "TSRANGE"}, {3910, 3911, "TSTZRANGE"}, {3912, 3913, "DATERANGE"},
		{3926, 3927, "INT8RANGE"},
	} {
		names[t.id] = t.name
		names[t.array] = t.name + "[]"
		elements[t.array] = t.id
	}
}

// Lookup describes a built-in identifier. Unknown types default to text.
func Lookup(id uint32) Type {
	return Type{OID: id, Element: elements[id], Delimiter: ','}
}

// Name returns an uppercase database type name, or "" for an unknown OID.
func Name(id uint32) string { return names[id] }

// ScanType returns the ordinary non-null Go type for a result column.
func ScanType(id uint32) reflect.Type {
	switch id {
	case boolean:
		return reflect.TypeFor[bool]()
	case int2OID, int4OID, int8OID, oid:
		return reflect.TypeFor[int64]()
	case float4, float8:
		return reflect.TypeFor[float64]()
	case bytea, jsonOID, jsonb:
		return reflect.TypeFor[[]byte]()
	case date, timestamp, timestamptz:
		return reflect.TypeFor[time.Time]()
	default:
		return reflect.TypeFor[string]()
	}
}

// Length reports the declared limit, or math.MaxInt64 for unbounded text
// and bytes. Character lengths are counts of characters, not bytes.
func Length(id uint32, mod int32) (int64, bool) {
	switch id {
	case bpchar, varchar:
		if mod >= 4 {
			return int64(mod) - 4, true
		}
		return math.MaxInt64, true
	case text, bytea:
		return math.MaxInt64, true
	case 1560, 1562:
		if mod >= 0 {
			return int64(mod), true
		}
		return math.MaxInt64, true
	}
	return 0, false
}

// PrecisionScale extracts the precision and signed 11-bit scale of numeric.
func PrecisionScale(id uint32, mod int32) (int64, int64, bool) {
	if id != numeric {
		return 0, 0, false
	}
	if mod < 4 {
		return math.MaxInt64, math.MaxInt64, true
	}
	m := int64(mod) - 4
	return m >> 16, (m&2047 ^ 1024) - 1024, true
}
