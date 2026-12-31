package pg

import (
	"errors"
	"math"
	"net/url"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"
)

// Config describes PostgreSQL connections. ParseConfig applies environment
// defaults. NewConnector takes a snapshot, including maps and fallback hosts.
type Config struct {
	Host               string            // Hostname, IP address or absolute Unix socket directory.
	Port               uint16            // Server port, default 5432.
	Fallbacks          []Endpoint        // Additional hosts tried in order after Host and Port.
	TargetSessionAttrs string            // any, read-write, read-only, primary, standby or prefer-standby.
	User               string            // Login role.
	Password           string            // Password, if supplied directly.
	Passfile           string            // Optional path to a password file.
	Database           string            // Database name, default User.
	SSLMode            string            // disable, allow, prefer, require, verify-ca or verify-full.
	SSLRootCert        string            // PEM certificate authority file.
	SSLCert            string            // PEM client certificate file.
	SSLKey             string            // PEM private key file for SSLCert.
	ChannelBinding     string            // disable, prefer or require.
	ConnectTimeout     time.Duration     // Dial and startup budget. Zero selects 30 seconds.
	RuntimeParams      map[string]string // Settings sent at startup.
	MaxMessageBytes    int               // Maximum backend payload. Zero selects 64 MiB.

	// StatementCacheCapacity bounds named statements per connection.
	// Zero selects 128 entries. A negative value disables named statements.
	StatementCacheCapacity int
	// ConservativePlans limits reuse to simple scalar statements with
	// explicit parameter types and qualified relations. Use it when other
	// sessions change input types while the application is running.
	ConservativePlans bool
	// StrictReset sends DISCARD ALL before a pooled connection is reused.
	StrictReset bool
	// ProxyMode uses unnamed statements within a single exchange and
	// disables session-dependent features for transaction pooling.
	ProxyMode bool

	// OnNotice is called synchronously for each notice. It must return
	// promptly, allow concurrent calls from different connections and avoid
	// calling back into the same pool.
	OnNotice func(*Error)
}

var envNames = map[string]string{
	"PGHOST": "host", "PGPORT": "port", "PGUSER": "user", "PGPASSWORD": "password",
	"PGPASSFILE": "passfile", "PGDATABASE": "dbname", "PGCONNECT_TIMEOUT": "connect_timeout",
	"PGSSLMODE": "sslmode", "PGSSLROOTCERT": "sslrootcert", "PGSSLCERT": "sslcert", "PGSSLKEY": "sslkey",
	"PGCHANNELBINDING": "channel_binding", "PGGSSENCMODE": "gssencmode",
	"PGAPPNAME": "application_name", "PGOPTIONS": "options", "PGCLIENTENCODING": "client_encoding",
	"PGDATESTYLE": "datestyle", "PGTZ": "timezone",
	"PGHOSTADDR": "hostaddr", "PGTARGETSESSIONATTRS": "target_session_attrs",
	"PGSERVICE": "service", "PGSERVICEFILE": "servicefile", "PGSSLCRL": "sslcrl",
	"PGSSLCRLDIR": "sslcrldir", "PGREQUIREAUTH": "require_auth",
	"PGSSLMINPROTOCOLVERSION": "ssl_min_protocol_version", "PGSSLMAXPROTOCOLVERSION": "ssl_max_protocol_version",
	"PGSSLNEGOTIATION": "sslnegotiation", "PGSSLCERTMODE": "sslcertmode",
}

var errDSN = errors.New("pg: malformed or conflicting connection parameters")

