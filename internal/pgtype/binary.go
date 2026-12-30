package pgtype

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
)

// Binary reports whether the binary receive format has the same Scan
// contract as text for every value of this type, including empty bytea.
func Binary(id uint32) bool {
	switch id {
	case boolean, int2OID, int4OID, int8OID, oid, bytea:
		return true
	}
	return false
}

// DecodeBinary decodes only explicitly negotiated binary fields.
func DecodeBinary(id uint32, b []byte) (driver.Value, error) {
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
	}
	return nil, fmt.Errorf("pgtype: invalid binary field for type %d", id)
}
