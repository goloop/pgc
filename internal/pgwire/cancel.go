package pgwire

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// Abort interrupts a blocked request if cancellation did not reach the
// server. Only touch the transport here. The request's goroutine owns
// protocol state and must still call Close when it returns.
func (c *Conn) Abort() {
	socket := c.conn
	if secure, ok := socket.(*tls.Conn); ok {
		socket = secure.NetConn()
	}
	_ = socket.Close()
}

// Cancel asks the server to abandon whatever this connection is running,
// the way an interrupted psql does: over a separate connection carrying the
// session's cancellation key. It may be called from another goroutine while
// a request is in flight; that request then returns the server's
// "canceling statement" error and the connection stays usable. Like every
// cancel request, it is advisory - the server may have finished already.
func (c *Conn) Cancel(ctx context.Context) error {
	if c.pid == 0 {
		return fmt.Errorf("pgwire: cancel: the server sent no cancellation key")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	d := net.Dialer{}
	raw, err := d.DialContext(ctx, c.cfg.network(), c.endpoint)
	if err != nil {
		return fmt.Errorf("pgwire: cancel: %w", err)
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		raw.SetDeadline(dl)
	}
	conn, err := negotiateTLS(raw, c.cfg)
	if err != nil {
		return fmt.Errorf("pgwire: cancel: %w", err)
	}
	var req [16]byte
	binary.BigEndian.PutUint32(req[0:], 16)
	binary.BigEndian.PutUint32(req[4:], 80877102) // CancelRequest code
	binary.BigEndian.PutUint32(req[8:], uint32(c.pid))
	binary.BigEndian.PutUint32(req[12:], uint32(c.secret))
	if _, err := conn.Write(req[:]); err != nil {
		return fmt.Errorf("pgwire: cancel: %w", err)
	}
	// The server answers by closing the connection; waiting for that makes
	// sure the request was read before Cancel returns.
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected data")
		}
		return fmt.Errorf("pgwire: cancel response: %w", err)
	}
	return nil
}
