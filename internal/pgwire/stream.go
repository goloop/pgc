package pgwire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Simple queries repeat the description/rows/command cycle. Extended
// execution describes one portal, then acknowledges each Close in order.
type phase byte

const (
	simpleQuery phase = iota
	wantBind
	wantDescription
	wantResult
	wantPortalClose
	wantStatementClose
	wantReady
)

// Stream owns one active execution. Read it through the last result set or
// call Close. Values are slices of the current frame, valid until Next.
type Stream struct {
	x           *exchange
	phase       phase
	keepPlan    bool
	formats     []int16
	discarded   bool
	deallocated bool
	changes     PlanChanges
	mode        rowMode
	copyOut     bool
	inRows      bool
	completed   bool
	tag         string
	columns     []Column
	next        []Column
	row         [][]byte
}

// Binary reports whether a field uses its binary wire format.
func (s *Stream) Binary(i int) bool { return len(s.formats) != 0 && s.formats[i] == 1 }

// Done reports whether the stream has released the connection.
func (s *Stream) Done() bool { return s.x.finished }

// Discarded reports whether a command removed all prepared statements.
func (s *Stream) Discarded() bool { return s.discarded }

// Deallocated reports a command that removed an unspecified prepared
// statement or explicitly requested replanning.
func (s *Stream) Deallocated() bool { return s.deallocated }

// PlanChanges summarizes every command completed in a script, including
// commands before a later error or an early Rows.Close.
type PlanChanges struct {
	Schema   bool // Definitions, privileges or code that can change them.
	Settings bool // Session or transaction settings.
	Boundary bool // Commit, rollback, rollback to savepoint or prepare.
}

func (s *Stream) PlanChanges() PlanChanges { return s.changes }

func (s *Stream) commandComplete() {
	switch s.tag {
	case "DISCARD ALL", "DEALLOCATE ALL":
		s.discarded = true
	case "DEALLOCATE", "DISCARD PLANS":
		s.deallocated = true
	case "DISCARD TEMP", "SET", "RESET":
		s.changes.Settings = true
	case "COMMIT", "ROLLBACK", "PREPARE TRANSACTION":
		s.changes.Boundary = true
	default:
		verb, _, _ := strings.Cut(s.tag, " ")
		switch verb {
		case "SELECT":
			// SELECT INTO creates a relation without a RowDescription.
			if !s.inRows {
				s.changes.Schema = true
			}
		case "CREATE", "ALTER", "DROP", "TRUNCATE", "REINDEX", "CLUSTER",
			"GRANT", "REVOKE", "REASSIGN", "REFRESH", "IMPORT", "SECURITY",
			"COMMENT", "DO", "CALL", "COMMIT":
			s.changes.Schema = true
		}
	}
}

// Columns describes the current result set. The returned slice is read-only.
func (s *Stream) Columns() []Column { return s.columns }

// Tag returns the last CommandComplete tag received.
func (s *Stream) Tag() string { return s.tag }

func (s *Stream) open() (*Stream, error) {
	if err := s.advance(); err != nil {
		// A preceding command in a script may already have dropped plans.
		return s, err
	}
	s.columns, s.next = s.next, nil
	return s, nil
}

// Next returns a row, or io.EOF at the end of the current result set. It
// looks ahead only as far as the next description or the final ReadyForQuery.
func (s *Stream) Next() ([][]byte, error) {
	if s.x.finished || s.next != nil {
		return nil, io.EOF
	}
	if err := s.advance(); err != nil {
		return nil, err
	}
	if s.next != nil || s.x.finished {
		return nil, io.EOF
	}
	return s.row, nil
}

// HasNextResultSet reports whether Next stopped at another description.
func (s *Stream) HasNextResultSet() bool { return s.next != nil && !s.x.finished }

// NextResultSet skips unread rows in this result and selects the next one.
func (s *Stream) NextResultSet() error {
	for !s.x.finished && s.next == nil {
		if err := s.advance(); err != nil {
			return err
		}
	}
	if s.x.finished {
		return io.EOF
	}
	s.columns, s.next = s.next, nil
	return nil
}

// Drain consumes the entire response without retaining the result. Exec
// uses the query context as its time budget, irrespective of row count.
func (s *Stream) Drain() error {
	for !s.x.finished {
		if s.next != nil {
			s.columns, s.next = s.next, nil
		}
		if err := s.advance(); err != nil {
			return err
		}
	}
	return nil
}

// Close drains an abandoned response with a separate byte and time limit.
// Exceeding either budget closes the socket.
func (s *Stream) Close() error {
	if s.x.finished {
		return nil
	}
	if !s.x.deadline.IsZero() || !s.x.c.bufferedCompletion() {
		if err := s.x.boundDrain(); err != nil {
			return s.x.fail(err)
		}
	}
	return s.Drain()
}

