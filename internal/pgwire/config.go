package pgwire

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Config holds everything needed to reach one PostgreSQL server. Build it
// with ParseURL; the zero value is not usable.
type Config struct {
	Host     string // host name, IP or absolute socket directory
	Port     string // server port, defaults to 5432
	User     string // login role
	Password string // password for authentication
	Database string // defaults to the user name, like the server does

	// SSLMode is disable, allow, prefer (default), require, verify-ca or
	// verify-full.
	SSLMode string

	// SSLRootCert is a path to a PEM file with the certificate authority
	// to trust instead of the system roots - the usual arrangement for
	// managed databases, which hand out their own CA file.
	SSLRootCert string

	// SSLCert and SSLKey name a client certificate and its private key.
	SSLCert, SSLKey string

	// ChannelBinding controls SCRAM channel binding over TLS.
	ChannelBinding string

	// ConnectTimeout bounds dialing and authentication. Zero selects 30
	// seconds. An earlier context deadline always takes precedence.
	ConnectTimeout time.Duration
}

// ParseURL parses the connection URL used by the compiler and migrations.
//
//	postgres://user:password@host:5432/dbname?sslmode=disable
//
// The query parameters understood are host, port, sslmode (disable, prefer - the
// default -, require, verify-ca, verify-full), sslrootcert and
// connect_timeout. A parameter that asks for a protection the command does not
// provide - client certificates, channel_binding=require, a revocation list,
// GSS encryption - is an error rather than ignored: a connection must not
// look safer than it is. Other parameters, written for other tools
// (application_name and the like), are ignored.
//
// Errors never repeat the URL, which carries the password.
func ParseURL(dsn string) (Config, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		// A *url.Error quotes the whole URL, password included; keep only
		// the reason.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return Config{}, fmt.Errorf("pgwire: parse url: %w", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return Config{}, fmt.Errorf(
			"pgwire: unsupported scheme %q (want postgres://)", u.Scheme)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		// A parameter that does not decode would otherwise vanish, and a
		// garbled sslmode=verify-full would quietly become prefer.
		return Config{}, fmt.Errorf("pgwire: url parameters: %w", err)
	}

	cfg := Config{
		Host:    "localhost",
		Port:    "5432",
		SSLMode: "prefer",
	}
	if h := u.Hostname(); h != "" {
		cfg.Host = h
	}
	if p := u.Port(); p != "" {
		cfg.Port = p
	}
	// A socket path is expressed as ?host=/run/postgresql. Ambiguous
	// destinations must never silently connect to a different server.
	if len(query["host"]) > 1 || len(query["port"]) > 1 || len(query["sslmode"]) > 1 || query.Has("hostaddr") {
		return Config{}, errors.New("pgwire: a single connection target and sslmode are required")
	}
	if query.Has("host") {
		h := query.Get("host")
		if u.Hostname() != "" || h == "" || strings.ContainsAny(h, ",\x00\r\n") || (!path.IsAbs(h) && strings.Contains(h, "/")) {
			return Config{}, errors.New("pgwire: invalid or conflicting host")
		}
		cfg.Host = h
	}
	if query.Has("port") {
		if u.Port() != "" {
			return Config{}, errors.New("pgwire: conflicting port")
		}
		cfg.Port = query.Get("port")
	}
	port, err := strconv.ParseUint(cfg.Port, 10, 16)
	if err != nil || port == 0 {
		return Config{}, errors.New("pgwire: invalid port")
	}
	cfg.Port = strconv.FormatUint(port, 10)
	if u.User != nil {
		cfg.User = u.User.Username()
		cfg.Password, _ = u.User.Password()
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		cfg.Database = db
	}
	if cfg.Database == "" {
		cfg.Database = cfg.User
	}
	if m := query.Get("sslmode"); m != "" {
		switch m {
		case "disable", "prefer", "require", "verify-ca", "verify-full":
			cfg.SSLMode = m
		default:
			return Config{}, fmt.Errorf("pgwire: unsupported sslmode %q", m)
		}
	}
	cfg.SSLRootCert = query.Get("sslrootcert")
	cfg.ChannelBinding = query.Get("channel_binding")
	if cfg.network() == "unix" {
		if cfg.SSLRootCert != "" || (cfg.SSLMode != "prefer" && cfg.SSLMode != "disable") {
			return Config{}, errors.New("pgwire: TLS is unavailable on Unix sockets")
		}
		cfg.SSLMode = "disable"
	}
	if v := query.Get("connect_timeout"); v != "" {
		secs, err := strconv.ParseInt(v, 10, 64)
		if err != nil || secs < 0 || secs > math.MaxInt64/int64(time.Second) {
			return Config{}, fmt.Errorf("pgwire: connect_timeout %q is not "+
				"a number of seconds", v)
		}
		cfg.ConnectTimeout = time.Duration(secs) * time.Second
	}
	if err := refuseUnsupported(query); err != nil {
		return Config{}, err
	}
	if cfg.User == "" {
		return Config{}, fmt.Errorf("pgwire: user is required in the url")
	}
	return cfg, nil
}

// refuseUnsupported rejects the parameters that ask for a protection pgc
// cannot give. Ignoring them would connect anyway, with less security than
// the URL promises.
func refuseUnsupported(query url.Values) error {
	for _, name := range []string{
		"sslcert", "sslkey", "sslpassword", "sslcrl", "sslcrldir",
		"require_auth",
	} {
		if query.Has(name) {
			return fmt.Errorf("pgwire: %s is not supported", name)
		}
	}
	switch v := query.Get("channel_binding"); v {
	case "", "disable", "prefer":
	default:
		return fmt.Errorf("pgwire: channel_binding=%s is not supported", v)
	}
	switch v := query.Get("gssencmode"); v {
	case "", "disable", "prefer":
	default:
		return fmt.Errorf("pgwire: gssencmode=%s is not supported", v)
	}
	return nil
}

func (c Config) network() string {
	if path.IsAbs(c.Host) {
		return "unix"
	}
	return "tcp"
}

// Address returns the TCP endpoint or the socket used by both startup and Cancel.
func (c Config) Address() string {
	if c.network() == "unix" {
		return path.Join(c.Host, ".s.PGSQL."+c.Port)
	}
	return net.JoinHostPort(c.Host, c.Port)
}
