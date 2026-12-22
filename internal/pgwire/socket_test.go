package pgwire

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSocketURL(t *testing.T) {
	for _, dsn := range []string{
		"postgresql://alice@/shop?host=/run/postgresql&port=5544",
		"postgres://alice@/shop?host=%2Frun%2Fpostgresql%2F&port=5544&sslmode=disable",
	} {
		cfg, err := ParseURL(dsn)
		if err != nil || cfg.network() != "unix" || cfg.Address() != "/run/postgresql/.s.PGSQL.5544" || cfg.SSLMode != "disable" {
			t.Errorf("socket target: %v %v", cfg, err)
		}
	}
	cfg, err := ParseURL("postgres://alice@/db?host=::1&port=1234")
	if err != nil || cfg.network() != "tcp" || cfg.Address() != "[::1]:1234" {
		t.Fatalf("TCP target: %v %v", cfg, err)
	}
	for _, part := range []string{"db/shop?host=/run", "/db?host=./socket", "/db?host=/run&port=0", "/db?host=/run&port=abc", "/db?host=/run&host=localhost", "/db?host=/run&sslmode=verify-full", "/db?host=/run&sslmode=require", "/db?host=/run&sslrootcert=/ca.pem", "/db?host=/run&sslmode=disable&sslmode=verify-ca", "/db?host=/run%00fake", "/db?host=/run&hostaddr=127.0.0.1"} {
		if _, err := ParseURL("postgres://alice:top-secret@" + part); err == nil || strings.Contains(err.Error(), "top-secret") {
			t.Errorf("expected a safe error for %s", part)
		}
	}
}

func TestUnixStartupAndCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix sockets")
	}
	dir := t.TempDir()
	cfg, err := ParseURL("postgres://usr@/store?host=" + url.QueryEscape(dir))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Address() != filepath.Join(dir, ".s.PGSQL.5432") {
		t.Fatal(cfg.Address())
	}
	l, err := net.Listen("unix", cfg.Address())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	outcome := make(chan error, 1)
	go func() {
		c, err := Dial(ctx, cfg)
		if err == nil {
			defer c.Close()
			err = c.Cancel(ctx)
		}
		outcome <- err
	}()
	_ = l.(*net.UnixListener).SetDeadline(time.Now().Add(3 * time.Second))
	frame := func() (net.Conn, []byte) {
		t.Helper()
		raw, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
		var header [4]byte
		if _, err = io.ReadFull(raw, header[:]); err != nil {
			t.Fatal(err)
		}
		n := binary.BigEndian.Uint32(header[:])
		if n > 1024 || n < 8 {
			t.Fatal(n)
		}
		data := make([]byte, n-4)
		if _, err = io.ReadFull(raw, data); err != nil {
			t.Fatal(err)
		}
		return raw, data
	}
	first, msg := frame()
	if binary.BigEndian.Uint32(msg) != 196608 {
		t.Fatal("missing startup")
	}
	if _, err = first.Write([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 0, 'K', 0, 0, 0, 12, 0, 0, 0, 3, 0, 0, 0, 7, 'Z', 0, 0, 0, 5, 'I'}); err != nil {
		t.Fatal(err)
	}
	second, msg := frame()
	if len(msg) != 12 || binary.BigEndian.Uint32(msg) != 80877102 || binary.BigEndian.Uint32(msg[4:]) != 3 || binary.BigEndian.Uint32(msg[8:]) != 7 {
		t.Fatal("missing cancel")
	}
	second.Close()
	if err := <-outcome; err != nil {
		t.Fatal(err)
	}
}
