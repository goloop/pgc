package pgwire

import (
	"context"
	"fmt"
	"io"
)

// maxResult bounds the retained text and row storage of catalog queries.
const maxResult = 64 << 20

// Value is one text-format field of a query result. Valid is false for NULL.
type Value struct {
	S     string // Field text when present.
	Valid bool   // False for SQL NULL.
}

// Query collects a small catalog or migration result, draining excess rows
// before returning a size error. Applications use a Stream instead.
func (c *Conn) Query(sql string) ([][]Value, error) {
	s, err := c.simple(context.Background(), sql, collectRows)
	if err != nil {
		return nil, err
	}
	var rows [][]Value
	var held int
	for {
		row, err := s.Next()
		if err == io.EOF {
			if !s.HasNextResultSet() {
				return rows, nil
			}
			if err := s.NextResultSet(); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		values, size := textRow(row)
		held += size
		if held > maxResult {
			if err := s.Drain(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("pgwire: the result is larger than %d MiB; pgc reads results only for its own small lookups", maxResult>>20)
		}
		rows = append(rows, values)
	}
}

// Exec runs a statement or migration script and discards the rows.
func (c *Conn) Exec(sql string) error {
	s, err := c.simple(context.Background(), sql, discardRows)
	if err != nil {
		return err
	}
	return s.Drain()
}

func parseDataRow(payload []byte) ([]Value, int, error) {
	fields, err := dataRow(payload, nil)
	if err != nil {
		return nil, 0, err
	}
	values, size := textRow(fields)
	return values, size, nil
}

func textRow(fields [][]byte) ([]Value, int) {
	row := make([]Value, len(fields))
	size := 24 * (len(fields) + 1)
	for i, p := range fields {
		row[i] = Value{S: string(p), Valid: p != nil}
		size += len(p)
	}
	return row, size
}
