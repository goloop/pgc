package pg

import (
	"errors"

	"github.com/goloop/pgc/internal/pgwire"
)

// Error is a PostgreSQL diagnostic. Use errors.As to obtain *Error, SQLState
// for its five-character code and ConstraintName for a named violation.
// Position, InternalPosition and Line retain the original decimal text.
type Error = pgwire.ServerError

// ErrConnBusy means a previous result stream still owns this connection.
// Read through the last result set or close its rows before sending more SQL.
var ErrConnBusy = errors.New("pg: connection is busy, close the open rows first")

// ErrOutcomeUnknown marks a lost response after a request could have run.
// Check it with errors.Is before deciding whether a write can be repeated.
var ErrOutcomeUnknown = pgwire.ErrOutcomeUnknown

// ErrTxRolledBack means that COMMIT completed as ROLLBACK, usually because
// an earlier statement failed and the transaction was left aborted.
var ErrTxRolledBack = errors.New("pg: COMMIT resulted in ROLLBACK")
