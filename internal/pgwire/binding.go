package pgwire

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Binding owns an exchange until Execute or Close. Keeping Sync pending
// holds the backend and the relation locks acquired by a fresh Parse
// through parameter conversion and Bind.
type Binding struct {
	x     *exchange
	parse writeBuf
	plan  *Plan
}

// DescribeForBind asks the server to infer the current types, without
// ending the extended query cycle. The caller must close the binding.
func (c *Conn) DescribeForBind(ctx context.Context, query string) (*Binding, error) {
	return c.BindPlan(ctx, &Plan{}, query)
}

// BindPlan describes a new statement or reuses an existing name. A
// known plan requires no messages before Bind unless Inspect is called.
func (c *Conn) BindPlan(ctx context.Context, plan *Plan, query string) (*Binding, error) {
	var parse writeBuf
	var err error
	if plan.Statement == nil {
		parse, err = parseMessage(plan.Name, query)
		if err != nil {
			return nil, err
		}
	} else if plan.Name == "" {
		return nil, errors.New("pgwire: cannot reuse an unnamed statement")
	}
	x, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	b := &Binding{x: x, parse: parse, plan: plan}
	if plan.Statement != nil {
		return b, nil
	}
	x.syncPending = true
	if err := b.describe(); err != nil {
		return nil, err
	}
	if err := b.description(); err != nil {
		return nil, err
	}
	return b, nil
}

// Statement returns the latest parameter and result descriptions.
func (b *Binding) Statement() *Statement { return b.plan.Statement }

func (b *Binding) describe() error {
	x := b.x
	if err := x.c.send('P', b.parse); err != nil {
		return x.fail(err)
	}
	if err := x.c.send('D', target('S', b.plan.Name)); err != nil {
		return x.fail(err)
	}
	if err := x.c.sendFlush('H', nil); err != nil {
		return x.fail(err)
	}
	return nil
}

func (b *Binding) description() error {
	if err := b.x.expect('1'); err != nil {
		return err
	}
	b.plan.Parsed = true
	st, err := b.x.description(-1)
	if err != nil {
		return err
	}
	if old := b.Statement(); old != nil && !slices.Equal(st.ParamOIDs, old.ParamOIDs) {
		return errors.New("pgwire: parameter types changed during lookup")
	}
	b.plan.Statement = st
	return nil
}

// Inspect runs an internal read-only lookup on the same backend. Its
// unnamed Parse leaves a named statement alone. Restore an unnamed
// application statement in the same batch and verify its inferred types
// before accepting values. The row is only valid during visit.
func (b *Binding) Inspect(query string, params [][]byte, visit func([][]byte) error) error {
	x := b.x
	parse, err := parseMessage("", query)
	if err != nil {
		return err
	}
	bind, err := bindMessage(params)
	if err != nil {
		return err
	}
	x.syncPending = true
	if err := x.c.send('P', parse); err != nil {
		return x.fail(err)
	}
	if err := x.c.send('B', bind); err != nil {
		return x.fail(err)
	}
	if err := x.c.send('E', executeAll); err != nil {
		return x.fail(err)
	}
	if b.plan.Name == "" {
		if err := b.describe(); err != nil {
			return err
		}
	} else if err := x.c.sendFlush('H', nil); err != nil {
		return x.fail(err)
	}
	if err := x.expect('1'); err != nil {
		return err
	}
	if err := x.expect('2'); err != nil {
		return err
	}
	var row [][]byte
	var visitErr error
	for {
		typ, body, err := x.read()
		if err != nil {
			return err
		}
		if typ == 'C' {
			r := readBuf{b: body}
			if r.cstring() == "" || r.end() != nil {
				return x.fail(errors.New("pgwire: invalid lookup completion"))
			}
			break
		}
		if typ != 'D' {
			return x.fail(fmt.Errorf("pgwire: unexpected lookup response %q", typ))
		}
		row, err = dataRow(body, row)
		if err != nil {
			return x.fail(err)
		}
		if visitErr == nil {
			visitErr = visit(row)
		}
	}
	if b.plan.Name == "" {
		if err := b.description(); err != nil {
			return err
		}
	}
	return visitErr
}

// Execute binds the values and transfers ownership to the returned stream.
func (b *Binding) Execute(params [][]byte, inputs, formats []int16) (*Stream, error) {
	x := b.x
	if len(params) != len(b.Statement().ParamOIDs) || len(formats) != 0 && len(formats) != len(b.Statement().Columns) {
		return nil, errors.New("pgwire: inconsistent binding")
	}
	bind, err := bindTo(x.c.out[:0], b.plan.Name, params, inputs, formats)
	if err != nil {
		return nil, err
	}
	if err := x.ctx.Err(); err != nil {
		return nil, err
	}
	b.x = nil
	b.plan.Formats = formats
	return x.bindExecute(b.plan, bind, len(params), false)
}

// Close synchronizes after a conversion or lookup error. It has no effect
// after a successful handoff or an error that already ended the exchange.
func (b *Binding) Close() error {
	x := b.x
	if x == nil || x.finished {
		return nil
	}
	b.x = nil
	if !x.syncPending {
		return x.finish(nil)
	}
	if err := x.boundDrain(); err != nil {
		return x.fail(err)
	}
	if err := x.sync(); err != nil {
		return x.fail(err)
	}
	typ, body, err := x.read()
	if err != nil {
		return err
	}
	if typ != 'Z' {
		return x.fail(errors.New("pgwire: expected ReadyForQuery after cancelled binding"))
	}
	return x.ready(body)
}
