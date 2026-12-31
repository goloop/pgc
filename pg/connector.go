package pg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goloop/pgc/internal/pgwire"
)

// Connector opens independent sessions using a private configuration copy.
// It is safe to share between goroutines.
type Connector struct {
	cfg Config
	// Physical sessions never share plans. A generation change lets them
	// observe DDL completed through this connector without another query.
	schema atomic.Uint64
}

var _ driver.Connector = (*Connector)(nil)

// NewConnector validates cfg without opening a connection.
func NewConnector(cfg Config) (*Connector, error) {
	cfg, err := cfg.validated()
	if err != nil {
		return nil, err
	}
	return &Connector{cfg: cfg}, nil
}

// OpenDB returns a lazy database/sql pool. Use PingContext to check access.
func OpenDB(cfg Config) (*sql.DB, error) {
	c, err := NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

// Driver returns the driver that owns this connector.
func (*Connector) Driver() driver.Driver { return Driver{} }

// Connect dials and authenticates one physical connection. The context only
// governs startup. Each later operation has its own context.
func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wire, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	capacity := c.cfg.StatementCacheCapacity
	if c.cfg.ProxyMode {
		capacity = -1
	}
	return &Conn{
		wire:   wire,
		strict: c.cfg.StrictReset,
		cache: statementCache{
			capacity:         capacity,
			conservative:     c.cfg.ConservativePlans,
			integerDatetimes: wire.Parameter("integer_datetimes") == "on",
			schema:           &c.schema,
			generation:       c.schema.Load(),
		},
	}, nil
}

func (c *Connector) open(ctx context.Context) (*pgwire.Conn, error) {
	target := c.cfg.TargetSessionAttrs
	var failures []error
	for {
		for i := -1; i < len(c.cfg.Fallbacks); i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			cfg := c.cfg
			if i >= 0 {
				cfg.Host, cfg.Port = cfg.Fallbacks[i].Host, cfg.Fallbacks[i].Port
			}
			wire, err := cfg.connect(ctx, target)
			if err == nil {
				return wire, nil
			}
			// A rejected login is terminal. Do not submit those credentials
			// to further hosts in the list.
			var se *Error
			if errors.As(err, &se) && strings.HasPrefix(se.Code, "28") {
				return nil, err
			}
			failures = append(failures, fmt.Errorf("pg: host %d: %w", i+2, err))
		}
		if target != "prefer-standby" {
			return nil, errors.Join(failures...)
		}
		target = "any"
	}
}

func (cfg Config) connect(ctx context.Context, target string) (*pgwire.Conn, error) {
	timeout := cfg.ConnectTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if path.IsAbs(cfg.Host) {
		cfg.SSLMode = "disable"
	}
	// Explicit certificate settings require a TLS connection even when
	// the server would accept a plaintext startup.
	if cfg.SSLMode == "prefer" && (cfg.SSLRootCert != "" || cfg.SSLCert != "" || cfg.ChannelBinding == "require") {
		cfg.SSLMode = "require"
	}
	password, err := cfg.password()
	if err != nil {
		return nil, err
	}
	wire, err := pgwire.DialWithOptions(ctx, pgwire.Config{
		Host: cfg.Host, Port: strconv.Itoa(int(cfg.Port)), Database: cfg.Database,
		User: cfg.User, Password: password, ConnectTimeout: cfg.ConnectTimeout,
		SSLMode: cfg.SSLMode, SSLRootCert: cfg.SSLRootCert, SSLCert: cfg.SSLCert,
		SSLKey: cfg.SSLKey, ChannelBinding: cfg.ChannelBinding,
	}, pgwire.Options{
		RuntimeParams: cfg.RuntimeParams, RequireUTF8: true,
		MaxMessageBytes: cfg.MaxMessageBytes, OnNotice: cfg.OnNotice,
	})
	if err != nil {
		return nil, err
	}
	if target != "any" {
		ok, err := matchesTarget(ctx, wire, target)
		if !ok {
			_ = wire.Close()
			if err == nil {
				err = fmt.Errorf("pg: session does not match %s", target)
			}
			return nil, err
		}
	}
	return wire, nil
}

// Recent servers advertise both settings at startup. Older servers and
// proxies may omit one or both, so check the selected session directly.
func matchesTarget(ctx context.Context, wire *pgwire.Conn, target string) (bool, error) {
	standby := wire.Parameter("in_hot_standby")
	readOnly := wire.Parameter("default_transaction_read_only")
	if standby == "" || readOnly == "" {
		s, err := wire.Simple(ctx, "SELECT pg_catalog.pg_is_in_recovery(), pg_catalog.current_setting('default_transaction_read_only')")
		if err != nil {
			return false, err
		}
		row, err := s.Next()
		if err != nil {
			return false, err
		}
		if len(row) != 2 {
			return false, errors.New("pg: invalid target status")
		}
		standby, readOnly = string(row[0]), string(row[1])
		if err := s.Drain(); err != nil {
			return false, err
		}
	}
	recovery, err := setting(standby)
	if err != nil {
		return false, err
	}
	ro, err := setting(readOnly)
	if err != nil {
		return false, err
	}
	switch target {
	case "read-write":
		return !recovery && !ro, nil
	case "read-only":
		return recovery || ro, nil
	case "primary":
		return !recovery, nil
	default:
		return recovery, nil
	}
}

func setting(v string) (bool, error) {
	switch v {
	case "on", "t":
		return true, nil
	case "off", "f":
		return false, nil
	default:
		return false, errors.New("pg: invalid target status")
	}
}
