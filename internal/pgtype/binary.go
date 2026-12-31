package pgtype

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

// Binary reports whether the binary receive format has the same Scan
// contract as text. Use timestamp microseconds only when the server
// confirms that representation in ParameterStatus.
func Binary(id uint32, integerDatetimes bool) bool {
	switch id {
	case boolean, int2OID, int4OID, int8OID, oid, bytea, date:
		return true
	case timestamp, timestamptz:
		return integerDatetimes
	}
	return false
}

// DecodeBinary decodes only explicitly negotiated binary fields.
func DecodeBinary(id uint32, b []byte) (driver.Value, error) {
	// PostgreSQL counts dates in days and timestamps in microseconds
	// from 2000-01-01. The integer extremes represent infinities.
	const epoch = 946684800
	if b == nil {
		return nil, nil
	}
	switch {
	case id == boolean && len(b) == 1 && b[0] <= 1:
		return b[0] == 1, nil
	case id == int2OID && len(b) == 2:
		return int64(int16(binary.BigEndian.Uint16(b))), nil
	case id == int4OID && len(b) == 4:
		return int64(int32(binary.BigEndian.Uint32(b))), nil
	case id == int8OID && len(b) == 8:
		return int64(binary.BigEndian.Uint64(b)), nil
	case id == oid && len(b) == 4:
		return int64(binary.BigEndian.Uint32(b)), nil
	case id == bytea:
		return b, nil
	case id == date && len(b) == 4:
		days := int32(binary.BigEndian.Uint32(b))
		switch days {
		case math.MinInt32:
			return "-infinity", nil
		case math.MaxInt32:
			return "infinity", nil
		}
		if days >= -2451545 && days < 2145031949 {
			return time.Unix(epoch+int64(days)*86400, 0).UTC(), nil
		}
	case (id == timestamp || id == timestamptz) && len(b) == 8:
		us := int64(binary.BigEndian.Uint64(b))
		switch us {
		case math.MinInt64:
			return "-infinity", nil
		case math.MaxInt64:
			return "infinity", nil
		}
		if us >= -211813488000000000 && us < 9223371331200000000 {
			// Split before shifting epochs or scaling to nanoseconds.
			// Whole-range timestamps overflow either operation in int64.
			return time.Unix(epoch+us/1e6, us%1e6*1000).UTC(), nil
		}
	}
	return nil, fmt.Errorf("pgtype: invalid binary field for type %d", id)
}
