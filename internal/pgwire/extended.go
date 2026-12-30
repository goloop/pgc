package pgwire

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// Describe and execute the unnamed portal without a row limit.
var (
	describePortal = []byte{'P', 0}
	executeAll     = []byte{0, 0, 0, 0, 0}
)

// Bind executes the most recently described unnamed statement. Parameters
// and results use text format. A nil parameter is NULL, an empty one is not.
// Close both the portal and the statement before the final Sync.
func (c *Conn) Bind(ctx context.Context, st *Statement, params [][]byte) (*Stream, error) {
	if len(params) != len(st.ParamOIDs) {
		return nil, fmt.Errorf("pgwire: expected %d parameters, got %d", len(st.ParamOIDs), len(params))
	}
	body, err := bindMessage(params)
	if err != nil {
		return nil, err
	}
	x, err := c.begin(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.send('B', body); err != nil {
		return nil, x.fail(err)
	}
	if err := c.send('D', describePortal); err != nil {
		return nil, x.fail(err)
	}
	x.executing = true
	if err := c.send('E', executeAll); err != nil {
		return nil, x.fail(err)
	}
	for _, target := range []byte{'P', 'S'} {
		if err := c.send('C', []byte{target, 0}); err != nil {
			return nil, x.fail(err)
		}
	}
	if err := c.sendFlush('S', nil); err != nil {
		return nil, x.fail(err)
	}
	return (&Stream{x: x, phase: wantBind}).open()
}

func bindMessage(params [][]byte) ([]byte, error) {
	return bindTo(nil, "", params, nil, nil)
}

func bindTo(body writeBuf, name string, params [][]byte, inputs, formats []int16) ([]byte, error) {
	if len(params) > math.MaxUint16 || len(formats) > math.MaxUint16 {
		return nil, errors.New("pgwire: too many bind parameters")
	}
	if len(inputs) != 0 && len(inputs) != len(params) {
		return nil, errors.New("pgwire: inconsistent input formats")
	}
	n := 8 + len(name) + 4*len(params) + 2*len(formats) + 2*len(inputs)
	for _, p := range params {
		if len(p) > math.MaxInt32-4-n {
			return nil, errors.New("pgwire: bind message too large")
		}
		n += len(p)
	}
	if cap(body) < n {
		body = make(writeBuf, 0, n)
	} else {
		body = body[:0]
	}
	body.cstring("") // portal
	body.cstring(name)
	body.int16(int16(len(inputs)))
	for _, format := range inputs {
		body.int16(format)
	}
	body.int16(int16(len(params)))
	for _, p := range params {
		if p == nil {
			body.int32(-1)
		} else {
			body.int32(int32(len(p)))
			body.bytes(p)
		}
	}
	body.int16(int16(len(formats)))
	for _, format := range formats {
		body.int16(format)
	}
	return body, nil
}
