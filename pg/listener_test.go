package pg

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestListenerLimits(t *testing.T) {
	l := &Listener{ready: make(chan struct{}, 1), done: make(chan struct{})}
	l.enqueue(Notification{Reconnected: true})
	for i := range 2 * notificationLimit {
		l.enqueue(Notification{PID: int32(i), Channel: "next"})
	}
	for i := range notificationLimit {
		n, err := l.Receive(t.Context())
		if err != nil || n.PID != int32(i+notificationLimit) || (i == 0) != (n.Reconnected && n.Dropped == notificationLimit) {
			t.Fatal(i, n, err)
		}
	}
	l.enqueue(Notification{Channel: "a", Payload: strings.Repeat("x", notificationBytes-1)})
	l.enqueue(Notification{Channel: "b"})
	n, err := l.Receive(t.Context())
	if err != nil || n.Channel != "b" || n.Dropped != 1 || l.bytes != 0 {
		t.Fatal(n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = l.Receive(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestListenScript(t *testing.T) {
	for _, ch := range [][]string{nil, {""}, {"a\x00b"}, {strings.Repeat("я", 32)}, {"\xff"}} {
		if _, err := listenScript(ch); err == nil {
			t.Fatal(ch)
		}
	}
	got, err := listenScript([]string{"a\";", "a\";", "b"})
	if err != nil || got != "LISTEN \"a\"\";\";LISTEN \"b\";" {
		t.Fatal(got, err)
	}
	c, err := NewConnector(Config{User: "sample", ProxyMode: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewListener("q"); err == nil {
		t.Fatal("listener allowed in proxy mode")
	}
	if err := c.Listen(t.Context(), "q", nil); err == nil {
		t.Fatal("nil callback")
	}
}

func TestNewListenerContextStopsStartup(t *testing.T) {
	// The server accepts the connection and never answers.
	srv, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	addr := srv.Addr().(*net.TCPAddr)
	c, err := NewConnector(Config{Host: "127.0.0.1", Port: uint16(addr.Port), User: "sample", SSLMode: "disable"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := c.NewListenerContext(ctx, "q"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatal("startup ignored the context for", took)
	}
}
