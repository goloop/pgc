package pgwire

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"
)

// Options separates application session policy from the compiler's defaults.
type Options struct {
	// RuntimeParams are session defaults sent in the startup packet.
	RuntimeParams map[string]string
	// OperationTimeout bounds an exchange. Zero uses only its context.
	OperationTimeout time.Duration
	// MaxMessageBytes bounds one backend payload. Zero uses the catalog limit.
	MaxMessageBytes int
	// RequireUTF8 rejects a client encoding change during a query.
	RequireUTF8 bool
	// OnNotice receives notices synchronously, including during startup.
	OnNotice func(*ServerError)
}

// Dial opens a connection with the compiler's operation timeout.
func Dial(ctx context.Context, cfg Config) (*Conn, error) {
	return DialWithOptions(ctx, cfg, Options{OperationTimeout: opTimeout})
}

// DialWithOptions connects and authenticates to a single server. Both attempts
// in allow mode share one startup deadline.
func DialWithOptions(ctx context.Context, cfg Config, opts Options) (*Conn, error) {
	timeout := cfg.ConnectTimeout
	if timeout == 0 {
		timeout = opTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if cfg.SSLMode == "allow" {
		cfg.SSLMode = "disable"
		c, err := dial(ctx, cfg, opts)
		var se *ServerError
		if !errors.As(err, &se) || se.Code != "28000" {
			return c, err
		}
		cfg.SSLMode = "require"
	}
	return dial(ctx, cfg, opts)
}

func dial(ctx context.Context, cfg Config, opts Options) (*Conn, error) {
	var d net.Dialer
	deadline, _ := ctx.Deadline()
	raw, err := d.DialContext(ctx, cfg.network(), cfg.Address())
	if err != nil {
		// The socket timer can fire before the context timer is scheduled.
		// Keep the transport diagnostic and expose the caller's deadline.
		if cause := ctx.Err(); cause != nil {
			err = errors.Join(cause, err)
		} else if !time.Now().Before(deadline) {
			err = errors.Join(context.DeadlineExceeded, err)
		}
		return nil, fmt.Errorf("pgwire: dial: %w", err)
	}
	if err := raw.SetDeadline(deadline); err != nil {
		raw.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	socket, err := negotiateTLS(raw, cfg)
	var c *Conn
	if err == nil {
		_, secure := socket.(*tls.Conn)
		c = &Conn{
			conn: socket, r: bufio.NewReader(socket), w: bufio.NewWriter(socket),
			cfg: cfg, opts: opts, opTimeout: opts.OperationTimeout, secure: secure,
			endpoint: raw.RemoteAddr().String(),
		}
		if !secure {
			c.cfg.SSLMode = "disable"
		} else if cfg.SSLMode == "prefer" {
			// Never send the cancel key for this TLS session in the clear.
			c.cfg.SSLMode = "require"
		}
		err = c.startup(cfg)
	}
	if !stop() || ctx.Err() != nil {
		err = ctx.Err()
	} else if !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	} else if err == nil {
		err = socket.SetDeadline(time.Time{})
	}
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("pgwire: startup: %w", err)
	}
	c.cfg.Password = ""
	c.opts.RuntimeParams = nil
	return c, nil
}

// startup sends the untyped StartupMessage and completes authentication.
func (c *Conn) startup(cfg Config) error {
	params := map[string]string{"application_name": "pgc"}
	maps.Copy(params, c.opts.RuntimeParams)
	params["user"], params["database"] = cfg.User, cfg.Database
	params["client_encoding"] = "UTF8"
	var body writeBuf
	body.int32(196608) // protocol 3.0
	for _, k := range slices.Sorted(maps.Keys(params)) {
		v := params[k]
		if k == "" || strings.IndexByte(k, 0) >= 0 || strings.IndexByte(v, 0) >= 0 {
			return errors.New("pgwire: invalid startup parameter")
		}
		if len(body)+len(k)+len(v)+3 > 10000 {
			return errors.New("pgwire: startup packet too large")
		}
		body.cstring(k)
		body.cstring(v)
	}
	body = append(body, 0)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)+4))
	if _, err := c.w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := c.w.Write(body); err != nil {
		return err
	}
	if err := c.w.Flush(); err != nil {
		return err
	}

	var auth authentication
	for {
		typ, payload, err := c.recv()
		if err != nil {
			return err
		}
		switch typ {
		case 'R':
			if err := auth.step(c, cfg, payload); err != nil {
				return err
			}
		case 'S', 'N':
			if _, err := c.async(typ, payload); err != nil {
				return err
			}
		case 'K':
			r := readBuf{b: payload}
			if !auth.done || c.pid != 0 {
				return errors.New("pgwire: unexpected BackendKeyData")
			}
			c.pid, c.secret = r.int32(), r.int32()
			if err := r.end(); err != nil {
				return err
			}
		case 'E':
			if se := parseServerError(payload); se != nil {
				return se
			}
			return errors.New("pgwire: malformed startup ErrorResponse")
		case 'Z':
			if !auth.done {
				return errors.New("pgwire: server ready before authentication completed")
			}
			if err := c.ready(payload); err != nil {
				return err
			}
			if c.txStatus != 'I' {
				return errors.New("pgwire: server started in a transaction")
			}
			return nil
		default:
			return fmt.Errorf("pgwire: unexpected message %q during startup", typ)
		}
	}
}
