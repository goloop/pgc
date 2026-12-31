package pg

import (
	"context"
	"database/sql/driver"
	"errors"
	"strconv"
	"strings"

	"github.com/goloop/pgc/internal/pgtype"
	"github.com/goloop/pgc/internal/pgwire"
)

// Conn is one physical database connection. database/sql serializes its use.
type Conn struct {
	wire   *pgwire.Conn
	strict bool
	cache  statementCache
}

var (
	_ driver.Conn               = (*Conn)(nil)
	_ driver.ExecerContext      = (*Conn)(nil)
	_ driver.QueryerContext     = (*Conn)(nil)
	_ driver.ConnPrepareContext = (*Conn)(nil)
	_ driver.ConnBeginTx        = (*Conn)(nil)
	_ driver.Pinger             = (*Conn)(nil)
	_ driver.SessionResetter    = (*Conn)(nil)
	_ driver.Validator          = (*Conn)(nil)
	_ driver.NamedValueChecker  = (*Conn)(nil)
)

// Close releases the physical connection.
func (c *Conn) Close() error { return c.wire.Close() }

// IsValid reports whether a synchronized, idle session can return to the pool.
func (c *Conn) IsValid() bool { return c.wire.Ready() && c.wire.TxStatus() == 'I' }

// Reporting ErrBadConn for an active stream makes database/sql try to close
// a pinned connection while its caller still owns the rows.
func (c *Conn) checkReady() error {
	if c.wire.Busy() {
		return ErrConnBusy
	}
	if !c.wire.Ready() {
		return driver.ErrBadConn
	}
	return nil
}

// ResetSession validates the idle session without sending a query by
// default. With StrictReset it also discards all session state and plans.
func (c *Conn) ResetSession(ctx context.Context) error {
	if c.wire.Busy() {
		return ErrConnBusy
	}
	if !c.wire.Idle() {
		return driver.ErrBadConn
	}
	if !c.strict {
		return nil
	}
	tag, err := c.command(ctx, "DISCARD ALL")
	if err != nil || tag != "DISCARD ALL" || !c.IsValid() {
		_ = c.Close()
		// The borrower's statement has not been sent.
		return driver.ErrBadConn
	}
	return nil
}

// Ping performs a round trip on this connection.
func (c *Conn) Ping(ctx context.Context) error {
	_, err := c.command(ctx, "SELECT 1")
	return err
}

// CheckNamedValue applies driver.Valuer before any OID-dependent conversion.
// SQL placeholders are positional ($1, $2, ...).
func (c *Conn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		return errors.New("pg: use positional parameters")
	}
	if _, ok := nv.Value.(*copyRequest); ok {
		return nil
	}
	v, err := pgtype.Normalize(nv.Value)
	if err == nil {
		nv.Value = v
	}
	return err
}

// ExecContext executes SQL and reports the last command's affected row count.
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if query == copyOperation && len(args) == 1 {
		if req, ok := args[0].Value.(*copyRequest); ok {
			if err := c.checkReady(); err != nil {
				return nil, err
			}
			req.handled = true
			n, err := c.wire.Copy(ctx, req.statement, req.src, req.dst)
			return driver.RowsAffected(n), c.observe(nil, req.statement, err)
		}
	}
	return c.exec(ctx, query, args, false)
}

// QueryContext runs SQL and streams its result sets. Without arguments the
// query may be a script. Parameterized queries contain exactly one statement.
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.query(ctx, query, args, false)
}

func (c *Conn) start(ctx context.Context, query string, args []driver.NamedValue, prepared bool) (*pgwire.Stream, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if len(args) == 0 && !prepared && !c.cache.cacheQuery(query) {
		s, err := c.wire.Simple(ctx, query)
		if err != nil {
			return nil, c.observe(s, query, err)
		}
		return s, nil
	}
	return c.extended(ctx, query, args)
}

func (c *Conn) exec(ctx context.Context, query string, args []driver.NamedValue, prepared bool) (driver.Result, error) {
	s, err := c.start(ctx, query, args, prepared)
	if err != nil {
		return nil, err
	}
	if err := c.observe(s, query, s.Drain()); err != nil {
		return nil, err
	}
	return result(s.Tag())
}

func (c *Conn) query(ctx context.Context, query string, args []driver.NamedValue, prepared bool) (driver.Rows, error) {
	s, err := c.start(ctx, query, args, prepared)
	if err != nil {
		return nil, err
	}
	r := &Rows{stream: s, conn: c, query: query}
	// A command without result columns has already reached ReadyForQuery.
	r.finish(nil)
	return r, nil
}

func (c *Conn) command(ctx context.Context, query string) (string, error) {
	if err := c.checkReady(); err != nil {
		return "", err
	}
	// Connection management, including Ping, does not use a named plan.
	s, err := c.wire.Simple(ctx, query)
	if err != nil {
		return "", c.observe(s, query, err)
	}
	if err := c.observe(s, query, s.Drain()); err != nil {
		return "", err
	}
	return s.Tag(), nil
}

func result(tag string) (driver.Result, error) {
	verb, _, _ := strings.Cut(tag, " ")
	switch verb {
	case "INSERT", "UPDATE", "DELETE", "MERGE", "SELECT", "MOVE", "FETCH", "COPY":
		i := strings.LastIndexByte(tag, ' ')
		n, err := strconv.ParseInt(tag[i+1:], 10, 64)
		if err != nil || n < 0 {
			return nil, errors.New("pg: invalid command row count")
		}
		return driver.RowsAffected(n), nil
	default:
		return driver.RowsAffected(0), nil
	}
}
