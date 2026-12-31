package pg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func cleanEnv(t *testing.T) {
	t.Helper()
	for key := range envNames {
		t.Setenv(key, "")
	}
	t.Setenv("PGREQUIRESSL", "")
}

func TestParseConfig(t *testing.T) {
	cleanEnv(t)
	if !slices.Contains(sql.Drivers(), DriverName) || DriverName != "pgc" {
		t.Fatal(sql.Drivers())
	}
	t.Setenv("PGHOST", "default.example")
	t.Setenv("PGPORT", "5433")
	t.Setenv("PGUSER", "env")
	t.Setenv("PGPASSWORD", "envpass")
	t.Setenv("PGDATABASE", "reports")
	t.Setenv("PGAPPNAME", "worker")
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGTZ", "Asia/Kathmandu")
	t.Setenv("PGCONNECT_TIMEOUT", "8")
	cfg, err := ParseConfig("")
	if err != nil || cfg.Host != "default.example" || cfg.Port != 5433 || cfg.User != "env" || cfg.Password != "envpass" ||
		cfg.Database != "reports" || cfg.SSLMode != "verify-full" || cfg.RuntimeParams["application_name"] != "worker" ||
		cfg.RuntimeParams["timezone"] != "Asia/Kathmandu" || cfg.ConnectTimeout != 8*time.Second {
		t.Fatal(cfg, err)
	}
	a, err := ParseConfig("postgresql://alice:p%27as%5Cs%20word@[::1]:5444/my%20db?sslmode=require&application_name=test+app&search_path=sales%2Cpublic&statement_timeout=3000")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseConfig(` host=::1 user = 'alice' password='p\'as\\s word' port=5444 dbname=my\ db
		sslmode=require application_name='test app' search_path=sales,public statement_timeout=3000`)
	if err != nil || !reflect.DeepEqual(a, b) || a.Password != "p'as\\s word" || a.Host != "::1" ||
		a.Database != "my db" || a.RuntimeParams["search_path"] != "sales,public" || a.RuntimeParams["statement_timeout"] != "3000" {
		t.Fatal(a, b, err)
	}
	cfg, err = ParseConfig("user=me dbname='' password='' sslmode=disable")
	if err != nil || cfg.User != "me" || cfg.Database != "me" || cfg.Password != "" {
		t.Fatal(cfg, err)
	}
}

