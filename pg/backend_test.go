package pg_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

// The test goroutine drives the protocol. Only the ordinary database/sql
// client runs concurrently, so a bad frame fails at its exact script step.
type backend struct {
	t        *testing.T
	listener *net.TCPListener
	db       *sql.DB
}

func scripted(t *testing.T) *backend {
	return scriptedMode(t, false)
}

func scriptedMode(t *testing.T, conservative bool) *backend {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	db, err := pg.OpenDB(pg.Config{
		ConservativePlans: conservative,
		Host:              "127.0.0.1", Port: uint16(l.Addr().(*net.TCPAddr).Port),
		User: "test", Password: "test", SSLMode: "disable", ConnectTimeout: 3 * time.Second,
		RuntimeParams: map[string]string{"application_name": "probe"},
	})
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return &backend{t, l, db}
}

func (b *backend) accept() (net.Conn, []byte) {
	b.t.Helper()
	b.listener.SetDeadline(time.Now().Add(5 * time.Second))
	c, err := b.listener.Accept()
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	return c, b.packet(c, 0)
}

func (b *backend) packet(c net.Conn, want byte) []byte {
	b.t.Helper()
	var hdr [5]byte
	start := 0
	if want == 0 {
		start = 1
	}
	if _, err := io.ReadFull(c, hdr[start:]); err != nil {
		b.t.Fatal(err)
	}
	if hdr[0] != want {
		b.t.Fatalf("got frame %q, want %q", hdr[0], want)
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n < 4 || n > 65536 {
		b.t.Fatalf("invalid frame length %d", n)
	}
	p := make([]byte, n-4)
	if _, err := io.ReadFull(c, p); err != nil {
		b.t.Fatal(err)
	}
	return p
}

func (b *backend) send(c net.Conn, typ byte, p string) {
	b.t.Helper()
	frame := binary.BigEndian.AppendUint32([]byte{typ}, uint32(len(p)+4))
	if _, err := c.Write(append(frame, p...)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *backend) startup() net.Conn {
	b.t.Helper()
	c, p := b.accept()
	if len(p) < 4 || binary.BigEndian.Uint32(p) != 196608 ||
		!bytes.Contains(p, []byte("application_name\x00probe\x00")) || !bytes.Contains(p, []byte("client_encoding\x00UTF8\x00")) {
		b.t.Fatal("wrong startup packet")
	}
	b.send(c, 'R', "\x00\x00\x00\x00")
	b.send(c, 'K', "\x00\x00\x00\x0b\x00\x00\x00\x17")
	b.send(c, 'Z', "I")
	return c
}

func (b *backend) query(c net.Conn, want string) {
	b.t.Helper()
	if got := string(b.packet(c, 'Q')); got != want+"\x00" {
		b.t.Fatalf("got query %q, want %q", got, want)
	}
}

func (b *backend) result(c net.Conn, tag, status string) {
	b.t.Helper()
	b.send(c, 'C', tag+"\x00")
	b.send(c, 'Z', status)
}

func (b *backend) wait(done <-chan error) error {
	b.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(4 * time.Second):
		b.t.Fatal("client did not return")
		return nil
	}
}

func TestLostAcknowledgement(t *testing.T) {
	for _, op := range []string{"write", "execute", "commit", "partial", "before-ready"} {
		t.Run(op, func(t *testing.T) {
			b := scriptedMode(t, op != "execute")
			done := make(chan error, 1)
			ctx := t.Context()
			go func() {
				var err error
				switch op {
				case "commit":
					var tx *sql.Tx
					tx, err = b.db.BeginTx(ctx, nil)
					if err == nil {
						err = tx.Commit()
					}
				case "execute":
					_, err = b.db.ExecContext(ctx, "INSERT INTO t VALUES ($1)", "data;--")
				default:
					_, err = b.db.ExecContext(ctx, "UPDATE t SET n=n+1")
				}
				done <- err
			}()
			c := b.startup()
			switch op {
			case "commit":
				b.query(c, "BEGIN")
				b.result(c, "BEGIN", "T")
				b.query(c, "COMMIT")
			case "execute":
				p := b.packet(c, 'P')
				if !bytes.Contains(p, []byte("$1")) || bytes.Contains(p, []byte("data")) {
					t.Fatal("invalid Parse")
				}
				if !bytes.Contains(b.packet(c, 'B'), []byte("data;--")) {
					t.Fatal("missing Bind value")
				}
				for _, tag := range []byte("DES") {
					b.packet(c, tag)
				}
			default:
				b.query(c, "UPDATE t SET n=n+1")
				switch op {
				case "partial":
					c.Write([]byte{'C', 0, 0, 0, 13, 'U', 'P'})
				case "before-ready":
					b.send(c, 'C', "UPDATE 1\x00")
				}
			}
			c.Close()
			// A replay would connect again and lose the original EOF.
			b.listener.Close()
			err := b.wait(done)
			if !errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) ||
				!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("lost response classified as %v", err)
			}
		})
	}
}

