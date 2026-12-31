[![deps.dev](https://img.shields.io/badge/deps.dev-insights-4c8dbc)](https://deps.dev/go/github.com%2Fgoloop%2Fpgc) [![Go Reference](https://pkg.go.dev/badge/github.com/goloop/pgc.svg)](https://pkg.go.dev/github.com/goloop/pgc) [![License](https://img.shields.io/badge/license-MIT-brightgreen?style=flat)](https://github.com/goloop/pgc/blob/v1/LICENSE) [![Stay with Ukraine](https://img.shields.io/static/v1?label=Stay%20with&message=Ukraine%20♥&color=ffD700&labelColor=0057B8&style=flat)](https://u24.gov.ua/)

# pgc

[Українською](README.UK.md)

`pgc` compiles annotated SQL queries into a type-safe Go package for
PostgreSQL. You write plain SQL; pgc asks your development database what
every parameter and column really is - the server itself is the type oracle,
no SQL parsing involved - and generates code that reads like a person wrote
it.

The generated package imports only the standard library (`database/sql`,
`context`, `time`, ...). pgc itself has zero third-party dependencies: it
speaks the PostgreSQL wire protocol directly. The optional [`pg` package](DOC.md#sql-driver)
uses the same protocol implementation to run queries through `database/sql`.

## Installation

```shell
go install github.com/goloop/pgc@latest
```

pgc is stable from v1: the commands and their exit codes, `pgc.json`, the
`pgc.lock.json` format, the migration history table, the connection URL and the
shape of the generated code do not change incompatibly within v1. The
"Compatibility" section of [DOC.md](DOC.md#compatibility) spells out what that
covers. Pin the version in CI (`@v1.3.0` rather than `@latest`).

Building from source requires Go 1.24 or newer. Prebuilt binaries for
Linux, macOS and Windows are attached to the
[releases](https://github.com/goloop/pgc/releases), with checksums.

Either way, generation needs a PostgreSQL database to ask (a disposable
local container is perfect).

## Quick start

Write queries next to your migrations:

```sql
-- queries/users.sql

-- name: GetUser :one
-- Returns a single user by primary key.
SELECT id, email, name, created_at
FROM users
WHERE id = $1;

-- name: CreateUser :one
INSERT INTO users (email, name)
VALUES (@email, @name)
RETURNING id, email, name, created_at;
```

Parameters are `$1..$N` or, when a statement has enough of them that counting
becomes the risk, `@name` - numbered for you, and named after what you wrote.

Point pgc at your development database and generate:

```shell
export PGC_DATABASE_URL="postgres://user:pass@localhost:5432/app?sslmode=disable"
pgc generate
```

For a local Unix socket, omit the network host and give the socket directory:

```shell
export PGC_DATABASE_URL="postgres://user:pass@/app?host=/run/postgresql&sslmode=disable"
```

## SQL driver

Add `github.com/goloop/pgc/pg` to the application and import it to register
the driver name `"pgc"`. The generated package still accepts any `*sql.DB`.
The following function uses the `db` package from the example above.

```go
import (
    "context"
    "database/sql"

    "example.com/app/internal/db"
    _ "github.com/goloop/pgc/pg"
)

func create(ctx context.Context, dsn string) error {
    pool, err := sql.Open("pgc", dsn)
    if err != nil {
        return err
    }
    defer pool.Close()
    _, err = db.New(pool).CreateUser(ctx, "ada@example.com", "Ada")
    return err
}
```

In a service, open one pool at startup and share it. Use `q.WithTx(tx)` to
run the same methods on a transaction. The driver caches statements per
connection, including inferred parameter types, for up to one minute from
Parse. If other sessions change column types during normal traffic, use
`conservative_plans=true` to avoid reusing stale inferred types.
Idle sessions are reused without a reset query. Finish reading or close
the rows before reusing the same connection. Pin a `*sql.Conn` for session
state and clean it up before release, or enable `strict_reset=true`.
For transaction pooling, use `proxy_mode=true`.
The [driver reference](DOC.md#sql-driver) covers host selection, time zones,
streaming COPY, notifications and handling an uncertain write.

Every parameter and result is typed from the live schema: `bigint` becomes
`int64`, a nullable `text` becomes `*string`, `timestamptz` becomes
`time.Time`, a PostgreSQL enum becomes a named string type with constants,
`text[]` becomes `[]string` (including `WHERE id = ANY($1)`), and a domain
resolves to its base type. When the full column set of a table is selected,
the query returns the table's model struct; projections get their own row
struct; a single column comes back as a bare value; a joined table can be
nested with `-- embed:`. Expressions that cannot produce NULL - `count(...)`,
`coalesce(..., <literal>)` - come back as plain values rather than pointers.
Optional extras: `json:"column"` tags, a `Querier` interface for test doubles,
and `initialisms` for your domain's abbreviations, so `seo_title` becomes
`SEOTitle` instead of `SeoTitle`.

## Background jobs

For work that follows a request - sending mail, rebuilding a report,
calling another service - use [queue](https://github.com/goloop/queue).
It keeps jobs in PostgreSQL through the same `*sql.DB`, so a generated
method and a job can share one transaction. Both commit or neither does.

```go
func signUp(ctx context.Context, pool *sql.DB, jobs *queue.Client, email, name string) error {
    tx, err := pool.BeginTx(ctx, nil)
    if err != nil {
        return err
    }
    defer tx.Rollback()

    user, err := db.New(pool).WithTx(tx).CreateUser(ctx, email, name)
    if err != nil {
        return err
    }
    _, err = jobs.InsertTx(ctx, tx, Welcome{UserID: user.ID}, nil)
    if err != nil {
        return err
    }
    return tx.Commit()
}
```

Here `Welcome` is a job type with a `Kind()` method. Pass the driver's
`*pg.Connector` as `queue.Config.Notifier` and workers start a job as
soon as its transaction commits. The queue keeps its tables in its own
schema with its own migrations, next to the ones `pgc migrate` applies.
pgc does not need the queue, and the queue does not need pgc. See the
[setup of one pool for both](https://github.com/goloop/queue#using-with-pgc)
and the [reference](DOC.md#background-jobs).

## Commands

```
pgc generate [-c pgc.json] [-d url]  compile the queries into a Go package
pgc check    [-c pgc.json] [-d url]  fail unless the package is up to date
pgc verify   [-c pgc.json] [-d url]  check the query types in pgc.lock.json
                                     against the database
pgc migrate  [up] [-c pgc.json] [-d url]
                                     apply pending migrations, in order
pgc migrate status                   list every migration's state
pgc migrate resolve <file> applied|retry
pgc migrate baseline <last-file>
pgc describe [-d url] "SELECT ..."   print parameter and column types
pgc version                          print the version
```

`pgc migrate` applies plain-SQL migration files exactly once each, in name
order - one transaction per file, an advisory lock against concurrent runs
and a history table checked before anything runs, so the whole database
lifecycle lives in one tool: `pgc migrate`, `pgc generate`, `pgc check`. An
applied file that was edited or deleted stops the run, a file with its own
`COMMIT` is refused, and a no-transaction file that fails half way is never
silently repeated. In CI, `pgc check` fails when the generated package no
longer matches its queries, and `pgc migrate status` when the migration
history needs attention.

**Ship migrations inside your Go binary.** The
[`migrate` package](DOC.md#embedded-migrations) reads a trusted `fs.FS`.
Pass a directory inside an `embed.FS` to `migrate.Apply` or
`migrate.Status`. The library and CLI use the same checksums, transactions,
advisory lock and history, so you can switch between them.

**Generating needs a database only once.** `pgc generate` records what the
server said in `pgc.lock.json`; commit it, and every later run without a
database URL generates the identical package from that record - a fresh clone,
a CI job, a container build. The record is refused the moment a query stops
matching it, and `pgc verify` reports drift in the one job that does have a
database.

## Documentation

New to pgc? The step-by-step **[TUTORIAL.md](TUTORIAL.md)** (Ukrainian:
**[TUTORIAL.UK.md](TUTORIAL.UK.md)**) takes you from an empty directory to
a running program in about twenty minutes - Docker database, migrations,
annotations, generation and usage, all copy-pasteable.

Full reference: **[DOC.md](DOC.md)** (Ukrainian: **[DOC.UK.md](DOC.UK.md)**) -
migrations, annotations, configuration, the type mapping, nullability rules,
the anatomy of the generated code and the compatibility promise.

Changes between releases: **[CHANGELOG.md](CHANGELOG.md)**.

## Contributing

Before submitting changes, run:

```shell
gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test -race -count=1 ./...
```

The integration tests run against a real PostgreSQL. They create and drop
their own databases and use the `citext` extension. Point them at a disposable
server with permission to create databases and roles.

```shell
docker run -d --rm --name pgc-test -e POSTGRES_PASSWORD=test \
  -p 127.0.0.1:55432:5432 postgres:17-alpine
PGC_DATABASE_URL="postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable" \
  GOWORK=off go test -race -count=1 -p 1 -tags=integration ./...
```

## License

MIT - see [LICENSE](LICENSE).

## Release v1.3.0

The `pg` driver now reuses named statements for ordinary queries, so small
queries and joins skip a repeated parse and plan. Set `conservative_plans=true`
before changing column types under a running application.
See [CHANGELOG.md](CHANGELOG.md) for details.