// ParseConfig parses a postgres:// or postgresql:// URL, or a space-separated
// list of key=value settings. Explicit values override PG environment variables.
// An empty string uses the environment alone. Errors omit the input string.
func ParseConfig(dsn string) (Config, error) {
	dsn = strings.TrimLeft(dsn, " \t\r\n\v\f")
	if strings.IndexByte(dsn, 0) >= 0 {
		return Config{}, errDSN
	}
	var settings map[string]string
	var err error
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		settings, err = urlSettings(strings.TrimSpace(dsn))
	} else {
		settings, err = keywordSettings(dsn)
	}
	if err != nil {
		return Config{}, err
	}
	for env, k := range envNames {
		if _, ok := settings[k]; !ok {
			if v := os.Getenv(env); v != "" {
				settings[k] = v
			}
		}
	}
	if _, ok := settings["sslmode"]; !ok && os.Getenv("PGREQUIRESSL") == "1" {
		settings["sslmode"] = "require"
	}
	cfg := Config{
		TargetSessionAttrs: settings["target_session_attrs"], User: settings["user"], Password: settings["password"],
		Passfile: settings["passfile"], Database: settings["dbname"],
		SSLMode: settings["sslmode"], SSLRootCert: settings["sslrootcert"],
		SSLCert: settings["sslcert"], SSLKey: settings["sslkey"],
		ChannelBinding: settings["channel_binding"], RuntimeParams: make(map[string]string),
	}
	if err := cfg.endpoints(settings["host"], settings["port"]); err != nil {
		return Config{}, err
	}
	for k, v := range settings {
		if strings.IndexByte(v, 0) >= 0 {
			return Config{}, errDSN
		}
		switch k {
		case "host", "user", "password", "passfile", "dbname", "sslrootcert", "sslcert", "sslkey":
		case "sslmode", "channel_binding":
			if v == "" {
				return Config{}, errDSN
			}
		case "port":
			if v == "" {
				return Config{}, errDSN
			}
		case "connect_timeout":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil || n > math.MaxInt64/uint64(time.Second) {
				return Config{}, errors.New("pg: invalid connect_timeout")
			}
			cfg.ConnectTimeout = time.Duration(n) * time.Second
		case "strict_reset", "proxy_mode", "conservative_plans":
			on, err := strconv.ParseBool(v)
			if err != nil {
				return Config{}, errDSN
			}
			switch k {
			case "strict_reset":
				cfg.StrictReset = on
			case "proxy_mode":
				cfg.ProxyMode = on
			case "conservative_plans":
				cfg.ConservativePlans = on
			}
		case "statement_cache_capacity":
			n, err := strconv.ParseUint(v, 10, 16)
			if err != nil {
				return Config{}, errDSN
			}
			cfg.StatementCacheCapacity = int(n)
			if n == 0 {
				cfg.StatementCacheCapacity = -1
			}
		case "gssencmode":
			if v != "disable" && v != "prefer" {
				return Config{}, errors.New("pg: unsupported gssencmode")
			}
		case "target_session_attrs":
			if v == "" {
				return Config{}, errDSN
			}
		case "application_name", "search_path", "statement_timeout", "lock_timeout",
			"idle_in_transaction_session_timeout", "idle_session_timeout", "transaction_timeout",
			"options", "timezone", "datestyle", "client_encoding", "intervalstyle", "extra_float_digits",
			"client_min_messages", "default_transaction_read_only", "default_transaction_isolation",
			"standard_conforming_strings", "bytea_output", "work_mem", "role", "plan_cache_mode":
			cfg.RuntimeParams[k] = v
		default:
			return Config{}, errors.New("pg: unsupported connection parameter")
		}
	}
	if cfg.User == "" {
		u, err := user.Current()
		if err != nil {
			return Config{}, errors.New("pg: supply a database user")
		}
		cfg.User = u.Username
	}
	return cfg.validated()
}

