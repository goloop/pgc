// Package pg implements a PostgreSQL driver for database/sql.
//
// Import the package to register the driver name "pgc". Use sql.Open with a
// connection URL or keyword settings, or use ParseConfig and OpenDB to adjust
// session settings in Go. Named statements reuse inferred types for up to
// a minute. Use Config.ConservativePlans when other sessions change column
// types under load. Reuse sends no reset query by default. Pin a
// sql.Conn for session-scoped state and undo changes before returning it,
// or enable Config.StrictReset. Use Config.ProxyMode for transaction pooling.
package pg

import (
	"context"
	"database/sql"
	"database/sql/driver"
)

// DriverName is the name registered with database/sql.
const DriverName = "pgc"

func init() { sql.Register(DriverName, Driver{}) }

// Driver opens PostgreSQL connections. Its zero value is ready to use.
type Driver struct{}

var _ driver.DriverContext = Driver{}

// Open parses the connection string and opens one physical connection.
func (d Driver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

// OpenConnector parses dsn once for all connections opened by a pool.
func (Driver) OpenConnector(dsn string) (driver.Connector, error) {
	cfg, err := ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return NewConnector(cfg)
}
