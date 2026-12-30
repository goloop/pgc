package pg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
)

// CopyFrom streams src to one COPY ... FROM STDIN statement. It returns
// the server's row count only on success. A source error aborts the input.
// The caller owns src and must arrange to unblock a stalled Read on cancel.
func CopyFrom(ctx context.Context, conn *sql.Conn, statement string, src io.Reader) (int64, error) {
	return copyWith(ctx, conn, &copyRequest{statement: statement, src: src})
}

// CopyTo streams one COPY ... TO STDOUT statement into dst. A failure
// returns a zero count. Bytes already written cannot be withdrawn. The
// caller owns dst and must arrange to unblock a stalled Write on cancel.
func CopyTo(ctx context.Context, conn *sql.Conn, statement string, dst io.Writer) (int64, error) {
	return copyWith(ctx, conn, &copyRequest{statement: statement, dst: dst})
}

// CopyFromTx works like CopyFrom inside a pg transaction. The caller
// commits, rolls back or recovers a failed transaction with a savepoint.
func CopyFromTx(ctx context.Context, tx *sql.Tx, statement string, src io.Reader) (int64, error) {
	return copyWith(ctx, tx, &copyRequest{statement: statement, src: src})
}

// CopyToTx works like CopyTo inside a pg transaction. It sees the
// transaction's own uncommitted changes and leaves completion to the caller.
func CopyToTx(ctx context.Context, tx *sql.Tx, statement string, dst io.Writer) (int64, error) {
	return copyWith(ctx, tx, &copyRequest{statement: statement, dst: dst})
}

// Keep the connection within database/sql's ownership and serialization,
// including for *sql.Tx, which offers no raw connection handle. Only this
// driver can accept the private operation through CheckNamedValue.
type copyRequest struct {
	statement string
	src       io.Reader
	dst       io.Writer
	handled   bool
}

var errCopyDriver = errors.New("pg: COPY requires a pg connection or transaction")

// Value rejects COPY when another driver applies the standard conversion.
func (*copyRequest) Value() (driver.Value, error) { return nil, errCopyDriver }

const copyOperation = "/* pgc COPY */"

func copyWith(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, req *copyRequest) (int64, error) {
	if req.src == nil && req.dst == nil {
		return 0, errors.New("pg: nil COPY stream")
	}
	result, err := db.ExecContext(ctx, copyOperation, req)
	if err != nil {
		return 0, err
	}
	if !req.handled {
		return 0, errCopyDriver
	}
	return result.RowsAffected()
}