func (cfg Config) validated() (Config, error) {
	if cfg.Host == "" {
		cfg.Host = "localhost"
	}
	if cfg.Port == 0 {
		cfg.Port = 5432
	}
	if cfg.Database == "" {
		cfg.Database = cfg.User
	}
	if cfg.SSLMode == "" {
		cfg.SSLMode = "prefer"
	}
	if cfg.ChannelBinding == "" {
		cfg.ChannelBinding = "prefer"
	}
	if cfg.StatementCacheCapacity == 0 {
		cfg.StatementCacheCapacity = 128
	}
	if cfg.ProxyMode && cfg.StrictReset {
		return Config{}, errors.New("pg: strict reset requires a session connection")
	}
	if cfg.MaxMessageBytes == 0 {
		cfg.MaxMessageBytes = 64 << 20
	}
	if cfg.User == "" || cfg.ConnectTimeout < 0 || cfg.MaxMessageBytes < 0 || cfg.MaxMessageBytes > math.MaxInt32-4 {
		return Config{}, errors.New("pg: invalid user, timeout or message limit")
	}
	for _, s := range []string{cfg.Host, cfg.User, cfg.Database, cfg.Password, cfg.Passfile, cfg.SSLRootCert, cfg.SSLCert, cfg.SSLKey} {
		if strings.IndexByte(s, 0) >= 0 {
			return Config{}, errDSN
		}
	}
	if err := cfg.validateHosts(); err != nil {
		return Config{}, err
	}
	switch cfg.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return Config{}, errors.New("pg: invalid sslmode")
	}
	switch cfg.ChannelBinding {
	case "disable", "prefer", "require":
	default:
		return Config{}, errors.New("pg: invalid channel_binding")
	}
	if (cfg.SSLCert == "") != (cfg.SSLKey == "") {
		return Config{}, errors.New("pg: sslcert and sslkey must be supplied together")
	}
	if (cfg.SSLMode == "disable" || cfg.SSLMode == "allow") && (cfg.ChannelBinding == "require" || cfg.SSLCert != "" || cfg.SSLRootCert != "") {
		return Config{}, errors.New("pg: requested protection requires TLS")
	}
	params := make(map[string]string, len(cfg.RuntimeParams)+1)
	for k, v := range cfg.RuntimeParams {
		k = strings.ToLower(k)
		if !validKey(k) || strings.IndexByte(v, 0) >= 0 {
			return Config{}, errDSN
		}
		if _, exists := params[k]; exists {
			return Config{}, errDSN
		}
		switch k {
		case "user", "database", "dbname", "password", "replication":
			return Config{}, errors.New("pg: reserved startup parameter")
		case "client_encoding":
			if !strings.EqualFold(v, "UTF8") && !strings.EqualFold(v, "UTF-8") {
				return Config{}, errors.New("pg: client_encoding must be UTF8")
			}
			continue
		case "datestyle":
			style, _, _ := strings.Cut(v, ",")
			if !strings.EqualFold(strings.TrimSpace(style), "ISO") {
				return Config{}, errors.New("pg: DateStyle must be ISO")
			}
		}
		params[k] = v
	}
	if _, ok := params["datestyle"]; !ok {
		params["datestyle"] = "ISO"
	}
	cfg.RuntimeParams = params
	return cfg, nil
}

func validKey(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		if !(c >= 'a' && c <= 'z' || c == '_' || i > 0 && (c >= '0' && c <= '9' || c == '.')) {
			return false
		}
	}
	return true
}

func urlSettings(dsn string) (map[string]string, error) {
	u, m, err := parseHosts(dsn)
	if err != nil {
		return nil, errDSN
	}
	if u.User != nil {
		m["user"] = u.User.Username()
		if p, ok := u.User.Password(); ok {
			m["password"] = p
		}
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		m["dbname"] = db
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errDSN
	}
	for k, values := range query {
		k = settingKey(k)
		if _, exists := m[k]; exists || len(values) != 1 || !validKey(k) {
			return nil, errDSN
		}
		m[k] = values[0]
	}
	return m, nil
}

func settingKey(k string) string {
	k = strings.ToLower(k)
	if k == "database" {
		return "dbname"
	}
	return k
}

func space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func keywordSettings(s string) (map[string]string, error) {
	m := map[string]string{}
	for i := 0; i < len(s); {
		for i < len(s) && space(s[i]) {
			i++
		}
		if i == len(s) {
			break
		}
		start := i
		for i < len(s) && !space(s[i]) && s[i] != '=' {
			i++
		}
		k := settingKey(s[start:i])
		for i < len(s) && space(s[i]) {
			i++
		}
		if _, exists := m[k]; exists || !validKey(k) || i == len(s) || s[i] != '=' {
			return nil, errDSN
		}
		i++
		for i < len(s) && space(s[i]) {
			i++
		}
		quoted := i < len(s) && s[i] == '\''
		if quoted {
			i++
		}
		var v strings.Builder
		for i < len(s) {
			if quoted && s[i] == '\'' || !quoted && space(s[i]) {
				break
			}
			if s[i] == '\\' {
				i++
				if i == len(s) {
					return nil, errDSN
				}
			}
			v.WriteByte(s[i])
			i++
		}
		if quoted {
			if i == len(s) {
				return nil, errDSN
			}
			i++
			if i < len(s) && !space(s[i]) {
				return nil, errDSN
			}
		}
		m[k] = v.String()
	}
	return m, nil
}
