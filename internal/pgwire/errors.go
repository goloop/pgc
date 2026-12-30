package pgwire

import (
	"errors"
	"fmt"
)

// ErrOutcomeUnknown marks a lost response after execution became possible.
var ErrOutcomeUnknown = errors.New("pgwire: execution outcome unknown")

// ServerError contains the fields of an ErrorResponse or NoticeResponse.
// Positions and line numbers retain the server's text, with "" for absent
// fields. Only Code and SeverityUnlocalized are independent of the locale.
type ServerError struct {
	Severity            string // Localized severity.
	SeverityUnlocalized string // English severity, independent of locale.
	Code                string // Five-character SQLSTATE.
	Message             string // Primary diagnostic.
	Detail              string // Further explanation.
	Hint                string // Suggested corrective action.
	Position            string // One-based character position in the original query.
	InternalPosition    string // Character position in InternalQuery.
	InternalQuery       string // SQL evaluated internally by the server.
	Where               string // Context, such as a function call stack.
	SchemaName          string // Associated schema.
	TableName           string // Associated table.
	ColumnName          string // Associated column.
	DataTypeName        string // Associated data type.
	ConstraintName      string // Associated constraint or unique index.
	File                string // Server source file.
	Line                string // Line number in File.
	Routine             string // Server source routine.
}

// SQLState returns the five-character SQLSTATE code.
func (e *ServerError) SQLState() string { return e.Code }

// Error includes the severity, SQLSTATE, message and optional position.
func (e *ServerError) Error() string {
	s := fmt.Sprintf("pgwire: %s (%s): %s", e.Severity, e.Code, e.Message)
	if e.Position != "" {
		s += " (position " + e.Position + ")"
	}
	return s
}

// parseServerError returns nil for incomplete messages. Unknown fields
// are allowed so new server versions can extend the diagnostic format.
func parseServerError(payload []byte) *ServerError {
	e := &ServerError{}
	var message bool
	r := &readBuf{b: payload}
	for len(r.b) > 0 && r.b[0] != 0 {
		typ := r.b[0]
		r.b = r.b[1:]
		val := r.cstring()
		if r.err != nil {
			return nil
		}
		switch typ {
		case 'S':
			e.Severity = val
		case 'V':
			e.SeverityUnlocalized = val
		case 'C':
			e.Code = val
		case 'M':
			e.Message = val
			message = true
		case 'D':
			e.Detail = val
		case 'H':
			e.Hint = val
		case 'P':
			e.Position = val
		case 'p':
			e.InternalPosition = val
		case 'q':
			e.InternalQuery = val
		case 'W':
			e.Where = val
		case 's':
			e.SchemaName = val
		case 't':
			e.TableName = val
		case 'c':
			e.ColumnName = val
		case 'd':
			e.DataTypeName = val
		case 'n':
			e.ConstraintName = val
		case 'F':
			e.File = val
		case 'L':
			e.Line = val
		case 'R':
			e.Routine = val
		}
	}
	if !message || len(r.b) != 1 || e.Severity == "" || len(e.Code) != 5 {
		return nil
	}
	for _, ch := range []byte(e.Code) {
		if (ch < '0' || ch > '9') && (ch < 'A' || ch > 'Z') {
			return nil
		}
	}
	return e
}

func (e *ServerError) fatal() bool {
	s := e.SeverityUnlocalized
	if s == "" {
		s = e.Severity
	}
	return s == "FATAL" || s == "PANIC"
}
