package pg

import (
	"context"
	"database/sql/driver"
	"errors"
)

// Stmt is a checked statement. It keeps SQL and arity, so an eviction or
// a strict session reset cannot leave it holding a stale server handle.
type Stmt struct {
	conn   *Conn
	query  string
	count  int
	closed bool
}

var (
	_ driver.Stmt             = (*Stmt)(nil)
	_ driver.StmtExecContext  = (*Stmt)(nil)
	_ driver.StmtQueryContext = (*Stmt)(nil)
)

// Prepare checks a single statement without executing it.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext asks the server to check SQL and infer the parameter count.
func (c *Conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	plan, err := c.describe(ctx, query)
	if err != nil {
		return nil, err
	}
	return &Stmt{conn: c, query: query, count: len(plan.Statement.ParamOIDs)}, nil
}

// NumInput returns the number of positional parameters.
func (s *Stmt) NumInput() int { return s.count }

// Close releases this handle. The connection owns any shared cached plan.
func (s *Stmt) Close() error {
	s.closed = true
	s.query = ""
	return nil
}

// ExecContext executes the statement with positional arguments.
func (s *Stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed {
		return nil, errors.New("pg: statement closed")
	}
	return s.conn.exec(ctx, s.query, args, true)
}

// QueryContext streams the result of the statement.
func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed {
		return nil, errors.New("pg: statement closed")
	}
	return s.conn.query(ctx, s.query, args, true)
}

// Exec executes the statement without a context deadline.
func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), positional(args))
}

// Query streams rows without a context deadline.
func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), positional(args))
}

func positional(args []driver.Value) []driver.NamedValue {
	nv := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nv[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return nv
}
