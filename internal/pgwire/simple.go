package pgwire

import "context"

// The compiler collects text rows and the migration runner discards
// them. Both retain the original handling of COPY in SQL scripts.
type rowMode byte

const (
	streamRows rowMode = iota
	collectRows
	discardRows
)

// Simple starts one argument-free query, possibly a script. It returns at
// the first RowDescription, or after ReadyForQuery for a command-only script.
func (c *Conn) Simple(ctx context.Context, sql string) (*Stream, error) {
	return c.simple(ctx, sql, streamRows)
}

func (c *Conn) simple(ctx context.Context, sql string, mode rowMode) (*Stream, error) {
	if err := checkSQL(sql); err != nil {
		return nil, err
	}
	x, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	q := writeBuf(c.out[:0])
	q.cstring(sql)
	x.executing = true
	if err := c.sendFlush('Q', q); err != nil {
		return nil, x.fail(err)
	}
	return (&Stream{x: x, mode: mode}).open()
}
