package pgtype

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"time"
)

// Bytes returned by a Valuer are already a scalar representation, even
// when the original Go value was a slice and the target is an array.
type valuerBytes []byte

// Normalize applies driver.Valuer before inspecting slices or underlying
// scalar types. It follows pointers, including pointers to interfaces, and
// uses the standard nil-pointer rule for a Valuer with a value receiver.
func Normalize(value any) (any, error) {
	for range 64 {
		if value == nil {
			return nil, nil
		}
		v := reflect.ValueOf(value)
		if valuer, ok := value.(driver.Valuer); ok {
			if v.Kind() == reflect.Pointer && v.IsNil() && v.Type().Elem().Implements(reflect.TypeFor[driver.Valuer]()) {
				return nil, nil
			}
			out, err := valuer.Value()
			if err != nil {
				return nil, err
			}
			if !driver.IsValue(out) {
				return nil, fmt.Errorf("pgtype: Value returned unsupported %T", out)
			}
			if b, ok := out.([]byte); ok {
				if b == nil {
					return nil, nil
				}
				return valuerBytes(b), nil
			}
			return out, nil
		}
		if v.Kind() != reflect.Pointer {
			if v.Kind() == reflect.Slice && v.IsNil() {
				return nil, nil
			}
			return value, nil
		}
		if v.IsNil() {
			return nil, nil
		}
		value = v.Elem().Interface()
	}
	return nil, errors.New("pgtype: excessive parameter indirection")
}

// NeedsType reports whether a parameter needs the base or element type of a
// database-local OID to distinguish an array, raw bytea or a time domain.
// The caller passes a normalized value.
func NeedsType(id uint32, value any) bool {
	if value == nil || names[id] != "" {
		return false
	}
	switch reflect.TypeOf(value).Kind() {
	case reflect.Slice, reflect.Array, reflect.Struct:
		return true
	}
	return false
}

// ArrayValues captures elements that might call a Valuer during Bind.
// A replacement plan can require a different array encoding. Reuse the
// converted values without calling user code a second time. Ordinary
// slices of primitive values need no copy.
func ArrayValues(value any) ([]any, error) {
	v := reflect.ValueOf(value)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, nil
	}
	e := v.Type().Elem()
	if e.Kind() != reflect.Interface && e.Kind() != reflect.Pointer && !e.Implements(reflect.TypeFor[driver.Valuer]()) {
		return nil, nil
	}
	items := make([]any, v.Len())
	for i := range items {
		item, err := Normalize(v.Index(i).Interface())
		if err != nil {
			return nil, fmt.Errorf("pgtype: element %d: %w", i+1, err)
		}
		if b, ok := item.(valuerBytes); ok {
			item = valuerBytes(bytes.Clone(b))
		}
		items[i] = item
	}
	return items, nil
}

// Parameter is the encoded input to a Bind. NullTokens means that the
// driver emitted unquoted NULL elements in a text array. Such elements
// need array_nulls=on. Explicit array literals belong to their caller.
type Parameter struct {
	Data       []byte // Nil denotes SQL NULL.
	Binary     bool   // Data uses the type's binary format.
	NullTokens bool   // Text format contains driver-supplied NULL elements.
}

// Encode returns a text-format Bind value, or nil for SQL NULL.
func (t Type) Encode(value any) ([]byte, error) {
	p, err := t.encode(value, false)
	return p.Data, err
}

// EncodeParameter selects binary input only for arrays whose element
// bytes match their text encoding, making NULL independent of array_nulls.
func (t Type) EncodeParameter(value any) (Parameter, error) {
	return t.encode(value, true)
}

func (t Type) encode(value any, allowBinary bool) (Parameter, error) {
	v, err := Normalize(value)
	if err != nil || v == nil {
		return Parameter{}, err
	}
	rv := reflect.ValueOf(v)
	if t.Element != 0 && (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) {
		if _, encoded := v.(valuerBytes); !encoded {
			// An array of domains has its own element OID, even if
			// catalog resolution found a text base type for encoding.
			switch elements[t.OID] {
			case text, varchar, bpchar:
				if allowBinary {
					return t.binaryStrings(rv)
				}
			}
			return t.array(rv)
		}
	}
	data, err := scalar(t.OID, v)
	return Parameter{Data: data}, err
}

