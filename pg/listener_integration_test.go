//go:build integration

package pg_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

func listenerConnector(t *testing.T) (*pg.Connector, string) {
	t.Helper()
	cfg, err := pg.ParseConfig(databaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("listen_%d", time.Now().UnixNano())
	cfg.RuntimeParams["application_name"] = name
	c, err := pg.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, name
}

func stopListener(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	var stopped bool
	err := db.QueryRowContext(t.Context(), "SELECT pg_terminate_backend(pid,2000) FROM pg_stat_activity WHERE application_name=$1", name).Scan(&stopped)
	if err != nil || !stopped {
		t.Fatal(stopped, err)
	}
}

func receive(t *testing.T, l *pg.Listener) pg.Notification {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n, err := l.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIntegrationListener(t *testing.T) {
	c, name := listenerConnector(t)
	db := database(t)
	a, b := name+"\" x", name+"_b"
	start, cancelStart := context.WithCancel(t.Context())
	defer cancelStart()
	l, err := c.NewListenerContext(start, a, b)
	if err != nil {
		t.Fatal(err)
	}
	// From here on the start context must not reach the listener, not even
	// when it reconnects below.
	cancelStart()
	defer l.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, "SELECT pg_notify($1,$2)", a, "rolled back")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run(t, tx, "SELECT pg_notify($1,$2)", a, "arrived")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := l.Receive(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	n := receive(t, l)
	if n.PID == 0 || n.Channel != a || n.Payload != "arrived" || n.Dropped != 0 || n.Reconnected {
		t.Fatal(n)
	}
	stopListener(t, db, name)
	if gap := receive(t, l); !gap.Reconnected || gap.Channel != "" {
		t.Fatal(gap)
	}
	for _, ch := range []string{a, b} {
		run(t, db, "SELECT pg_notify($1,$2)", ch, "restored")
		n := receive(t, l)
		if n.Channel != ch || n.Payload != "restored" || n.Reconnected {
			t.Fatal(n)
		}
	}
	done := make(chan error, 1)
	go func() { _, err := l.Receive(t.Context()); done <- err }()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, pg.ErrListenerClosed) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked Receive after Close")
	}
}

func TestIntegrationQueueWake(t *testing.T) {
	c, name := listenerConnector(t)
	db := database(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	wakes := make(chan struct{}, 8)
	go func() { done <- c.Listen(ctx, name, func() { wakes <- struct{}{} }) }()
	wait := func() {
		t.Helper()
		select {
		case <-wakes:
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("missing wake")
		}
	}
	wait()
	run(t, db, "SELECT pg_notify($1,'')", name)
	wait()
	stopListener(t, db, name)
	wait()
	run(t, db, "SELECT pg_notify($1,'')", name)
	wait()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not stop")
	}
}
