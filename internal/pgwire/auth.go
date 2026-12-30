package pgwire

import (
	"crypto/md5"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
)

type authentication struct {
	done         bool
	passwordSent bool
	scram        *scramClient
	// The next expected SASL message, or zero once the proof is verified.
	next int32
}

func (a *authentication) step(c *Conn, cfg Config, body []byte) error {
	r := readBuf{b: body}
	code := r.int32()
	if r.err != nil || a.done || (a.passwordSent && code != 0) {
		return errors.New("pgwire: invalid authentication sequence")
	}
	if a.next != 0 && code != a.next {
		return errors.New("pgwire: the server ended SCRAM authentication without proving it knows the password")
	}
	if cfg.ChannelBinding == "require" && (code == 3 || code == 5 || (code == 0 && a.scram == nil)) {
		return errors.New("pgwire: channel binding requires SCRAM over TLS")
	}

	var reply writeBuf
	switch code {
	case 0:
		a.done = true
		return r.end()
	case 3, 5:
		if a.scram != nil {
			return errors.New("pgwire: password request after SASL")
		}
		password := cfg.Password
		if code == 3 {
			if !c.secure && !localPeer(c.conn.RemoteAddr()) {
				return errors.New("pgwire: refusing a clear text password over an unencrypted network connection")
			}
		} else {
			password = md5Password(cfg.User, cfg.Password, r.bytes(4))
		}
		if err := r.end(); err != nil {
			return err
		}
		a.passwordSent = true
		reply.cstring(password)
	case 10:
		if a.scram != nil {
			return errors.New("pgwire: SASL started twice")
		}
		client, mechanism, err := c.selectSCRAM(cfg, &r)
		if err != nil {
			return err
		}
		a.scram, a.next = client, 11
		first := client.clientFirst()
		reply.cstring(mechanism)
		reply.int32(int32(len(first)))
		reply.bytes(first)
	case 11:
		if a.next != code {
			return errors.New("pgwire: SASL continue out of order")
		}
		final, err := a.scram.clientFinal(r.b)
		if err != nil {
			return err
		}
		a.next = 12
		reply.bytes(final)
	case 12:
		if a.next != code {
			return errors.New("pgwire: SASL final out of order")
		}
		a.next = 0
		return a.scram.verifyServer(r.b)
	default:
		return fmt.Errorf("pgwire: unsupported authentication method %d", code)
	}
	return c.sendFlush('p', reply)
}

func (c *Conn) selectSCRAM(cfg Config, r *readBuf) (*scramClient, string, error) {
	const basic, plus = "SCRAM-SHA-256", "SCRAM-SHA-256-PLUS"
	var hasBasic, hasPlus bool
	for m := r.cstring(); m != ""; m = r.cstring() {
		switch m {
		case basic:
			hasBasic = true
		case plus:
			hasPlus = true
		}
	}
	if err := r.end(); err != nil {
		return nil, "", err
	}
	client, err := newScramClient("", cfg.Password)
	if err != nil {
		return nil, "", err
	}
	if socket, ok := c.conn.(*tls.Conn); ok && (cfg.ChannelBinding == "prefer" || cfg.ChannelBinding == "require") {
		if hasPlus {
			certs := socket.ConnectionState().PeerCertificates
			if len(certs) == 0 {
				return nil, "", errors.New("pgwire: missing certificate for channel binding")
			}
			client.binding, err = serverEndPoint(certs[0])
			if err != nil {
				return nil, "", err
			}
			client.gs2 = "p=tls-server-end-point,,"
			return client, plus, nil
		}
		client.gs2 = "y,,"
	}
	if !hasBasic || cfg.ChannelBinding == "require" {
		return nil, "", errors.New("pgwire: no acceptable SASL mechanism")
	}
	return client, basic, nil
}

// Check the actual destination, since a hostname alone cannot establish
// whether it is safe to send a password on a plaintext connection.
func localPeer(addr net.Addr) bool {
	switch a := addr.(type) {
	case *net.TCPAddr:
		return a.IP.IsLoopback()
	case *net.UnixAddr:
		return true
	}
	return false
}

// md5Password computes the legacy PostgreSQL password response.
func md5Password(user, password string, salt []byte) string {
	inner := md5.Sum([]byte(password + user))
	hexInner := hex.EncodeToString(inner[:])
	outer := md5.Sum(append([]byte(hexInner), salt...))
	return "md5" + hex.EncodeToString(outer[:])
}
