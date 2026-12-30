//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pgwire

import (
	"net"
	"syscall"
)

// Peeking at a nonblocking socket detects an idle disconnect before a
// statement can be written. Unknown transports use protocol state alone.
func socketIdle(socket net.Conn) bool {
	c, ok := socket.(syscall.Conn)
	if !ok {
		return true
	}
	fd, err := c.SyscallConn()
	if err != nil {
		return false
	}
	idle := false
	err = fd.Control(func(fd uintptr) {
		var buf [1]byte
		_, _, err := syscall.Recvfrom(int(fd), buf[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		idle = err == syscall.EAGAIN || err == syscall.EWOULDBLOCK
	})
	return err == nil && idle
}