// After a single row, CommandComplete and ReadyForQuery often fit in the
// same read. Avoid arming a socket timer when Drain cannot block. Drain
// still validates both frames and updates the transaction status.
func (c *Conn) bufferedCompletion() bool {
	p, _ := c.r.Peek(c.r.Buffered())
	if len(p) < 5 || p[0] != 'C' {
		return false
	}
	next := 1 + int64(binary.BigEndian.Uint32(p[1:]))
	return next >= 5 && next+6 <= int64(len(p)) && p[next] == 'Z' && binary.BigEndian.Uint32(p[next+1:]) == 5
}

func (s *Stream) unexpected(typ byte) error {
	return s.x.fail(fmt.Errorf("pgwire: unexpected message %q in query response", typ))
}

// A fresh RowDescription remains authoritative on every execution. Share
// the last small decoding only when the complete wire contents match.
func (c *Conn) resultColumns(body []byte) ([]Column, error) {
	if c.columns != nil && bytes.Equal(c.description, body) {
		return c.columns, nil
	}
	columns, err := rowDescription(body)
	if err == nil && len(body) <= len(c.frame.small) {
		c.description = append(c.description[:0], body...)
		c.columns = columns
	}
	return columns, err
}

// advance stops at a description, a row or the end of the exchange.
func (s *Stream) advance() error {
	for {
		typ, body, err := s.x.read()
		if err != nil {
			return err
		}
		switch s.phase {
		case wantBind:
			if typ != '2' || len(body) != 0 {
				return s.unexpected(typ)
			}
			s.phase = wantDescription
			continue
		case wantDescription:
			s.phase = wantResult
			if typ == 'n' && len(body) == 0 {
				continue
			}
			if typ != 'T' {
				return s.unexpected(typ)
			}
		case wantResult:
			if typ != 'D' && typ != 'C' && typ != 'I' {
				return s.unexpected(typ)
			}
		case wantPortalClose, wantStatementClose:
			if typ != '3' || len(body) != 0 {
				return s.unexpected(typ)
			}
			s.phase++
			continue
		case wantReady:
			if typ != 'Z' {
				return s.unexpected(typ)
			}
		}
		if s.copyOut && typ != 'd' && typ != 'c' {
			return s.unexpected(typ)
		}
		switch typ {
		case 'T':
			if s.inRows {
				return s.unexpected(typ)
			}
			s.next, err = s.x.c.resultColumns(body)
			if err != nil {
				return s.x.fail(err)
			}
			s.inRows = true
			return nil
		case 'D':
			if !s.inRows && s.mode != discardRows {
				return s.unexpected(typ)
			}
			s.row, err = dataRow(body, s.row)
			if err != nil {
				return s.x.fail(err)
			}
			if !s.inRows {
				continue
			}
			if len(s.row) != len(s.columns) {
				return s.x.fail(errors.New("pgwire: row width differs from its description"))
			}
			return nil
		case 'C', 'I':
			if typ == 'I' {
				if s.inRows || len(body) != 0 {
					return s.unexpected(typ)
				}
				s.tag = ""
			} else {
				r := readBuf{b: body}
				s.tag = r.cstring()
				if r.end() != nil || s.tag == "" {
					return s.x.fail(errors.New("pgwire: malformed CommandComplete"))
				}
			}
			s.commandComplete()
			s.completed, s.inRows = true, false
			if s.phase == wantResult {
				s.phase = wantPortalClose
				if s.keepPlan {
					s.phase = wantReady
				}
			}
		case 'Z':
			if !s.completed || s.inRows {
				return s.unexpected(typ)
			}
			return s.x.ready(body)
		case 'G', 'H', 'd', 'c':
			// Migration scripts historically reject COPY IN and discard
			// COPY OUT. Application queries do not own a COPY stream.
			if s.mode == streamRows || s.inRows {
				return s.unexpected(typ)
			}
			switch typ {
			case 'G':
				var b writeBuf
				b.cstring("pgc does not supply COPY FROM STDIN data")
				if err := s.x.c.sendFlush('f', b); err != nil {
					return s.x.fail(err)
				}
			case 'H':
				s.copyOut = true
			case 'd', 'c':
				if !s.copyOut {
					return s.unexpected(typ)
				}
				s.copyOut = typ == 'd'
			}
		default:
			return s.unexpected(typ)
		}
	}
}

// dataRow returns slices with capacity limited to each field. In particular,
// a present zero-length field must stay distinct from a NULL field.
func dataRow(body []byte, row [][]byte) ([][]byte, error) {
	r := readBuf{b: body}
	n := int(r.int16())
	if n < 0 || n > len(r.b)/4 {
		return nil, errors.New("pgwire: invalid DataRow field count")
	}
	if cap(row) < n {
		row = make([][]byte, n)
	} else {
		clear(row)
		row = row[:n]
	}
	for i := range row {
		length := int(r.int32())
		if length == -1 {
			continue
		}
		p := r.bytes(length)
		if r.err != nil {
			return nil, r.err
		}
		row[i] = p[:len(p):len(p)]
	}
	return row, r.end()
}
