package pgwire

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"time"
)

// opTimeout is the default for development databases.
const opTimeout = 30 * time.Second

// Conn is one authenticated connection to a PostgreSQL backend.
// Drive it from a single goroutine. Only Cancel and Abort may interrupt it.
type Conn struct {
	conn        net.Conn
	r           *bufio.Reader
	w           *bufio.Writer
	frame       frameReader
	description []byte
	columns     []Column
	probe       func() bool
	writeHeader [5]byte
	out         [256]byte // Short Query, Parse and Bind messages. Larger payloads are transient.

	// opTimeout bounds one protocol round trip; 0 means no deadline.
	// Describe and catalog work keep the default; migrations disable it,
	// because DDL legitimately runs for as long as the server needs.
	opTimeout time.Duration
	opts      Options
	busy      bool

	// params is updated throughout the lifetime of the connection.
	params     map[string]string
	paramBytes int
	notify     func(int32, string, string)

	// cfg is kept for Cancel, which reaches the server on a connection of
	// its own; pid and secret are the BackendKeyData that identify this
	// session to it.
	cfg      Config
	endpoint string
	pid      int32
	secret   int32

	// secure is set when the connection runs over TLS.
	secure bool

	// txStatus is the transaction status of the last ReadyForQuery: 'I'
	// idle, 'T' in a transaction block, 'E' in a failed one.
	txStatus byte

	// broken is set once the connection can no longer be trusted to be in
	// step with the server; every later request returns it.
	broken error
}

// errClosed is what a request on a closed connection returns.
var errClosed = errors.New("pgwire: connection closed")

// usable returns why the connection cannot take another request, if it
// cannot.
func (c *Conn) usable() error {
	if c.broken != nil {
		return fmt.Errorf("pgwire: connection unusable after an earlier "+
			"failure: %w", c.broken)
	}
	if c.busy {
		return errors.New("pgwire: connection has an unfinished request")
	}
	return nil
}

// Busy reports whether a request still owns this connection.
func (c *Conn) Busy() bool { return c.busy }

// Ready reports whether the last exchange finished at ReadyForQuery.
func (c *Conn) Ready() bool {
	return c.broken == nil && !c.busy && c.txStatus != 0
}

// fail marks the connection broken and closes the socket. It is for errors
// after which an unknown part of the server's answer may still be on the
// wire - a timeout, a transport error, a message out of protocol - so the
// next request cannot be allowed to read it as its own.
func (c *Conn) fail(err error) error {
	if c.broken == nil {
		c.broken = err
		c.Abort()
	}
	return err
}

// ready records the transaction status a ReadyForQuery carries.
func (c *Conn) ready(payload []byte) error {
	if len(payload) != 1 {
		return c.fail(fmt.Errorf("pgwire: malformed ReadyForQuery"))
	}
	switch payload[0] {
	case 'I', 'T', 'E':
		c.txStatus = payload[0]
		return nil
	}
	return c.fail(fmt.Errorf("pgwire: unknown transaction status %q", payload[0]))
}

// TxStatus reports the transaction status after the last request: 'I' idle,
// 'T' inside a transaction block, 'E' inside a failed one.
func (c *Conn) TxStatus() byte { return c.txStatus }

// SetOpTimeout changes the per-operation deadline; 0 disables it entirely
// (dead peers are still caught by TCP keepalives).
func (c *Conn) SetOpTimeout(d time.Duration) {
	c.opTimeout = d
}

// Parameter returns the latest reported value, such as "server_version".
func (c *Conn) Parameter(name string) string {
	return c.params[name]
}

// Close sends Terminate and closes the connection. It waits at most two
// seconds for a peer to read the message.
func (c *Conn) Close() error {
	return c.closeWithTimeout(2 * time.Second)
}

func (c *Conn) closeWithTimeout(timeout time.Duration) error {
	if c.broken != nil {
		return nil // fail already closed the socket
	}
	c.broken = errClosed
	if c.busy {
		c.Abort()
		return nil
	}
	c.conn.SetDeadline(time.Now().Add(timeout))
	c.send('X', nil)
	c.w.Flush()
	return c.conn.Close()
}
