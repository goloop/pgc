package pgwire

import "crypto/tls"

// Idle reports whether a synchronized session appears idle. A queued error,
// closed socket or unexpected unread data makes it unsuitable for a new
// borrower. This probe never writes to the server.
func (c *Conn) Idle() bool {
	if !c.Ready() || c.txStatus != 'I' || c.r.Buffered() != 0 {
		return false
	}
	socket := c.conn
	if secured, ok := socket.(*tls.Conn); ok {
		socket = secured.NetConn()
	}
	return socketIdle(socket)
}
