package pg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// Begin starts a transaction using the session's default isolation level.
func (c *Conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction with the requested isolation and access mode.
// Use SAVEPOINT, ROLLBACK TO SAVEPOINT and RELEASE through the returned
// database/sql transaction for partial rollback.
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if c.wire.TxStatus() != 'I' {
		return nil, errors.New("pg: already in a transaction")
	}
	query := "BEGIN"
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
	case sql.LevelReadUncommitted:
		query += " ISOLATION LEVEL READ UNCOMMITTED"
	case sql.LevelReadCommitted:
		query += " ISOLATION LEVEL READ COMMITTED"
	case sql.LevelRepeatableRead:
		query += " ISOLATION LEVEL REPEATABLE READ"
	case sql.LevelSerializable:
		query += " ISOLATION LEVEL SERIALIZABLE"
	default:
		return nil, fmt.Errorf("pg: unsupported isolation level %d", opts.Isolation)
	}
	if opts.ReadOnly {
		query += " READ ONLY"
	}
	tag, err := c.command(ctx, query)
	if err != nil {
		return nil, err
	}
	if tag != "BEGIN" || c.wire.TxStatus() != 'T' {
		_ = c.Close()
		return nil, errors.New("pg: missing BEGIN acknowledgement")
	}
	return &transaction{conn: c, ctx: ctx}, nil
}

// BeginDeferrable starts a read-only serializable transaction that can wait
// for a safe snapshot. It sets DEFERRABLE before returning the transaction.
func BeginDeferrable(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "SET TRANSACTION DEFERRABLE"); err != nil {
		return nil, errors.Join(err, tx.Rollback())
	}
	return tx, nil
}

type transaction struct {
	conn *Conn
	ctx  context.Context
	done bool
}

// Commit requires an explicit COMMIT acknowledgement from the server.
func (tx *transaction) Commit() error { return tx.finish(tx.ctx, "COMMIT") }

// Rollback uses an independent cleanup budget even if BeginTx's context ended.
func (tx *transaction) Rollback() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return tx.finish(ctx, "ROLLBACK")
}

func (tx *transaction) finish(ctx context.Context, command string) error {
	if tx.done {
		return sql.ErrTxDone
	}
	c := tx.conn
	if err := c.checkReady(); err != nil {
		return err
	}
	tx.done = true
	if c.wire.TxStatus() == 'I' {
		return sql.ErrTxDone
	}
	tag, err := c.command(ctx, command)
	if err != nil {
		return err
	}
	if !c.IsValid() || (tag != command && tag != "ROLLBACK") {
		_ = c.Close()
		return fmt.Errorf("%w: unexpected %s acknowledgement", ErrOutcomeUnknown, command)
	}
	if command == "COMMIT" && tag == "ROLLBACK" {
		return ErrTxRolledBack
	}
	return nil
}
