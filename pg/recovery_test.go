package pg_test

import (
	"bytes"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/goloop/pgc/pg"
)

func (b *backend) namedBatch(c net.Conn) string {
	b.t.Helper()
	name, _, ok := bytes.Cut(b.packet(c, 'P'), []byte{0})
	if !ok || len(name) == 0 {
		b.t.Fatal("expected named statement")
	}
	for _, msg := range []byte("BDES") {
		b.packet(c, msg)
	}
	return string(name)
}

func (b *backend) acknowledgeBatch(c net.Conn) {
	b.send(c, '1', "")
	b.send(c, '2', "")
	b.send(c, 't', "\x00\x01\x00\x00\x00\x17")
	b.send(c, 'n', "")
	b.result(c, "INSERT 0 1", "I")
}

func (b *backend) closeStatement(c net.Conn, name string) {
	b.t.Helper()
	if p := b.packet(c, 'C'); string(p) != "S"+name+"\x00" {
		b.t.Fatalf("unexpected close %q", p)
	}
	b.packet(c, 'S')
	b.send(c, '3', "")
	b.send(c, 'Z', "I")
}

func TestBindFailureReplay(t *testing.T) {
	const q = "INSERT INTO app.events VALUES($1::int)"
	const lookup = "SERROR\x00C26000\x00Mmissing\x00RFetchPreparedStatement\x00"
	const revalidate = "SERROR\x00C0A000\x00Mchanged result\x00RRevalidateCachedQuery\x00"
	for _, tc := range []struct {
		name, diagnostic, code string
		bound, retry           bool
	}{
		{"missing", lookup, "", false, true},
		{"fresh-fails", lookup, "26000", false, true},
		{"during-execute", lookup, "26000", true, false},
		{"no-origin", "SERROR\x00C26000\x00Mmissing\x00", "26000", false, false},
		{"nested", lookup + "Wwhile calling function\x00", "26000", false, false},
		{"missing-other-source", lookup + "Fother.c\x00", "26000", false, false},
		{"changed-type", "SERROR\x00C42804\x00Mchanged type\x00", "42804", false, false},
		{"result", revalidate, "", false, true},
		{"result-during-execute", revalidate, "0A000", true, false},
		{"result-nested", revalidate + "Wfunction call\x00", "0A000", false, false},
		{"result-inner-query", revalidate + "qselect 1\x00", "0A000", false, false},
		{"result-other-source", revalidate + "Fother.c\x00", "0A000", false, false},
		{"unsupported", "SERROR\x00C0A000\x00Mchanged result\x00", "0A000", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := scripted(t)
			done := make(chan error, 1)
			exec := func() { _, err := b.db.ExecContext(t.Context(), q, 1); done <- err }
			go exec()
			c := b.startup()
			name := b.namedBatch(c)
			b.acknowledgeBatch(c)
			if err := b.wait(done); err != nil {
				t.Fatal(err)
			}

			go exec()
			for _, msg := range []byte("BES") {
				b.packet(c, msg)
			}
			if tc.bound {
				b.send(c, '2', "")
			}
			b.send(c, 'E', tc.diagnostic+"\x00")
			b.send(c, 'Z', "I")
			if tc.retry {
				replacement := b.namedBatch(c)
				if replacement == name {
					t.Fatal("name reused")
				}
				if tc.code == "" {
					b.acknowledgeBatch(c)
					if tc.diagnostic == revalidate {
						b.closeStatement(c, name)
					}
				} else {
					b.send(c, '1', "")
					b.send(c, 'E', tc.diagnostic+"\x00")
					b.send(c, 'Z', "I")
					b.closeStatement(c, replacement)
				}
			} else {
				b.closeStatement(c, name)
			}
			err := b.wait(done)
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var se *pg.Error
			if !errors.As(err, &se) || se.Code != tc.code || errors.Is(err, driver.ErrBadConn) || errors.Is(err, pg.ErrOutcomeUnknown) {
				t.Fatal(err)
			}
			// A failed dispatch must have removed the cached name.
			go exec()
			if next := b.namedBatch(c); next == name {
				t.Fatal("stale plan retained")
			}
			b.acknowledgeBatch(c)
			if err := b.wait(done); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInterruptedBinding(t *testing.T) {
	const q = "INSERT INTO payloads VALUES ($1)"
	for _, phase := range []string{"describe", "lookup", "execute", "server-error"} {
		t.Run(phase, func(t *testing.T) {
			b := scriptedMode(t, true)
			done := make(chan error, 1)
			go func() { _, err := b.db.ExecContext(t.Context(), q, []byte{0, 1}); done <- err }()
			c := b.startup()
			b.parseForBind(c, q)
			switch phase {
			case "server-error":
				// A parse error has no ReadyForQuery until the driver
				// finishes the outstanding Flush with a Sync.
				b.send(c, 'E', "SERROR\x00C42P01\x00Mno such table\x00\x00")
				b.packet(c, 'S')
				b.send(c, 'Z', "I")
				var se *pg.Error
				if err := b.wait(done); !errors.As(err, &se) || se.Code != "42P01" || errors.Is(err, pg.ErrOutcomeUnknown) {
					t.Fatal(err)
				}
				go func() { done <- b.db.PingContext(t.Context()) }()
				b.query(c, "SELECT 1")
				b.result(c, "SELECT 1", "I")
				if err := b.wait(done); err != nil {
					t.Fatal(err)
				}
				return
			case "lookup":
				b.describeInput(c, 65536)
				for _, msg := range []byte("PBEPDH") {
					b.packet(c, msg)
				}
			case "execute":
				b.describeInput(c, 17)
				for _, msg := range []byte("BES") {
					b.packet(c, msg)
				}
				b.send(c, '2', "")
			}
			c.Close()
			b.listener.Close()
			err := b.wait(done)
			if errors.Is(err, driver.ErrBadConn) || !errors.Is(err, io.EOF) || errors.Is(err, pg.ErrOutcomeUnknown) != (phase == "execute") {
				t.Fatal(err)
			}
		})
	}
}

func TestTerminationDuringBindRecovery(t *testing.T) {
	b := scripted(t)
	done := make(chan error, 1)
	exec := func() {
		_, err := b.db.ExecContext(t.Context(), "INSERT INTO events VALUES ($1)", 1)
		done <- err
	}
	go exec()
	c := b.startup()
	b.namedBatch(c)
	b.acknowledgeBatch(c)
	if err := b.wait(done); err != nil {
		t.Fatal(err)
	}
	go exec()
	for _, kind := range []byte("BES") {
		b.packet(c, kind)
	}
	b.send(c, 'E', "SERROR\x00C0A000\x00Mchanged result\x00RRevalidateCachedQuery\x00\x00")
	b.send(c, 'E', "SFATAL\x00C57P01\x00Mterminated\x00\x00")
	c.Close()
	err := b.wait(done)
	var se *pg.Error
	if !errors.As(err, &se) || se.Code != "57P01" || !strings.Contains(err.Error(), "0A000") ||
		errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) || b.db.Stats().Idle != 0 {
		t.Fatal(err)
	}
	go func() { done <- b.db.PingContext(t.Context()) }()
	c = b.startup()
	b.query(c, "SELECT 1")
	b.result(c, "SELECT 1", "I")
	if err := b.wait(done); err != nil {
		t.Fatal(err)
	}
}
