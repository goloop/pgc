package pg

import (
	"errors"
	"net"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Endpoint specifies one TCP host or Unix socket directory and its port.
type Endpoint struct {
	Host string // Hostname, IP address or absolute socket directory.
	Port uint16 // Zero uses the primary endpoint's port.
}

// Parse the authority one host at a time. Let net/url validate credentials,
// path, query, IPv6 brackets and each port separately.
func parseHosts(dsn string) (*url.URL, map[string]string, error) {
	_, authority, _ := strings.Cut(dsn, "://")
	start := len(dsn) - len(authority)
	if n := strings.IndexAny(authority, "/?#"); n >= 0 {
		authority = authority[:n]
	}
	userLen := strings.LastIndexByte(authority, '@') + 1
	u, err := url.Parse(dsn[:start+userLen] + "localhost" + dsn[start+len(authority):])
	if err != nil || strings.Contains(dsn, "#") || u.Opaque != "" {
		return nil, nil, errDSN
	}
	m := map[string]string{}
	raw := authority[userLen:]
	if raw == "" {
		return u, m, nil
	}
	var hosts, ports []string
	var hasPort bool
	for item := range strings.SplitSeq(raw, ",") {
		if item == "" || strings.HasSuffix(item, ":") {
			return nil, nil, errDSN
		}
		h, p, _ := strings.Cut(item, ":")
		// A socket path in the authority is percent encoded. net/url
		// normally rejects escaped slashes in the host position.
		if strings.HasPrefix(h, "%2F") || strings.HasPrefix(h, "%2f") {
			h, err = url.PathUnescape(h)
			if err != nil || strings.Contains(h, ",") {
				return nil, nil, errDSN
			}
		} else {
			hostURL, err := url.Parse("postgres://" + item)
			if err != nil || hostURL.User != nil {
				return nil, nil, errDSN
			}
			h, p = hostURL.Hostname(), hostURL.Port()
		}
		if h == "" && (item[0] != ':' || strings.Contains(raw, ",")) {
			return nil, nil, errDSN
		}
		hosts, ports = append(hosts, h), append(ports, p)
		hasPort = hasPort || p != ""
	}
	if hosts[0] != "" {
		m["host"] = strings.Join(hosts, ",")
	}
	if hasPort {
		m["port"] = strings.Join(ports, ",")
	}
	return u, m, nil
}

func (cfg *Config) endpoints(hosts, ports string) error {
	names := strings.Split(hosts, ",")
	numbers := strings.Split(ports, ",")
	if len(numbers) != 1 && len(numbers) != len(names) {
		return errors.New("pg: expected one port or one per host")
	}
	for i, h := range names {
		if h == "" && len(names) != 1 {
			return errors.New("pg: missing hostname")
		}
		p := numbers[0]
		if len(numbers) != 1 {
			p = numbers[i]
		}
		port := uint16(5432)
		if p != "" {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || n == 0 {
				return errors.New("pg: invalid port")
			}
			port = uint16(n)
		}
		if i == 0 {
			cfg.Host, cfg.Port = h, port
		} else {
			cfg.Fallbacks = append(cfg.Fallbacks, Endpoint{Host: h, Port: port})
		}
	}
	return nil
}

func (cfg *Config) validateHosts() error {
	if cfg.TargetSessionAttrs == "" {
		cfg.TargetSessionAttrs = "any"
	}
	switch cfg.TargetSessionAttrs {
	case "any", "read-only", "read-write", "primary", "standby", "prefer-standby":
	default:
		return errors.New("pg: invalid target_session_attrs")
	}
	cfg.Fallbacks = slices.Clone(cfg.Fallbacks)
	for i := range cfg.Fallbacks {
		if cfg.Fallbacks[i].Port == 0 {
			cfg.Fallbacks[i].Port = cfg.Port
		}
	}
	for i := -1; i < len(cfg.Fallbacks); i++ {
		h := cfg.Host
		if i >= 0 {
			h = cfg.Fallbacks[i].Host
		}
		if h == "" || strings.ContainsAny(h, ",\x00\r\n") || !path.IsAbs(h) &&
			(strings.ContainsAny(h, "/ \t") || strings.Contains(h, ":") && net.ParseIP(h) == nil) {
			return errors.New("pg: invalid host or socket directory")
		}
		if path.IsAbs(h) {
			if (cfg.SSLMode != "disable" && cfg.SSLMode != "allow" && cfg.SSLMode != "prefer") ||
				cfg.ChannelBinding == "require" || cfg.SSLCert != "" || cfg.SSLRootCert != "" {
				return errors.New("pg: TLS is unavailable on Unix sockets")
			}
			if len(cfg.Fallbacks) == 0 {
				cfg.SSLMode = "disable"
			}
		}
	}
	return nil
}
