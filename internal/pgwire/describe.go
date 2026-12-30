package pgwire

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Column describes one result column of a statement, as reported by the
// backend's RowDescription. TableOID and Attnum are non-zero only when the
// column comes directly from a table; expressions have no origin and get
// zeros.
type Column struct {
	Name     string `json:"name"`              // Result column label.
	TypeOID  uint32 `json:"type"`              // PostgreSQL type identifier.
	TableOID uint32 `json:"table,omitempty"`   // Source relation, when available.
	Attnum   int16  `json:"attnum,omitempty"`  // Attribute number within the relation.
	TypeMod  int32  `json:"typemod,omitempty"` // Type-specific modifier, or -1 when unspecified.
}

// Statement is what the server knows about a parsed (never executed) query:
// the type of every $N parameter and the shape of the result set. Columns is
// nil for statements that return no rows.
type Statement struct {
	ParamOIDs []uint32 // Inferred types in parameter order.
	Columns   []Column // Result fields in scan order.
}

// Describe asks the backend to parse and describe query without executing
// it: Parse/Describe/Sync on the unnamed prepared statement. The server does
// all type inference; a query that would not run comes back as *ServerError
// with the exact position of the problem.
func (c *Conn) Describe(query string) (*Statement, error) {
	return c.DescribeContext(context.Background(), query)
}

func checkSQL(query string) error {
	if strings.IndexByte(query, 0) >= 0 || len(query) > math.MaxInt32-8 {
		return errors.New("pgwire: SQL contains NUL or exceeds the message limit")
	}
	return nil
}

// DescribeContext parses the unnamed statement. A later Bind must use the
// same connection, with no intervening Parse or simple Query.
func (c *Conn) DescribeContext(ctx context.Context, query string) (*Statement, error) {
	var plan Plan
	if err := c.Prepare(ctx, &plan, query); err != nil {
		return nil, err
	}
	return plan.Statement, nil
}

// Prepare parses and describes one statement without executing it. A
// nonempty name survives Sync until explicitly closed or discarded.
func (c *Conn) Prepare(ctx context.Context, plan *Plan, query string) error {
	name := plan.Name
	parse, err := parseMessage(name, query)
	if err != nil {
		return err
	}
	x, err := c.begin(ctx)
	if err != nil {
		return err
	}
	if err := c.send('P', parse); err != nil {
		return x.fail(err)
	}
	if err := c.send('D', target('S', name)); err != nil {
		return x.fail(err)
	}
	if err := c.sendFlush('S', nil); err != nil {
		return x.fail(err)
	}

	var st Statement
	var params, rows bool
	for {
		typ, body, err := x.read()
		if err != nil {
			return err
		}
		switch typ {
		case '1':
			if plan.Parsed || len(body) != 0 {
				return x.fail(errors.New("pgwire: unexpected ParseComplete"))
			}
			plan.Parsed = true
		case 't':
			if params {
				return x.fail(errors.New("pgwire: a second ParameterDescription for one statement"))
			}
			if !plan.Parsed || rows {
				return x.fail(errors.New("pgwire: unexpected ParameterDescription"))
			}
			st.ParamOIDs, err = parameterDescription(body)
			if err != nil {
				return x.fail(err)
			}
			params = true
		case 'T', 'n':
			if rows {
				return x.fail(errors.New("pgwire: a second RowDescription for one statement"))
			}
			if !plan.Parsed || typ == 'n' && len(body) != 0 {
				return x.fail(errors.New("pgwire: invalid result description"))
			}
			if typ == 'T' {
				st.Columns, err = rowDescription(body)
				if err != nil {
					return x.fail(err)
				}
			}
			rows = true
		case 'Z':
			if !plan.Parsed || !params || !rows {
				return x.fail(errors.New("pgwire: incomplete description"))
			}
			if err := x.ready(body); err != nil {
				return err
			}
			plan.Statement = &st
			return nil
		default:
			return x.fail(fmt.Errorf("pgwire: unexpected message %q in a describe response", typ))
		}
	}
}

func parameterDescription(body []byte) ([]uint32, error) {
	r := readBuf{b: body}
	n := int(uint16(r.int16()))
	if r.err != nil || len(r.b) != 4*n {
		return nil, errors.New("pgwire: malformed ParameterDescription")
	}
	var oids []uint32
	if n != 0 {
		oids = make([]uint32, n)
		for i := range oids {
			oids[i] = uint32(r.int32())
		}
	}
	return oids, nil
}

func rowDescription(body []byte) ([]Column, error) {
	r := readBuf{b: body}
	n := int(r.int16())
	if n < 0 || len(r.b) < n*19 {
		return nil, errors.New("pgwire: malformed RowDescription")
	}
	columns := make([]Column, n)
	for i := range columns {
		col := &columns[i]
		col.Name = r.cstring()
		col.TableOID = uint32(r.int32())
		col.Attnum = r.int16()
		col.TypeOID = uint32(r.int32())
		_ = r.int16() // type length
		col.TypeMod = r.int32()
		if r.int16() != 0 {
			return nil, errors.New("pgwire: expected text result format")
		}
	}
	return columns, r.end()
}
