package pgwire

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPasswordChallenges(t *testing.T) {
	cfg := Config{User: "alice", Password: "testpass"}
	for _, tc := range []struct {
		challenge []byte
		want      string
	}{
		{[]byte{0, 0, 0, 3}, "testpass\x00"},
		{[]byte{0, 0, 0, 5, 1, 2, 3, 4}, "md5fc32b0cd8d2bd4d16a0949d526173ccb\x00"},
	} {
		c, s := pipeConns(t)
		c.secure = true
		var auth authentication
		done := make(chan error, 1)
		go func() { done <- auth.step(c, cfg, tc.challenge) }()
		s.conn.SetDeadline(time.Now().Add(time.Second))
		typ, msg, err := s.recv()
		if err != nil || typ != 'p' || string(msg) != tc.want {
			t.Fatalf("%q %x %v", typ, msg, err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := auth.step(c, cfg, tc.challenge); err == nil {
			t.Fatal("repeated challenge accepted")
		}
		if err := auth.step(c, cfg, []byte{0, 0, 0, 0}); err != nil || !auth.done {
			t.Fatal(err)
		}
	}
	if !localPeer(&net.UnixAddr{}) || !localPeer(&net.TCPAddr{IP: net.IPv6loopback}) ||
		localPeer(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 10)}) {
		t.Fatal("incorrect local peer classification")
	}
}

func TestRequireBindingRejectsUnboundAuthentication(t *testing.T) {
	c, _ := pipeConns(t)
	for _, body := range [][]byte{
		{0, 0, 0, 0}, {0, 0, 0, 3}, {0, 0, 0, 5, 1, 2, 3, 4},
		[]byte("\x00\x00\x00\x0aSCRAM-SHA-256\x00\x00"),
		[]byte("\x00\x00\x00\x0aSCRAM-SHA-256-PLUS\x00\x00"),
	} {
		var auth authentication
		if err := auth.step(c, Config{ChannelBinding: "require"}, body); err == nil {
			t.Fatalf("accepted %x", body)
		}
	}
}

func TestTLSAndChannelBinding(t *testing.T) {
	ca, key, roots := makeCA(t, "test")
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(4), DNSNames: []string{"db.example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg := Config{
		Host: "db.example", SSLMode: "verify-full", ChannelBinding: "require",
		SSLRootCert: write("ca.pem", roots),
		SSLCert:     write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		SSLKey:      write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	client.SetDeadline(time.Now().Add(3 * time.Second))
	server.SetDeadline(time.Now().Add(3 * time.Second))
	done := make(chan error, 1)
	go func() {
		var req [8]byte
		if _, err := io.ReadFull(server, req[:]); err != nil || binary.BigEndian.Uint32(req[:]) != 8 || binary.BigEndian.Uint32(req[4:]) != 80877103 {
			done <- errors.New("bad SSLRequest")
			return
		}
		server.Write([]byte{'S'})
		s := tls.Server(server, &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
			ClientCAs:    pool, ClientAuth: tls.RequireAndVerifyClientCert,
		})
		done <- s.Handshake()
	}()
	socket, err := negotiateTLS(client, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c := Conn{conn: socket, secure: true}
	offer := func() *readBuf { return &readBuf{b: []byte("SCRAM-SHA-256\x00SCRAM-SHA-256-PLUS\x00\x00")} }
	scram, mech, err := c.selectSCRAM(cfg, offer())
	if err != nil || mech != "SCRAM-SHA-256-PLUS" {
		t.Fatal(mech, err)
	}
	scram.clientFirst()
	final, err := scram.clientFinal([]byte("r=" + scram.clientNonce + "abc,s=c2FsdA==,i=4096"))
	want := sha256.Sum256(der)
	header := append([]byte("p=tls-server-end-point,,"), want[:]...)
	if err != nil || !bytes.HasPrefix(final, []byte("c="+base64.StdEncoding.EncodeToString(header)+",")) {
		t.Fatal("wrong channel binding", err)
	}
	cfg.ChannelBinding = "disable"
	if _, mech, err := c.selectSCRAM(cfg, offer()); err != nil || mech != "SCRAM-SHA-256" {
		t.Fatal(mech, err)
	}
}

func TestTLSRefusal(t *testing.T) {
	for _, mode := range []string{"prefer", "require", "verify-ca", "verify-full"} {
		c, s := pipeConns(t)
		go func() {
			io.CopyN(io.Discard, s.conn, 8)
			s.conn.Write([]byte{'N'})
		}()
		got, err := negotiateTLS(c.conn, Config{SSLMode: mode})
		if (mode == "prefer") != (err == nil && got == c.conn) {
			t.Fatal(mode, err)
		}
	}
}

func TestAllowRetriesOnlyAnAuthorizationRefusal(t *testing.T) {
	for _, code := range []string{"28000", "28P01"} {
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		host, port, _ := net.SplitHostPort(l.Addr().String())
		cfg := Config{Host: host, Port: port, User: "u", Database: "d", SSLMode: "allow"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := DialWithOptions(ctx, cfg, Options{}); done <- err }()
		accept := func() net.Conn {
			l.SetDeadline(time.Now().Add(3 * time.Second))
			s, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			s.SetDeadline(time.Now().Add(3 * time.Second))
			t.Cleanup(func() { s.Close() })
			return s
		}
		s := accept()
		var hdr [4]byte
		if _, err := io.ReadFull(s, hdr[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(io.Discard, s, int64(binary.BigEndian.Uint32(hdr[:]))-4); err != nil {
			t.Fatal(err)
		}
		body := []byte("SFATAL\x00C" + code + "\x00Mdenied\x00\x00")
		s.Write(append(binary.BigEndian.AppendUint32([]byte{'E'}, uint32(len(body)+4)), body...))
		s.Close()
		if code == "28000" {
			tlsAttempt := accept()
			var req [8]byte
			if _, err := io.ReadFull(tlsAttempt, req[:]); err != nil || binary.BigEndian.Uint32(req[4:]) != 80877103 {
				t.Fatal(err)
			}
			tlsAttempt.Write([]byte{'N'})
		}
		var se *ServerError
		if err := <-done; err == nil || (code == "28P01") != errors.As(err, &se) {
			t.Fatal(code, err)
		}
	}
}