func scalar(id uint32, value any) ([]byte, error) {
	switch v := value.(type) {
	case time.Time:
		return formatTime(id, v), nil
	case net.IP:
		return []byte(v.String()), nil
	case net.IPNet:
		return []byte(v.String()), nil
	case net.HardwareAddr:
		return []byte(v.String()), nil
	case netip.Addr:
		return []byte(v.String()), nil
	case netip.Prefix:
		return []byte(v.String()), nil
	case [16]byte:
		if id == uuid {
			return hex.AppendEncode(nil, v[:]), nil
		}
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Bool:
		return strconv.AppendBool(nil, v.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.AppendInt(nil, v.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.AppendUint(nil, v.Uint(), 10), nil
	case reflect.Float32, reflect.Float64:
		n := v.Float()
		if math.IsInf(n, 1) {
			return []byte("Infinity"), nil
		}
		if math.IsInf(n, -1) {
			return []byte("-Infinity"), nil
		}
		return strconv.AppendFloat(nil, n, 'g', -1, v.Type().Bits()), nil
	case reflect.String:
		return checkedText([]byte(v.String()))
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			p := v.Bytes()
			if p == nil {
				return nil, nil
			}
			if id == bytea {
				return hex.AppendEncode([]byte("\\x"), p), nil
			}
			return checkedText(p)
		}
	case reflect.Struct:
		if v.CanConvert(reflect.TypeFor[time.Time]()) {
			return formatTime(id, v.Convert(reflect.TypeFor[time.Time]()).Interface().(time.Time)), nil
		}
	}
	return nil, fmt.Errorf("pgtype: unsupported %T for type %d", value, id)
}

func checkedText(p []byte) ([]byte, error) {
	if bytes.IndexByte(p, 0) >= 0 {
		return nil, errors.New("pgtype: text parameter contains NUL")
	}
	return p, nil
}

func (t Type) element(v reflect.Value) ([]byte, error) {
	item, err := Normalize(v.Interface())
	if err != nil || item == nil {
		return nil, err
	}
	return scalar(t.Element, item)
}

// The array parser consumes a second level of quoting, independent of SQL
// syntax. Always quote present elements so "NULL" and whitespace survive.
func (t Type) array(v reflect.Value) (Parameter, error) {
	var nulls bool
	out := []byte{'{'}
	for i := 0; i < v.Len(); i++ {
		if i > 0 {
			out = append(out, t.Delimiter)
		}
		p, err := t.element(v.Index(i))
		if err != nil {
			return Parameter{}, fmt.Errorf("pgtype: element %d: %w", i, err)
		}
		if p == nil {
			out = append(out, "NULL"...)
			nulls = true
			continue
		}
		out = append(out, '"')
		for _, b := range p {
			if b == '"' || b == '\\' {
				out = append(out, '\\')
			}
			out = append(out, b)
		}
		out = append(out, '"')
	}
	return Parameter{Data: append(out, '}'), NullTokens: nulls}, nil
}

// A one-dimensional binary array carries dimensions, a NULL flag, the
// element type and one length per value. A length of -1 is SQL NULL.
func (t Type) binaryStrings(v reflect.Value) (Parameter, error) {
	if v.Len() > (math.MaxInt32-20)/4 {
		return Parameter{}, errors.New("pgtype: array too large")
	}
	out := make([]byte, 20)
	binary.BigEndian.PutUint32(out, 1)
	binary.BigEndian.PutUint32(out[8:], t.Element)
	binary.BigEndian.PutUint32(out[12:], uint32(v.Len()))
	binary.BigEndian.PutUint32(out[16:], 1)
	for i := 0; i < v.Len(); i++ {
		p, err := t.element(v.Index(i))
		if err != nil {
			return Parameter{}, fmt.Errorf("pgtype: element %d: %w", i, err)
		}
		if len(p) > math.MaxInt32-4-len(out) {
			return Parameter{}, errors.New("pgtype: array too large")
		}
		if p == nil {
			binary.BigEndian.PutUint32(out[4:], 1)
			out = binary.BigEndian.AppendUint32(out, math.MaxUint32)
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(p)))
		out = append(out, p...)
	}
	return Parameter{Data: out, Binary: true}, nil
}
