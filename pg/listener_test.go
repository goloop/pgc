package pg

import (
	"context"
	"errors"
	"strings"
	"testing"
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
