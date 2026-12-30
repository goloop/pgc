package pgwire

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Plan holds a checked statement and the per-column formats for its next
// execution. A plan with an empty name lasts only for the current exchange.
type Plan struct {
	Parsed    bool       // ParseComplete was received before a possible Bind failure.
	Name      string     // Server-side name, or "" for the unnamed statement.
	Statement *Statement // Nil until the server describes the statement.
	Formats   []int16    // One format per column, or nil for all text.
}

func target(kind byte, name string) []byte {
	b := make(writeBuf, 1, len(name)+2)
	b[0] = kind
	b.cstring(name)
	return b
}

func parseMessage(name, query string) (writeBuf, error) {
	return parseInto(nil, name, query)
}

func parseInto(b writeBuf, name, query string) (writeBuf, error) {
	if err := checkSQL(query); err != nil {
		return nil, err
	}
	if len(name) > 63 || strings.IndexByte(name, 0) >= 0 ||
		len(query) > math.MaxInt32-8-len(name) {
		return nil, errors.New("pgwire: invalid Parse message")
	}
	if n := 4 + len(name) + len(query); cap(b) < n {
		b = make(writeBuf, 0, n)
	}
	b = b[:0]
	b.cstring(name)
	b.cstring(query)
	b.int16(0) // Infer all parameter types from this Parse.
	return b, nil
}

// Execute sends one batch. A fresh Parse and Bind are followed by a
// statement description for a named plan or a portal description for a
// single execution. A known named plan needs only Bind/Execute/Sync.
// The portal is always unnamed and is replaced by the next Bind. For a
// known plan, a server error with a nil stream precedes BindComplete.
// All errors after BindComplete carry the stream, even for commands.
func (c *Conn) Execute(ctx context.Context, plan *Plan, query string, params [][]byte) (*Stream, error) {
	cold := plan.Statement == nil
	var parse writeBuf
	var err error
	buf := c.out[:]
	if cold {
		parse, err = parseInto(buf, plan.Name, query)
		if err != nil {
			return nil, err
		}
		// Reserve disjoint space for Parse and Bind until both are sent.
		if len(parse) <= len(buf) {
			buf = buf[len(parse):]
		}
		if len(plan.Formats) != 0 {
			return nil, errors.New("pgwire: result formats require a description")
		}
	} else if plan.Name == "" || len(params) != len(plan.Statement.ParamOIDs) ||
		len(plan.Formats) != 0 && len(plan.Formats) != len(plan.Statement.Columns) {
		return nil, errors.New("pgwire: inconsistent prepared statement")
	}
	bind, err := bindTo(buf, plan.Name, params, nil, plan.Formats)
	if err != nil {
		return nil, err
	}
	x, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	if cold {
		if err := c.send('P', parse); err != nil {
			return nil, x.fail(err)
		}
	}
	return x.bindExecute(plan, bind, len(params), cold)
}

func (x *exchange) bindExecute(plan *Plan, bind []byte, count int, cold bool) (*Stream, error) {
	c := x.c
	if err := c.send('B', bind); err != nil {
		return nil, x.fail(err)
	}
	if cold {
		desc := describePortal
		if plan.Name != "" {
			desc = target('S', plan.Name)
		}
		if err := c.send('D', desc); err != nil {
			return nil, x.fail(err)
		}
	}
	x.executing = true
	if err := c.send('E', executeAll); err != nil {
		return nil, x.fail(err)
	}
	x.syncPending = true
	if err := x.sync(); err != nil {
		return nil, x.fail(err)
	}
	if cold {
		if err := x.expect('1'); err != nil {
			return nil, err
		}
		plan.Parsed = true
	}
	if err := x.expect('2'); err != nil {
		return nil, err
	}
	if cold {
		if plan.Name == "" {
			return (&Stream{x: x, phase: wantDescription, keepPlan: true}).open()
		}
		st, err := x.description(count)
		if err != nil {
			return nil, err
		}
		plan.Statement = st
	}
	s := &Stream{x: x, phase: wantResult, keepPlan: true, formats: plan.Formats, columns: plan.Statement.Columns}
	if s.columns == nil {
		return s.open()
	}
	s.inRows = true
	return s, nil
}

func (x *exchange) expect(want byte) error {
	typ, body, err := x.read()
	if err != nil {
		return err
	}
	if typ != want || len(body) != 0 {
		return x.fail(fmt.Errorf("pgwire: expected empty %q, received %q", want, typ))
	}
	return nil
}

func (x *exchange) description(count int) (*Statement, error) {
	typ, body, err := x.read()
	if err != nil {
		return nil, err
	}
	if typ != 't' {
		return nil, x.fail(errors.New("pgwire: missing ParameterDescription"))
	}
	ids, err := parameterDescription(body)
	if err != nil || count >= 0 && len(ids) != count {
		return nil, x.fail(errors.New("pgwire: invalid parameter description"))
	}
	typ, body, err = x.read()
	if err != nil {
		return nil, err
	}
	st := &Statement{ParamOIDs: ids}
	switch {
	case typ == 'T':
		st.Columns, err = rowDescription(body)
		if err != nil {
			return nil, x.fail(err)
		}
	case typ == 'n' && len(body) == 0:
	default:
		return nil, x.fail(errors.New("pgwire: invalid result description"))
	}
	return st, nil
}

// CloseStatements releases named statements at a single Sync boundary.
func (c *Conn) CloseStatements(ctx context.Context, names []string) error {
	for _, name := range names {
		if name == "" || strings.IndexByte(name, 0) >= 0 {
			return errors.New("pgwire: expected a statement name")
		}
	}
	x, err := c.begin(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := c.send('C', target('S', name)); err != nil {
			return x.fail(err)
		}
	}
	if err := c.sendFlush('S', nil); err != nil {
		return x.fail(err)
	}
	for range names {
		if err := x.expect('3'); err != nil {
			return err
		}
	}
	typ, body, err := x.read()
	if err != nil {
		return err
	}
	if typ != 'Z' {
		return x.fail(errors.New("pgwire: missing ReadyForQuery after Close"))
	}
	return x.ready(body)
}