func TestConnectionPolicy(t *testing.T) {
	cleanEnv(t)
	cfg, err := ParseConfig("user=role")
	if err != nil || cfg.Host != "localhost" || cfg.Port != 5432 || cfg.Database != "role" || cfg.SSLMode != "prefer" || cfg.ChannelBinding != "prefer" {
		t.Fatal(cfg, err)
	}
	cfg, err = ParseConfig("postgres://role@/db?host=%2Fvar%2Frun%2Fpostgresql&port=5445")
	if err != nil || cfg.Host != "/var/run/postgresql" || cfg.Port != 5445 || cfg.SSLMode != "disable" {
		t.Fatal(cfg, err)
	}
	socket, err := ParseConfig("postgres://role@%2Fvar%2Frun%2Fpostgresql:5445/db")
	if err != nil || !reflect.DeepEqual(cfg, socket) {
		t.Fatal(socket, err)
	}
	for _, mode := range []string{"allow", "disable", "prefer", "require", "verify-ca", "verify-full"} {
		c, err := ParseConfig("user=u sslmode=" + mode)
		if err != nil || c.SSLMode != mode {
			t.Fatal(c, err)
		}
	}
	c, err := ParseConfig("user=u sslmode=verify-full sslrootcert=roots.pem sslcert=cert.pem sslkey=key.pem channel_binding=require")
	if err != nil || c.SSLKey != "key.pem" || c.SSLCert != "cert.pem" || c.SSLRootCert != "roots.pem" || c.ChannelBinding != "require" {
		t.Fatal(c, err)
	}
	c.RuntimeParams["search_path"] = "first"
	connector, err := NewConnector(c)
	if err != nil {
		t.Fatal(err)
	}
	c.RuntimeParams["search_path"] = "second"
	if connector.cfg.RuntimeParams["search_path"] != "first" {
		t.Fatal("shared map")
	}
	if _, ok := connector.Driver().(driver.DriverContext); !ok {
		t.Fatal("missing DriverContext")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := connector.Connect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestPlanOptions(t *testing.T) {
	cleanEnv(t)
	for _, dsn := range []string{
		"postgres://u@db/db?conservative_plans=true&plan_cache_mode=force_custom_plan",
		"user=u conservative_plans=1 plan_cache_mode=force_custom_plan",
	} {
		cfg, err := ParseConfig(dsn)
		if err != nil || !cfg.ConservativePlans || cfg.StatementCacheCapacity != 128 ||
			len(cfg.RuntimeParams) != 2 || cfg.RuntimeParams["plan_cache_mode"] != "force_custom_plan" {
			t.Fatal(cfg, err)
		}
	}
	cfg, err := ParseConfig("user=u")
	if err != nil || cfg.ConservativePlans || cfg.RuntimeParams["plan_cache_mode"] != "" {
		t.Fatal(cfg, err)
	}
	if _, err := ParseConfig("user=u conservative_plans=maybe"); err == nil {
		t.Fatal("invalid policy")
	}
}

func TestInvalidConfigHidesSecrets(t *testing.T) {
	cleanEnv(t)
	for _, s := range []string{
		"user=u password='secret", "password=secret\\", "user=u password='secret'junk",
		"password=secret invalid", "password=secret user=foo user=bar", "password=secret port=-3",
		"password=secret port=65536", "password=secret port=0", "password=secret host=a,,b",
		"password=secret host=relative/path", "password=secret host=/s sslmode=require",
		"password=secret sslmode=garbage", "password=secret sslmode=disable channel_binding=require",
		"password=secret sslmode=allow sslrootcert=ca.pem", "password=secret channel_binding=bad",
		"password=secret sslcert=x", "password=secret sslkey=x", "password=secret sslcrl=x",
		"password=secret gssencmode=require", "password=secret target_session_attrs=unknown",
		"password=secret connect_timeout=9223372036854775807", "password=secret client_encoding=latin1",
		"password=secret DateStyle=German", "password=secret bad_option=1",
		"postgres://u:secret@localhost:bad/db", "postgres://u:secret@localhost/db?sslmode=%zz",
		"postgres://u:secret@h/d?host=h2", "postgres://u:secret@h/d?sslmode=require&sslmode=disable",
		"postgres://u:secret@h/d?application_name=x%00user", "postgres://u:secret@h/d#fragment",
		"postgres://u:secret@%2Fdir:bad/d", "postgres://u:secret@%2Fdir/d?host=h",
		"postgres://u:secret@h/d?sslmode=", "postgres://u:secret@h1:5555,h2:65536/d",
	} {
		_, err := ParseConfig(s)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid input %q returned %v", s, err)
		}
	}
	for _, cfg := range []Config{
		{}, {User: "u", MaxMessageBytes: -1}, {User: "u", ConnectTimeout: -1}, {User: "u\x00x"},
		{User: "u", RuntimeParams: map[string]string{"user": "v"}},
		{User: "u", RuntimeParams: map[string]string{"timezone": "a", "TimeZone": "b"}},
	} {
		if _, err := NewConnector(cfg); err == nil {
			t.Fatal(cfg)
		}
	}
	if _, err := sql.Open("pgc", "user=u sslmode=unknown"); err == nil {
		t.Fatal("sql.Open delayed configuration error")
	}
	t.Setenv("PGSSLCRL", "x")
	if _, err := ParseConfig("user=u"); err == nil {
		t.Fatal("ignored unsupported protection")
	}
}

func TestPasswordFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "passwords")
	err := os.WriteFile(path, []byte(`# example
host:5432:other:user:wrong
host:5432:db\:name:user:a\:b\\c
*:5432:*:user:fallback
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Host: "host", Port: 5432, Database: "db:name", User: "user", Passfile: path}
	if p, err := cfg.password(); err != nil || p != "a:b\\c" {
		t.Fatal(err)
	}
	cfg.Database = "elsewhere"
	if p, err := cfg.password(); err != nil || p != "fallback" {
		t.Fatal(err)
	}
	cfg.User = "none"
	if p, err := cfg.password(); err != nil || p != "" {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.password(); err == nil {
			t.Fatal("used readable file")
		}
	}
	cfg.Password = "explicit"
	if p, err := cfg.password(); err != nil || p != "explicit" {
		t.Fatal(err)
	}
}

func TestMultiHostConfig(t *testing.T) {
	cleanEnv(t)
	t.Setenv("PGTARGETSESSIONATTRS", "standby")
	t.Setenv("PGHOST", "db-a,db-b")
	t.Setenv("PGPORT", "5551,5552")
	cfg, err := ParseConfig("user=u")
	if err != nil || cfg.TargetSessionAttrs != "standby" || cfg.Host != "db-a" || cfg.Port != 5551 ||
		!reflect.DeepEqual(cfg.Fallbacks, []Endpoint{{"db-b", 5552}}) {
		t.Fatal(cfg, err)
	}
	cfg, err = ParseConfig("postgresql://u:p%40ss@[::1]:5501,db-b,%2Frun%2Fpostgresql:5503/store?target_session_attrs=prefer-standby&statement_cache_capacity=2&strict_reset=true")
	if err != nil || cfg.Host != "::1" || cfg.Port != 5501 || cfg.Password != "p@ss" || cfg.TargetSessionAttrs != "prefer-standby" ||
		!cfg.StrictReset || cfg.StatementCacheCapacity != 2 || !reflect.DeepEqual(cfg.Fallbacks, []Endpoint{{"db-b", 5432}, {"/run/postgresql", 5503}}) {
		t.Fatal(cfg, err)
	}
	other, err := ParseConfig("host=::1,db-b,/run/postgresql port=5501,5432,5503 user=u password=p@ss dbname=store target_session_attrs=prefer-standby statement_cache_capacity=2 strict_reset=1")
	if err != nil || !reflect.DeepEqual(other, cfg) {
		t.Fatal(other, err)
	}
	connector, err := NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Fallbacks[0].Host = "wrong"
	if connector.cfg.Fallbacks[0].Host != "db-b" {
		t.Fatal("shared fallback slice")
	}
	cfg, err = ParseConfig("user=u port=5588 statement_cache_capacity=0 proxy_mode=true")
	if err != nil || !cfg.ProxyMode || cfg.StatementCacheCapacity >= 0 || cfg.Fallbacks[0].Port != 5588 {
		t.Fatal(cfg, err)
	}
	for _, input := range []string{"host=a,b,c port=1,2", "host=a,,b", "target_session_attrs=bad", "statement_cache_capacity=-1", "proxy_mode=1 strict_reset=true", "strict_reset=maybe", "postgres://u@h1,,h2/db", "postgres://u@h1:5432,h2:5433/db?port=5", "postgres://u@h1,%2Ft/db?sslmode=require"} {
		if _, err := ParseConfig(input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func BenchmarkParseConfig(b *testing.B) {
	for b.Loop() {
		if _, err := ParseConfig("postgres://user@localhost:5432/shop?sslmode=verify-full&application_name=sample"); err != nil {
			b.Fatal(err)
		}
	}
}
