package pgtype

import (
	"bytes"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// Decode converts one nullable text field. The bytes of a JSON document
// belong to this row. No later row can overwrite them.
func Decode(id uint32, p []byte) (driver.Value, error) {
	if p == nil {
		return nil, nil
	}
	switch id {
	case boolean:
		switch string(p) {
		case "t", "true":
			return true, nil
		case "f", "false":
			return false, nil
		}
		return nil, errors.New("invalid boolean")
	case int2OID, int4OID, int8OID:
		bits := 64
		if id == int2OID {
			bits = 16
		} else if id == int4OID {
			bits = 32
		}
		return strconv.ParseInt(string(p), 10, bits)
	case oid:
		n, err := strconv.ParseUint(string(p), 10, 32)
		return int64(n), err
	case float4, float8:
		bits := 64
		if id == float4 {
			bits = 32
		}
		return strconv.ParseFloat(string(p), bits)
	case bytea:
		return decodeBytes(p)
	case jsonOID, jsonb:
		return p, nil
	case date, timestamp, timestamptz:
		if id != date {
			if t, ok := quickTime(id, p); ok {
				return t, nil
			}
		}
		switch string(p) {
		case "infinity", "-infinity":
			return string(p), nil
		}
		return parseTime(id, string(p))
	default:
		// This includes exact decimals, money, enums, arrays and ranges.
		return string(p), nil
	}
}

// PostgreSQL can change bytea_output between rows of a script. Recognize
// both formats directly, without relying on an earlier session setting.
func decodeBytes(p []byte) ([]byte, error) {
	if bytes.HasPrefix(p, []byte("\\x")) {
		b := make([]byte, hex.DecodedLen(len(p)-2))
		if _, err := hex.Decode(b, p[2:]); err != nil {
			return nil, fmt.Errorf("invalid hex bytea: %w", err)
		}
		return b, nil
	}
	b := make([]byte, 0, len(p))
	for len(p) > 0 {
		switch {
		case p[0] != '\\':
			b = append(b, p[0])
			p = p[1:]
		case len(p) >= 2 && p[1] == '\\':
			b = append(b, '\\')
			p = p[2:]
		case len(p) >= 4 && p[1] >= '0' && p[1] <= '3' && p[2] >= '0' && p[2] <= '7' && p[3] >= '0' && p[3] <= '7':
			b = append(b, (p[1]-'0')<<6|(p[2]-'0')<<3|(p[3]-'0'))
			p = p[4:]
		default:
			return nil, errors.New("invalid bytea escape")
		}
	}
	return b, nil
}
