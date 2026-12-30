package pgwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func description(name string, oid int32) []byte {
	var b writeBuf
	b.int16(1)
	b.cstring(name)
	b.int32(0)
	b.int16(0)
	b.int32(oid)
	b.int16(-1)
	b.int32(-1)
	b.int16(0)
	return b
}

func testRow(s string) []byte {
	var b writeBuf
	b.int16(1)
	b.int32(int32(len(s)))
	b.bytes([]byte(s))
	return b
}

func expect(s *Conn, types string) error {
	for i := range types {
		typ, _, err := s.recv()
		if err != nil {
			return err
		}
		if typ != types[i] {
			return fmt.Errorf("message %d is %q, want %q", i, typ, types[i])
		}
	}
	return nil
}

func TestFreshResultColumns(t *testing.T) {
	var c Conn
	frame := description("v", 23)
	first, err := c.resultColumns(frame)
	if err != nil || len(first) != 1 || first[0].Name != "v" || first[0].TypeOID != 23 {
		t.Fatal(first, err)
	}
	// A new message can occupy the same input buffer as its predecessor.
	copy(frame, description("w", 25))
	next, err := c.resultColumns(frame)
	if err != nil || len(next) != 1 || next[0].Name != "w" || next[0].TypeOID != 25 || first[0].TypeOID != 23 {
		t.Fatal(first, next, err)
	}
	again, err := c.resultColumns(bytes.Clone(frame))
	if err != nil || !reflect.DeepEqual(again, next) {
		t.Fatal(again, err)
	}
	frame[len(frame)-1] = 1
	if _, err := c.resultColumns(frame); err == nil {
		t.Fatal("accepted a changed result format")
	}
	large := description(strings.Repeat("x", 1024), 23)
	if _, err := c.resultColumns(large); err != nil || len(c.description) > len(c.frame.small) {
		t.Fatal("large description", err)
	}
}

