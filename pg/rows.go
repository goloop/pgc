package pg

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"

	"github.com/goloop/pgc/internal/pgtype"
	"github.com/goloop/pgc/internal/pgwire"
)

// Rows streams one result set at a time. Close it when leaving a loop early.
type Rows struct {
	stream *pgwire.Stream
	conn   *Conn
	query  string
}

var (
	_ driver.RowsNextResultSet              = (*Rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*Rows)(nil)
	_ driver.RowsColumnTypeScanType         = (*Rows)(nil)
	_ driver.RowsColumnTypeLength           = (*Rows)(nil)
	_ driver.RowsColumnTypeNullable         = (*Rows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*Rows)(nil)
)

// Columns returns the names of the current result columns.
func (r *Rows) Columns() []string {
	cols := r.stream.Columns()
	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}
	return names
}

// Apply command tags once, when the exchange ends. A caller may keep the
// Rows handle open while issuing more commands on the same connection.
func (r *Rows) finish(err error) error {
	if r.conn != nil && r.stream.Done() {
		r.conn.observe(r.stream, r.query, err)
		r.conn = nil
		r.query = ""
	}
	return err
}

// Close drains unread results within a bounded budget, discarding the
// connection if the final server status cannot be established.
func (r *Rows) Close() error { return r.finish(r.stream.Close()) }

// Next decodes one row into dest, or returns io.EOF at a result boundary.
func (r *Rows) Next(dest []driver.Value) error {
	row, err := r.stream.Next()
	if err != nil {
		return r.finish(err)
	}
	if len(dest) != len(row) {
		return errors.New("pg: incorrect row destination width")
	}
	for i, col := range r.stream.Columns() {
		if r.stream.Binary(i) {
			dest[i], err = pgtype.DecodeBinary(col.TypeOID, row[i])
		} else {
			dest[i], err = pgtype.Decode(col.TypeOID, row[i])
		}
		if err != nil {
			return fmt.Errorf("pg: column %d (%s): %w", i+1, col.Name, err)
		}
	}
	return nil
}

// HasNextResultSet reports whether another result follows the current one.
func (r *Rows) HasNextResultSet() bool { return r.stream.HasNextResultSet() }

// NextResultSet moves to the next row-producing statement of a script.
func (r *Rows) NextResultSet() error {
	return r.finish(r.stream.NextResultSet())
}

// ColumnTypeDatabaseTypeName reports the built-in type or an empty string.
func (r *Rows) ColumnTypeDatabaseTypeName(i int) string {
	return pgtype.Name(r.stream.Columns()[i].TypeOID)
}

// ColumnTypeScanType returns the usual non-null source type for a column.
func (r *Rows) ColumnTypeScanType(i int) reflect.Type {
	return pgtype.ScanType(r.stream.Columns()[i].TypeOID)
}

// ColumnTypeLength reports the size of a variable-length column, if known.
func (r *Rows) ColumnTypeLength(i int) (int64, bool) {
	col := r.stream.Columns()[i]
	return pgtype.Length(col.TypeOID, col.TypeMod)
}

// ColumnTypeNullable reports unknown nullability because RowDescription
// carries no nullability information, even for an outer join.
func (r *Rows) ColumnTypeNullable(int) (bool, bool) { return false, false }

// ColumnTypePrecisionScale reports the precision and scale of a numeric column.
func (r *Rows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	col := r.stream.Columns()[i]
	return pgtype.PrecisionScale(col.TypeOID, col.TypeMod)
}