func TestCancelJoinsSideConnection(t *testing.T) {
	for _, ack := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancelled", false: "late"}[ack], func(t *testing.T) {
			b := scriptedMode(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := b.db.ExecContext(ctx, "SELECT slow()"); done <- err }()
			c := b.startup()
			b.query(c, "SELECT slow()")
			cancel()
			side, key := b.accept()
			if len(key) != 12 || binary.BigEndian.Uint32(key) != 80877102 || binary.BigEndian.Uint32(key[4:]) != 11 || binary.BigEndian.Uint32(key[8:]) != 23 {
				t.Fatalf("bad cancellation request %x", key)
			}
			if ack {
				b.send(c, 'E', "SERROR\x00C57014\x00Mcancelled\x00\x00")
				b.send(c, 'Z', "I")
			} else {
				b.result(c, "SELECT 1", "I")
			}
			select {
			case err := <-done:
				t.Fatalf("client returned before side connection closed: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			side.Close()
			err := b.wait(done)
			var se *pg.Error
			if ack {
				if !errors.Is(err, context.Canceled) || !errors.As(err, &se) || se.Code != "57014" || errors.Is(err, pg.ErrOutcomeUnknown) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatalf("lost a completed command: %v", err)
			}
			go func() { done <- b.db.PingContext(t.Context()) }()
			if !ack {
				c = b.startup()
			}
			b.query(c, "SELECT 1")
			b.result(c, "SELECT 1", "I")
			if err := b.wait(done); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRowsCloseStalledFrame(t *testing.T) {
	b := scriptedMode(t, true)
	opened := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		rows, err := b.db.QueryContext(t.Context(), "SELECT n FROM t")
		if err == nil {
			close(opened)
			err = rows.Close()
		}
		done <- err
	}()
	c := b.startup()
	b.query(c, "SELECT n FROM t")
	b.send(c, 'T', "\x00\x01n\x00"+string(make([]byte, 6))+"\x00\x00\x00\x17\x00\x04\xff\xff\xff\xff\x00\x00")
	select {
	case <-opened:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("query buffered results before returning")
	}
	c.Write([]byte{'D', 0, 0, 0, 11, 0, 1})
	if err := b.wait(done); !errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	if b.db.Stats().Idle != 0 {
		t.Fatal("incomplete response returned to pool")
	}
}

func TestBatchedExecutionAndIdleReuse(t *testing.T) {
	b := scripted(t)
	done := make(chan error, 1)
	query := "SELECT $1::pg_catalog.int4"
	go func() {
		for i := 1; i <= 2; i++ {
			var got int
			if err := b.db.QueryRowContext(t.Context(), query, i).Scan(&got); err != nil {
				done <- err
				return
			}
			if got != i {
				done <- errors.New("wrong row")
				return
			}
		}
		done <- nil
	}()
	c := b.startup()
	p := b.packet(c, 'P')
	name, sql, ok := bytes.Cut(p, []byte{0})
	if !ok || len(name) == 0 || !bytes.HasPrefix(sql, []byte(query+"\x00")) {
		t.Fatal("wrong named Parse")
	}
	for i := 1; i <= 2; i++ {
		// No replies until Sync. Any reset, redundant Describe or extra
		// request before a cache hit will fail the script.
		bind := b.packet(c, 'B')
		if !bytes.HasPrefix(bind, append([]byte{0}, name...)) {
			t.Fatal("wrong Bind")
		}
		if i == 1 {
			if !bytes.Equal(b.packet(c, 'D'), append(append([]byte{'S'}, name...), 0)) {
				t.Fatal("wrong Describe")
			}
		} else if !bytes.HasSuffix(bind, []byte{0, 1, 0, 1}) {
			t.Fatal("expected binary result")
		}
		b.packet(c, 'E')
		b.packet(c, 'S')
		if i == 1 {
			b.send(c, '1', "")
		}
		b.send(c, '2', "")
		if i == 1 {
			b.send(c, 't', "\x00\x01\x00\x00\x00\x17")
			b.send(c, 'T', "\x00\x01n\x00"+string(make([]byte, 6))+"\x00\x00\x00\x17\x00\x04\xff\xff\xff\xff\x00\x00")
			b.send(c, 'D', "\x00\x01\x00\x00\x00\x011")
		} else {
			b.send(c, 'D', "\x00\x01\x00\x00\x00\x04\x00\x00\x00\x02")
		}
		b.result(c, "SELECT 1", "I")
	}
	if err := b.wait(done); err != nil {
		t.Fatal(err)
	}
}

func TestFailedPlanCleanup(t *testing.T) {
	for _, prepare := range []bool{false, true} {
		b := scripted(t)
		done := make(chan error, 1)
		go func() {
			const q = "SELECT $1::int"
			if prepare {
				_, err := b.db.PrepareContext(t.Context(), q)
				done <- err
			} else {
				_, err := b.db.ExecContext(t.Context(), q, "bad")
				done <- err
			}
		}()
		c := b.startup()
		name, _, ok := bytes.Cut(b.packet(c, 'P'), []byte{0})
		if !ok || len(name) == 0 {
			t.Fatal("missing statement name")
		}
		if prepare {
			b.packet(c, 'D')
		} else {
			for _, msg := range []byte("BDE") {
				b.packet(c, msg)
			}
		}
		b.packet(c, 'S')
		b.send(c, '1', "")
		b.send(c, 'E', "SERROR\x00C22P02\x00Mbad input\x00\x00")
		b.send(c, 'Z', "I")
		if got := b.packet(c, 'C'); string(got) != "S"+string(name)+"\x00" {
			t.Fatalf("closing %q after parsing %q", got, name)
		}
		b.packet(c, 'S')
		b.send(c, '3', "")
		b.send(c, 'Z', "I")
		err := b.wait(done)
		var se *pg.Error
		if !errors.As(err, &se) || se.Code != "22P02" || errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
			t.Fatal(err)
		}
		go func() { done <- b.db.PingContext(t.Context()) }()
		b.query(c, "SELECT 1")
		b.result(c, "SELECT 1", "I")
		if err := b.wait(done); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLostCopyResponse(t *testing.T) {
	for _, from := range []bool{false, true} {
		b := scripted(t)
		done := make(chan error, 1)
		var count int64
		var output bytes.Buffer
		go func() {
			ctx := t.Context()
			conn, err := b.db.Conn(ctx)
			if err == nil {
				if from {
					count, err = pg.CopyFrom(ctx, conn, "COPY cargo FROM STDIN", bytes.NewBufferString("partial\n"))
				} else {
					count, err = pg.CopyTo(ctx, conn, "COPY cargo TO STDOUT", &output)
				}
				conn.Close()
			}
			done <- err
		}()
		c := b.startup()
		for _, msg := range []byte("PBEH") {
			b.packet(c, msg)
		}
		b.send(c, '1', "")
		b.send(c, '2', "")
		if from {
			b.send(c, 'G', "\x00\x00\x01\x00\x00")
			if in := b.packet(c, 'd'); string(in) != "partial\n" {
				t.Fatalf("input %q", in)
			}
			b.packet(c, 'c')
			b.packet(c, 'S')
			b.send(c, 'C', "COPY 1\x00")
		} else {
			b.send(c, 'H', "\x00\x00\x01\x00\x00")
			b.packet(c, 'S')
			b.send(c, 'd', "partial\n")
		}
		c.Close()
		err := b.wait(done)
		if count != 0 || !errors.Is(err, pg.ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
			t.Fatal(count, err)
		}
		if !from && output.String() != "partial\n" {
			t.Fatalf("output %q", output.String())
		}
		go func() { done <- b.db.PingContext(t.Context()) }()
		fresh := b.startup()
		b.query(fresh, "SELECT 1")
		b.result(fresh, "SELECT 1", "I")
		if err := b.wait(done); err != nil {
			t.Fatal(err)
		}
	}
}

func (b *backend) parseForBind(c net.Conn, query string) {
	b.t.Helper()
	if p := b.packet(c, 'P'); string(p) != "\x00"+query+"\x00\x00\x00" {
		b.t.Fatalf("expected fresh unnamed Parse without hints, got %q", p)
	}
	if string(b.packet(c, 'D')) != "S\x00" {
		b.t.Fatal("unexpected description target")
	}
	b.packet(c, 'H')
}

func (b *backend) describeInput(c net.Conn, id uint32) {
	b.send(c, '1', "")
	b.send(c, 't', string(binary.BigEndian.AppendUint32([]byte{0, 1}, id)))
	b.send(c, 'n', "")
}

func TestTypedNamedBatches(t *testing.T) {
	const query = "WITH src AS (SELECT 1) INSERT INTO events(v) SELECT $1 FROM src"
	for _, tc := range []struct {
		name    string
		oid     uint32
		value   any
		encoded string
		binary  bool
	}{
		{"time", 1184, time.Date(2026, 2, 3, 12, 0, 0, 456789999, time.FixedZone("east", 5*3600)), "2026-02-03 07:00:00.456789+00:00:00", false},
		{"bytes", 17, []byte{0, 255}, "\\x00ff", false},
		{"slice", 1007, []int{10, 12}, "{\"10\",\"12\"}", false},
		{"binary-slice", 1009, []string{"entry"}, "entry", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := scripted(t)
			done := make(chan error, 1)
			var c net.Conn
			var name string
			for i := range 3 {
				go func() { _, err := b.db.ExecContext(t.Context(), query, tc.value); done <- err }()
				if i == 0 {
					c = b.startup()
					n, body, ok := bytes.Cut(b.packet(c, 'P'), []byte{0})
					name = string(n)
					if !ok || name == "" || string(body) != query+"\x00\x00\x00" ||
						string(b.packet(c, 'D')) != "S"+name+"\x00" {
						t.Fatal("expected a named Parse and Describe")
					}
					b.packet(c, 'H')
					b.describeInput(c, tc.oid)
				}
				// From the second execution only Bind, Execute and Sync
				// are allowed. The same input format must be used each time.
				prefix := "\x00" + name + "\x00\x00\x00"
				if tc.binary {
					prefix = "\x00" + name + "\x00\x00\x01\x00\x01"
				}
				p := b.packet(c, 'B')
				if !bytes.HasPrefix(p, []byte(prefix)) || !bytes.Contains(p, []byte(tc.encoded)) {
					t.Fatalf("execution %d: bad Bind %q", i, p)
				}
				b.packet(c, 'E')
				b.packet(c, 'S')
				b.send(c, '2', "")
				b.result(c, "INSERT 0 1", "I")
				if err := b.wait(done); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func (b *backend) data(c net.Conn, values ...string) {
	buf := binary.BigEndian.AppendUint16(nil, uint16(len(values)))
	for _, v := range values {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(v)))
		buf = append(buf, v...)
	}
	b.send(c, 'D', string(buf))
}

func TestArrayParameterDescription(t *testing.T) {
	const query = "INSERT INTO paint VALUES ($1::color[])"
	b := scriptedMode(t, true)
	done := make(chan error, 1)
	var c net.Conn
	for _, test := range []struct {
		id, after      uint32
		delim, encoded string
	}{
		{65537, 65537, ",", "{\"red\",\"blue\"}"},
		{65538, 65539, ",", ""},
		{65539, 65539, ";", "{\"red\";\"blue\"}"},
	} {
		go func() {
			_, err := b.db.ExecContext(t.Context(), query, []string{"red", "blue"})
			done <- err
		}()
		if c == nil {
			c = b.startup()
		}
		b.parseForBind(c, query)
		b.describeInput(c, test.id)
		// A catalog lookup replaces the unnamed statement. The new
		// description must agree with the OID used for the lookup.
		if p := b.packet(c, 'P'); p[0] != 0 || !bytes.Contains(p, []byte("pg_catalog.pg_type")) {
			t.Fatal("expected type lookup")
		}
		id := strconv.FormatUint(uint64(test.id), 10)
		if p := b.packet(c, 'B'); !bytes.Contains(p, []byte(id)) {
			t.Fatalf("wrong OID %q", p)
		}
		b.packet(c, 'E')
		b.parseForBind(c, query)
		b.send(c, '1', "")
		b.send(c, '2', "")
		b.data(c, id, "65536", id, test.delim)
		b.send(c, 'C', "SELECT 1\x00")
		b.describeInput(c, test.after)
		if test.id != test.after {
			// No user Bind or Execute may follow a conflicting description.
			b.packet(c, 'S')
			b.send(c, 'Z', "I")
			err := b.wait(done)
			if err == nil || errors.Is(err, driver.ErrBadConn) || errors.Is(err, pg.ErrOutcomeUnknown) {
				t.Fatal(err)
			}
			continue
		}
		if bind := b.packet(c, 'B'); !bytes.Contains(bind, []byte(test.encoded)) {
			t.Fatalf("bad array %q", bind)
		}
		b.packet(c, 'E')
		b.packet(c, 'S')
		b.send(c, '2', "")
		b.result(c, "INSERT 0 1", "I")
		if err := b.wait(done); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListenerRecoveryOrdering(t *testing.T) {
	b := scripted(t)
	cfg := pg.Config{
		Host: "127.0.0.1", Port: uint16(b.listener.Addr().(*net.TCPAddr).Port),
		User: "test", Password: "test", SSLMode: "disable", ConnectTimeout: 3 * time.Second,
		RuntimeParams: map[string]string{"application_name": "probe"},
	}
	connector, err := pg.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var l *pg.Listener
	done := make(chan error, 1)
	go func() {
		var err error
		l, err = connector.NewListener("news", "more")
		done <- err
	}()
	subscribe := func() net.Conn {
		c := b.startup()
		b.query(c, "LISTEN \"news\";LISTEN \"more\";")
		return c
	}
	ready := func(c net.Conn) {
		b.send(c, 'C', "LISTEN\x00")
		b.send(c, 'C', "LISTEN\x00")
		// Delivery can start before the ReadyForQuery following LISTEN.
		b.send(c, 'A', "\x00\x00\x00\x11more\x00early\x00")
		b.send(c, 'Z', "I")
	}
	first := subscribe()
	ready(first)
	if err := b.wait(done); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check := func(want pg.Notification) {
		t.Helper()
		if got, err := l.Receive(ctx); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	event := pg.Notification{PID: 17, Channel: "more", Payload: "early"}
	check(event)
	// Cut a notification in half, then reject the first resubscription.
	if _, err := first.Write([]byte{'A', 0, 0, 0, 30, 0, 0}); err != nil {
		t.Fatal(err)
	}
	first.Close()
	failed := subscribe()
	b.send(failed, 'E', "SERROR\x00C57P03\x00Mnot ready\x00\x00")
	b.send(failed, 'Z', "I")
	ready(subscribe())
	check(pg.Notification{Reconnected: true})
	check(event)
}
