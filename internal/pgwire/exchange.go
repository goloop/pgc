package pgwire

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	cancelTimeout = time.Second
	drainTimeout  = 2 * time.Second
	drainBytes    = 64 << 20
)

// An exchange owns the socket until ReadyForQuery or an irreversible failure.
// The context watcher only touches the transport and immutable cancel key.
type exchange struct {
	c           *Conn
	ctx         context.Context
	deadline    time.Time
	stop        func() bool
	cancelled   chan error
	executing   bool
	finished    bool
	syncPending bool
	drainUntil  time.Time
	remaining   int
}

func (c *Conn) begin(ctx context.Context) (*exchange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.usable(); err != nil {
		return nil, err
	}
	x := &exchange{c: c, ctx: ctx}
	x.deadline, _ = ctx.Deadline()
	writeDeadline := x.deadline
	if !x.deadline.IsZero() {
		if !time.Now().Before(x.deadline) {
			return nil, context.DeadlineExceeded
		}
		// Stop sending at the caller's deadline. Give the CancelRequest
		// a bounded window to obtain an ErrorResponse and ReadyForQuery
		// before a socket timeout would force us to discard the session.
		x.deadline = x.deadline.Add(cancelTimeout)
	}
	if c.opTimeout > 0 {
		d := time.Now().Add(c.opTimeout)
		if x.deadline.IsZero() || d.Before(x.deadline) {
			x.deadline = d
		}
		if writeDeadline.IsZero() || d.Before(writeDeadline) {
			writeDeadline = d
		}
	}
	// Startup and the previous exchange leave both timers clear.
	if !x.deadline.IsZero() {
		if err := c.conn.SetDeadline(x.deadline); err != nil {
			return nil, c.fail(err)
		}
		if writeDeadline.Before(x.deadline) {
			if err := c.conn.SetWriteDeadline(writeDeadline); err != nil {
				return nil, c.fail(err)
			}
		}
	}
	c.busy = true
	if ctx.Done() != nil {
		x.cancelled = make(chan error, 1)
		x.stop = context.AfterFunc(ctx, func() {
			x.cancelled <- x.cancel()
		})
	}
	return x, nil
}

// cancel bounds both the side connection and the wait for the main response.
// A signal sent just before the request reached the server may do nothing.
func (x *exchange) cancel() error {
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	d, _ := ctx.Deadline()
	if x.deadline.IsZero() || d.Before(x.deadline) {
		_ = x.c.conn.SetDeadline(d)
	}
	err := x.c.Cancel(ctx)
	if err != nil {
		x.c.Abort()
	}
	return err
}

// finish joins the cancellation attempt before allowing any more requests.
// A late cancel without an acknowledged query cancellation retires the socket,
// even when the query itself completed successfully.
func (x *exchange) finish(err error) error {
	x.finished = true
	c := x.c
	resetTimer := !x.deadline.IsZero() || !x.drainUntil.IsZero()
	if x.stop != nil {
		var se *ServerError
		ack := errors.As(err, &se) && se.Code == "57014"
		stopped := x.stop()
		cause := x.ctx.Err()
		if d, ok := x.ctx.Deadline(); ok && cause == nil && !time.Now().Before(d) {
			cause = context.DeadlineExceeded
		}
		if !stopped {
			resetTimer = true
			if cancelErr := <-x.cancelled; cancelErr != nil || !ack {
				c.fail(errors.New("pgwire: unconfirmed cancellation"))
			}
		} else if cause != nil && c.broken != nil {
			// A socket deadline can beat the context timer by a few ticks.
			_ = x.cancel()
		}
		if cause != nil && (ack || c.broken != nil && err != nil) {
			err = errors.Join(cause, err)
		}
	}
	c.busy = false
	if c.broken == nil && resetTimer {
		if resetErr := c.conn.SetDeadline(time.Time{}); resetErr != nil {
			c.fail(resetErr)
		}
	}
	return err
}

// fail is for lost transport or protocol synchronization. An Execute or
// simple Query may already have taken effect. A Describe never executed SQL.
func (x *exchange) fail(err error) error {
	x.c.fail(err)
	if x.executing {
		err = fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	return x.finish(err)
}

func (x *exchange) ready(body []byte) error {
	if err := x.c.ready(body); err != nil {
		return x.fail(err)
	}
	return x.finish(nil)
}

func (x *exchange) boundDrain() error {
	if !x.drainUntil.IsZero() {
		return nil
	}
	x.drainUntil = time.Now().Add(drainTimeout)
	x.remaining = drainBytes
	if !x.deadline.IsZero() && x.deadline.Before(x.drainUntil) {
		x.drainUntil = x.deadline
	}
	return x.c.conn.SetDeadline(x.drainUntil)
}

// read filters asynchronous frames and consumes a server error through Sync.
// A caller that gets an error here no longer owns the connection.
func (x *exchange) read() (byte, []byte, error) {
	return x.response(x.receive())
}

// COPY and type-dependent parameters use Flush to inspect a response
// before sending Sync. A server error still needs a Sync to recover.
func (x *exchange) sync() error {
	if !x.syncPending {
		return nil
	}
	x.syncPending = false
	return x.c.sendFlush('S', nil)
}

func (x *exchange) response(typ byte, body []byte, err error) (byte, []byte, error) {
	if err != nil {
		return 0, nil, x.fail(err)
	}
	if typ != 'E' {
		return typ, body, nil
	}
	server := parseServerError(body)
	if server == nil {
		return 0, nil, x.fail(errors.New("pgwire: malformed ErrorResponse"))
	}
	// The server can explicitly report unknown statement completion or
	// transaction resolution. Retire the session and retain its diagnostic.
	if server.fatal() || server.Code == "40003" || server.Code == "08007" {
		return 0, nil, x.fail(server)
	}
	// This command has a definite failure even if the final sync is lost.
	x.executing = false
	if err := x.boundDrain(); err != nil {
		return 0, nil, x.fail(errors.Join(server, err))
	}
	if err := x.sync(); err != nil {
		return 0, nil, x.fail(errors.Join(server, err))
	}
	typ, body, err = x.receive()
	if err == nil {
		// Termination can interrupt recovery between the command's
		// ErrorResponse and Sync. There will be no ReadyForQuery. Keep
		// both diagnostics and retire the connection without replay.
		if typ == 'E' {
			if last := parseServerError(body); last != nil && last.fatal() {
				return 0, nil, x.fail(errors.Join(last, server))
			}
		}
		if typ != 'Z' {
			err = errors.New("pgwire: expected ReadyForQuery after error")
		} else {
			err = x.c.ready(body)
		}
	}
	if err != nil {
		return 0, nil, x.fail(errors.Join(server, err))
	}
	return 0, nil, x.finish(server)
}

func (x *exchange) receive() (byte, []byte, error) {
	for {
		limit := x.c.messageLimit()
		if !x.drainUntil.IsZero() {
			if time.Now().After(x.drainUntil) {
				return 0, nil, errors.New("pgwire: drain timeout")
			}
			// Check the remaining budget before allocating or reading the body.
			if x.remaining < 5 {
				return 0, nil, errors.New("pgwire: drain limit exceeded")
			}
			limit = min(limit, x.remaining-5)
		}
		typ, body, err := x.c.frame.read(x.c.r, limit)
		if err != nil {
			return 0, nil, err
		}
		if !x.drainUntil.IsZero() {
			x.remaining -= len(body) + 5
		}
		handled, err := x.c.async(typ, body)
		if !handled || err != nil {
			return typ, body, err
		}
	}
}
