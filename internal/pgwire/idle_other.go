//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package pgwire

import "net"

// Rely on ReadyForQuery on platforms without nonblocking MSG_PEEK.
func idleProbe(net.Conn) func() bool { return func() bool { return true } }