func TestBindStream(t *testing.T) {
	c, s := pipeConns(t)
	var notices []string
	c.opts.OnNotice = func(e *ServerError) { notices = append(notices, e.Message) }
	done := make(chan error, 1)
	go func() {
		if err := expect(s, "PDS"); err != nil {
			done <- err
			return
		}
		s.send('1', nil)
		s.send('S', []byte("TimeZone\x00UTC\x00"))
		s.send('t', []byte{0, 2, 0, 0, 0, 25, 0, 0, 0, 25})
		s.send('T', description("v", 25))
		s.sendFlush('Z', []byte{'I'})
		typ, body, err := s.recv()
		want := []byte{0, 0, 0, 0, 0, 2, 255, 255, 255, 255, 0, 0, 0, 0, 0, 0}
		if typ != 'B' || err != nil || !bytes.Equal(body, want) {
			done <- fmt.Errorf("bind %q %x %v", typ, body, err)
			return
		}
		if err := expect(s, "DECCS"); err != nil {
			done <- err
			return
		}
		s.send('2', nil)
		s.sendFlush('T', description("v", 25))
		s.send('N', []byte("SNOTICE\x00C00000\x00Mhello\x00\x00"))
		s.send('D', testRow(""))
		s.send('D', []byte{0, 1, 255, 255, 255, 255})
		s.send('S', []byte("TimeZone\x00Europe/Kyiv\x00"))
		s.send('C', []byte("SELECT 2\x00"))
		s.send('3', nil)
		s.send('3', nil)
		done <- s.sendFlush('Z', []byte{'T'})
	}()
	st, err := c.Describe("SELECT coalesce($1::text,$2::text) AS v")
	if err != nil || !reflect.DeepEqual(st.ParamOIDs, []uint32{25, 25}) || c.Parameter("TimeZone") != "UTC" {
		t.Fatal(st, err)
	}
	rows, err := c.Bind(t.Context(), st, [][]byte{nil, {}})
	if err != nil || c.Ready() || rows.Columns()[0].Name != "v" {
		t.Fatal(err)
	}
	if _, err := c.Simple(t.Context(), "select 2"); err == nil {
		t.Fatal("a second exchange took ownership")
	}
	p, err := rows.Next()
	if err != nil || len(p) != 1 || p[0] == nil || len(p[0]) != 0 {
		t.Fatal(p, err)
	}
	p, err = rows.Next()
	if err != nil || p[0] != nil {
		t.Fatal(p, err)
	}
	if _, err = rows.Next(); err != io.EOF || !c.Ready() || c.TxStatus() != 'T' || rows.Tag() != "SELECT 2" {
		t.Fatal(rows.Tag(), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.Parameter("TimeZone") != "Europe/Kyiv" || strings.Join(notices, ",") != "hello" {
		t.Fatal(c.params, notices)
	}
}

func TestStreamCloseAndNextResult(t *testing.T) {
	c, s := pipeConns(t)
	go func() {
		s.recv()
		for _, name := range []string{"a", "b", "c"} {
			s.send('T', description(name, 25))
			s.send('D', testRow(name))
			s.send('C', []byte("SELECT 1\x00"))
		}
		s.sendFlush('Z', []byte{'I'})
		s.recv()
		s.send('C', []byte("UPDATE 3\x00"))
		s.sendFlush('Z', []byte{'I'})
	}()
	stream, err := c.Simple(t.Context(), "SELECT 'a'; SELECT 'b'; SELECT 'c'")
	if err != nil || stream.Columns()[0].Name != "a" {
		t.Fatal(err)
	}
	if err := stream.NextResultSet(); err != nil {
		t.Fatal(err)
	}
	if p, err := stream.Next(); err != nil || string(p[0]) != "b" {
		t.Fatal(p, err)
	}
	if _, err := stream.Next(); err != io.EOF || !stream.HasNextResultSet() || stream.Columns()[0].Name != "b" {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil || !c.Ready() {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := c.Simple(t.Context(), "UPDATE t SET a=1")
	if err != nil || next.Tag() != "UPDATE 3" {
		t.Fatal(err)
	}
}

func TestBrokenExchange(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  byte
		data []byte
	}{
		{"missing command", 'Z', []byte{'I'}},
		{"truncated error", 'E', []byte("SERROR\x00C23505\x00M")},
		{"negative count", 'T', []byte{255, 255}},
		{"malformed status", 'S', []byte("k\x00v")},
		{"extra bytes", 'I', []byte{0}},
		{"row without columns", 'D', testRow("x")},
		{"unexpected message", '?', nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := pipeConns(t)
			go func() {
				s.recv()
				s.sendFlush(tc.typ, tc.data)
				s.conn.Close()
			}()
			_, err := c.Simple(t.Context(), "SELECT 1")
			if !errors.Is(err, ErrOutcomeUnknown) || c.Ready() || c.usable() == nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCatalogRequiresRowDescription(t *testing.T) {
	c, s := pipeConns(t)
	go func() {
		s.recv()
		s.send('D', testRow("x"))
		s.send('C', []byte("SELECT 1\x00"))
		s.sendFlush('Z', []byte{'I'})
	}()
	if _, err := c.Query("SELECT 'x'"); err == nil || c.Ready() {
		t.Fatal("accepted an undescribed catalog row")
	}
}

func TestLostResponses(t *testing.T) {
	for _, typ := range []string{"PDS", "Q", "BDECCS"} {
		t.Run(typ, func(t *testing.T) {
			c, s := pipeConns(t)
			go func() { expect(s, typ); s.conn.Close() }()
			var err error
			switch typ {
			case "PDS":
				_, err = c.Describe("SELECT 1")
			case "Q":
				_, err = c.Simple(t.Context(), "COMMIT")
			default:
				_, err = c.Bind(t.Context(), &Statement{}, nil)
			}
			if !errors.Is(err, io.EOF) || errors.Is(err, ErrOutcomeUnknown) != (typ != "PDS") || c.Ready() {
				t.Fatal(err)
			}
		})
	}
}

func TestErrorFields(t *testing.T) {
	payload := []byte("Serror\x00VERROR\x00C23505\x00Mbad\x00Dduplicate\x00Hfix\x00P1\x00p2\x00qsql\x00Wwhere\x00sschema\x00ttable\x00ccolumn\x00dtype\x00nkey\x00Ffile\x00L9\x00Rroutine\x00?future\x00\x00")
	e := parseServerError(payload)
	want := ServerError{"error", "ERROR", "23505", "bad", "duplicate", "fix", "1", "2", "sql", "where", "schema", "table", "column", "type", "key", "file", "9", "routine"}
	if e == nil || *e != want || e.SQLState() != "23505" {
		t.Fatalf("%+v", e)
	}
	for i := range payload {
		if parseServerError(payload[:i]) != nil {
			t.Fatalf("accepted truncation at %d", i)
		}
	}
}

func TestPreflightAndDrainLimits(t *testing.T) {
	c, s := pipeConns(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Simple(ctx, "SELECT 1"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	if _, err := c.Describe("SELECT 1\x00"); err == nil {
		t.Fatal("accepted NUL")
	}
	if _, err := c.Bind(t.Context(), &Statement{}, [][]byte{{}}); err == nil {
		t.Fatal("accepted extra argument")
	}
	if _, err := bindMessage(make([][]byte, 65536)); err == nil {
		t.Fatal("parameter count overflow")
	}
	go func() {
		s.recv()
		s.sendFlush('T', description("v", 25))
		s.sendFlush('D', testRow("oversize"))
	}()
	stream, err := c.Simple(t.Context(), "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	stream.x.drainUntil = time.Now().Add(time.Second)
	stream.x.remaining = 4
	if err := stream.Close(); !errors.Is(err, ErrOutcomeUnknown) || c.Ready() {
		t.Fatal(err)
	}
}

func FuzzBackendMessage(f *testing.F) {
	for typ, payload := range map[byte][]byte{
		'D': testRow("x"), 'T': description("v", 25), 'S': []byte("x\x00y\x00"),
		'E': []byte("SERROR\x00C23505\x00Mbad\x00\x00"), 'A': {0, 0, 0, 1, 'x', 0, 0},
		't': {0, 1, 0, 0, 0, 23}, 'Z': {'I'},
		'G': {0, 0, 1, 0, 0}, 'H': {1, 0, 1, 0, 1},
	} {
		f.Add(typ, payload)
	}
	f.Fuzz(func(t *testing.T, typ byte, p []byte) {
		if len(p) > 1<<16 {
			t.Skip()
		}
		var reader frameReader
		_, _, _ = reader.read(bytes.NewReader(p), 1<<16)
		frame := binary.BigEndian.AppendUint32([]byte{typ}, uint32(4+len(p)))
		tag, body, err := reader.read(bytes.NewReader(append(frame, p...)), 1<<16)
		if err != nil || tag != typ || !bytes.Equal(body, p) {
			t.Fatal(err)
		}
		switch typ {
		case 'D':
			row, err := dataRow(body, nil)
			if err == nil {
				values, _, err := parseDataRow(body)
				if err != nil || len(values) != len(row) {
					t.Fatal(err)
				}
				for i, v := range values {
					if v.Valid != (row[i] != nil) || v.S != string(row[i]) {
						t.Fatal(i)
					}
				}
			}
		case 'T':
			_, _ = rowDescription(body)
		case 't':
			_, _ = parameterDescription(body)
		case 'G', 'H':
			_ = copyDescription(body)
		case 'E':
			if e := parseServerError(body); e != nil {
				_ = e.Error()
			}
		default:
			_, _ = new(Conn).async(typ, body)
		}
	})
}

func TestServerReportsUncertainOutcome(t *testing.T) {
	for _, code := range []string{"40003", "08007"} {
		t.Run(code, func(t *testing.T) {
			c, s := pipeConns(t)
			go func() {
				s.recv()
				s.sendFlush('E', []byte("SERROR\x00C"+code+"\x00Munknown\x00\x00"))
			}()
			_, err := c.Simple(t.Context(), "COMMIT")
			var se *ServerError
			if !errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &se) || se.Code != code || c.Ready() {
				t.Fatal(err)
			}
		})
	}
}

func TestDrainChecksLengthBeforeBody(t *testing.T) {
	c, s := pipeConns(t)
	go func() {
		s.recv()
		s.sendFlush('T', description("x", 25))
		// Only send the header. The client must decline the announced body.
		s.conn.Write([]byte{'D', 0, 0, 1, 0})
	}()
	stream, err := c.Simple(t.Context(), "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	stream.x.drainUntil = time.Now().Add(time.Second)
	stream.x.remaining = 16
	if err := stream.Close(); err == nil || !strings.Contains(err.Error(), "message length") || c.Ready() {
		t.Fatal(err)
	}
}
