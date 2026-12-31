# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.4.1] - 2026-12-31

### Fixed
- Generate code that compiles for a query called `Type`, `Select`, `Append`,
  `String`, `Error` or `Context`: the SQL constant takes another name.
- Generate code that compiles when a custom type comes from a package called
  `time`, `json`, `sql`, `context` or `iter`, or whose name ends in one of
  these, as `mytime`.
- Accept a query comment and an enum name that start with a letter outside
  ASCII, and an enum without values.
- Name the setting to change when the output directory is not a valid package
  name.
- Warn about every NOT NULL column when one of several `LEFT JOIN`s brings in a
  subquery or a quoted name.

## [1.4.0] - 2026-12-31

### Added
- `Connector.NewListenerContext` takes a context for the first connection
  and subscription, so an application that is shutting down does not wait
  for an unreachable server.

### Documentation
- Link the background jobs section to the setup of one pool for pgc and queue.

## [1.3.1] - 2026-12-31

### Fixed
- Accept a bare table name in `embed` when another schema has a table of the
  same name, as `queue.jobs` beside `public.jobs`. The table whose columns the
  query returns is used. Such a name also no longer widens the warning about
  columns an outer join can turn NULL.

## [1.3.0] - 2026-12-31

### Added
- Use `conservative_plans=true` or `Config.ConservativePlans` to keep the
  earlier cache policy when changing column types in a running application.
- Set `plan_cache_mode` in the connection string to select a PostgreSQL
  planning policy. The driver leaves the server default in place.

### Changed
- Reuse named statements by default for inferred parameters, unqualified
  tables, joins and queries beginning with `WITH`. A cache hit skips the
  separate description for times, byte slices and arrays. Known result
  types can use binary dates and timestamps with the same Scan values.
- Refresh a statement on first use one minute after Parse. Changes on an
  independent connection can leave old input types in use until then.
  An implicit cast can silently change a value during that interval.
- Decode `timestamp` and `timestamptz` text with fewer steps. The driver
  reads a typical value in less than half the time.

### Fixed
- Invalidate plans after schema or relevant session changes, including
  rollback of temporary changes. Connections sharing a connector also
  learn of schema changes seen by their peers.
- Outside a transaction, prepare again once for a confirmed change of
  result type before execution when the input conversions are safe.
  A transaction still receives the server error.
- Keep both server diagnostics if the session is terminated while
  recovering from a statement error.

## [1.2.1] - 2026-12-31

### Fixed
- The driver now truncates Go `time.Time` parameters to microseconds for
  `timestamp`, `timestamptz`, `time` and `timetz`, including array elements.
  Server rounding could previously advance a value to the next day or let a
  stale timestamp match a newer version in an UPDATE.
- Fixed a race between the Unix socket and connection close tests.

### Changed
- Reduced allocations for repeated queries and avoided setting a socket
  deadline when the complete reply is already buffered.
- Documented how to recognize wrapped server errors by SQLSTATE when
  switching drivers.

## [1.2.0] - 2026-12-30

### Added
- Run queries through `database/sql` with the new `github.com/goloop/pgc/pg`
  driver, registered as `"pgc"`. It shares the wire protocol implementation
  with the CLI and adds no dependency.
- Connect with TLS, SCRAM and channel binding, several hosts with
  `target_session_attrs`, a password file and Unix sockets.
- Cache prepared statements per connection, stream `COPY` in both
  directions, listen for notifications and cancel running statements.
- Inspect server errors as `*pg.Error` and detect a write whose outcome is
  unknown with `pg.ErrOutcomeUnknown`.
- Document how to use the driver with background jobs in `goloop/queue`.

## [1.1.0] - 2026-12-23

### Added
- Apply and inspect migrations from a trusted `fs.FS` with the new
  `github.com/goloop/pgc/migrate` package. Embedded migrations share the
  CLI's validation, lock and history table.
- Use an absolute `host` directory in the connection URL for PostgreSQL Unix
  sockets. Queries and cancellations use the same endpoint. Ambiguous targets
  and TLS requirements that cannot be met locally are rejected.

## [1.0.4] - 2026-11-26

Run the integration suite with PostgreSQL and check offline generation from the recorded lock.

## [1.0.3] - 2026-11-09

### Fixed
- Schema verification compared database-local OIDs, so recreating a database
  made an unchanged schema look stale. Tables and types are now compared by
  schema and name. Regenerate older lock files once against a database to
  record type namespaces before verifying across databases.
- Parameter name inference treated a quoted identifier spelled like a keyword
  (`"order"`, `"group"`, `"limit"`, `"end"`) as the keyword, so `"order" = $4`
  fell back to `arg4` and the generated `...Params` field was `Arg4`. Quotes
  make such a word a column, and the parameter is now named after it. Code
  that referred to the fallback name changes on regeneration.
- A qualified column on the right of a comparison (`$1 = p.id`) named the
  parameter after the table alias (`p`); it is now named after the column.
- An `@` that continues an operator written without a space (`doc @@query`,
  `a <@b`) was rewritten as a named parameter. It is left alone. A parameter
  right after `<`, `?`, `~` or `@` therefore needs a space before the `@`
  (`x < @id`); after `=`, `>` and arithmetic signs it does not.
- `migrate` treated a function or a parameter named `begin` as the start of
  a routine body and read everything after it as one statement, so a
  `ROLLBACK` hidden behind it went unnoticed. Only `BEGIN ATOMIC` opens a
  body now.
- Dollar-quote tags with letters beyond ASCII (`$é$ ... $é$`) were split and
  rewritten inside; they are now read as PostgreSQL reads them.
- A `started` or `failed` migration whose file had been deleted was reported
  as merely missing, and `-allow-drift` ran past it. It is reported in its
  own state and stops the run until it is resolved.
- Nullability inference panicked on a select-list item whose string literal
  contained ` AS ` (`' AS x' AS v`), and took `1::int + NULL` for a constant.
- An `:exec` or `:execrows` query with `RETURNING` pulled in an import
  (`time`, say) that only the discarded result needed, and the file did not
  compile; it also declared a row struct nothing used. The result of such a
  query is now dropped before emission.
- A custom type (`"types"` in `pgc.json`) wrapped for nullability or into a
  slice (`*big.Int`, `sql.Null[big.Int]`, `[]big.Int`) lost its import.
- Generated locals could shadow the query's own SQL constant (`Zero :iter`
  sent an empty string as the statement), take a predeclared identifier
  (`ListAppend :many` declared `append`), shadow a package the body uses
  (`ListTime :many` declared `time`) or collide with the `yield` callback of
  an `:iter` body. The locals the body declares are now allocated against
  the constant, the parameters, the types and packages spelled in the
  signature and Go's predeclared identifiers.
- Two columns that become one Go field (`user_id` and `"user-ID"`), two enum
  labels that become one constant, and a query named like a method of the
  plumbing (`WithTx`) were emitted as code that does not compile. Each is now
  refused with a message naming the pair.
- `generate` replaced a file in the output directory that pgc had not
  written when a generated file had the same name. It now stops and asks for
  the file to be moved or removed.
- The wire client accepted any number of parameter and row descriptions for
  one statement; a second one is now an error.

## [1.0.2] - 2026-10-18

Bound query result storage and timeouts, and build SQL without repeated copies.
Generated array adapters reject unterminated quoted elements.

## [1.0.1] - 2026-09-24

Patch release.

### Fixed
- `pgc migrate` could print "cancelling the statement in flight" and send the
  server a cancel request after the run had already ended - on success and on
  an error alike. The end of the run and the end of its context raced; a run
  that is over now always wins.

### Documentation
- The README states the v1 compatibility promise, points to the changelog and
  explains how to run the integration tests against a disposable server.

## [1.0.0] - 2026-09-24

First stable release. The code is that of 0.9.0; what 1.0.0 adds is the
promise. The commands and their exit codes, the `pgc.json` keys, the
`pgc.lock.json` format, the `pgc_migrations` table, the connection URL and the
shape of the generated code are now a contract that does not change
incompatibly within v1 - see "Compatibility" in DOC.md. Development continues
on the `v1` branch.

### Added
- A "Compatibility" section in the reference (DOC.md, DOC.UK.md) that spells
  out what v1 guarantees and what it leaves free to change.

### Changed
- Two defaults are settled as part of that contract rather than left open:
  relative directories in `pgc.json` resolve against the working directory,
  and `sslmode` defaults to `prefer`.
- The documentation's examples of a type from another module use a neutral
  placeholder path, and the install commands pin `@v1.0.0`.

## [0.9.0] - 2026-09-24

Minor release: migrations refuse what they cannot apply safely, generated code
keeps SQL and data apart, and the wire client no longer trusts a connection or
a server more than it has shown it can be trusted.

### Security
- **A parameter could become the SQL text.** A query parameter named like the
  query's own constant (`-- name: Put` with `@put`) shadowed it inside the
  generated method, which compiled and handed the caller's value to the driver
  as the statement. Parameter names are now allocated against every identifier
  a method refers to: the SQL constant, the array adapters, the packages and
  predeclared types its signature and body spell. Regenerate packages built by
  earlier versions.
- SCRAM authentication must run to a verified server signature: a server that
  skipped the challenge, or answered with an empty signature, was accepted.
- A clear-text password is refused over an unencrypted connection to another
  machine.
- A URL whose parameters do not decode is an error; a garbled
  `sslmode=verify-full` used to become the default `prefer`. Parameters that
  ask for a protection pgc does not provide (`sslcert`, `sslkey`, `sslcrl`,
  `channel_binding=require`, `gssencmode=require`, `require_auth`) are errors
  rather than ignored, and no error repeats the URL with its password.
- The migration advisory lock is called schema-qualified with a `bigint`
  argument, so a `pg_advisory_lock(integer)` on the search path can no longer
  stand in for it and let two runs in at once.

### Fixed
- `pgc migrate -c pgc.json status` applied the pending migrations: only a
  leading `status` was recognised. Subcommands (`up`, `status`, `resolve`,
  `baseline`) are now parsed strictly, flags may come before or after them,
  and every argument is checked before connecting.
- A `ROLLBACK` or `COMMIT` in a migration file broke the atomicity of the file
  and its history row - a rolled-back file was recorded as applied. Transaction
  control in a transactional file is now refused before anything runs, and a
  file that ends the transaction some other way is not recorded.
- A no-transaction file that failed part way was retried from the top on the
  next run, repeating the statements that had succeeded. It is now recorded as
  `started` before its first statement and `failed` on an error, and either
  mark stops later runs until `pgc migrate resolve <file> applied|retry`.
- A `SET search_path` (or `SET ROLE`) in one migration file carried over into
  the next. Every file now starts from a reset session.
- After a timeout the next request on the same connection could read the
  timed-out request's answer. A timeout, a transport error or an unknown
  message now closes the connection.
- `COPY ... FROM STDIN` in a migration hung until a timeout, and without one
  forever; it now fails at once. `COPY ... TO STDOUT` output is discarded.
- Closing a connection could block on a peer that stopped reading.
- Passwords are prepared with SASLprep, as the server prepares them, so a
  password with a soft hyphen or a no-break space authenticates. Unicode
  normalization is the one step left out.
- A query that selects a table's full column set but overrides a column's
  type (`nullable` on the inner side of a `LEFT JOIN`) reused the table's
  model and dropped the override; it now gets a row struct of its own. The
  same override inside an `embed` is an error.
- Text array elements lost leading and trailing newlines, carriage returns and
  form feeds on the way to the server. Every element is now quoted; a NUL byte,
  which PostgreSQL text cannot hold, is an error.
- `generate` left behind the files of query files that were deleted or
  renamed; they are now removed. Only files carrying pgc's header are ever
  touched.
- `pgc version`, and the `pgc` field of `pgc.lock.json`, report the tag the
  binary was installed from, read from the build info. The version string was
  a constant edited by hand and had stayed at 0.7.5 since that release.

### Changed
- **An applied migration that changed or disappeared stops the run** instead
  of producing a warning. `-allow-drift` applies the pending files anyway.
- **`pgc migrate status` only reads**, reports `changed`, `missing`, `started`
  and `failed` files alongside `applied` and `pending`, and exits non-zero when
  any needs attention. It no longer creates the history table.
- **`pgc check` compares with the output directory**, failing when a
  generated file differs, is missing or is stale, instead of only compiling.
- **Unknown keys in `pgc.json` are errors.**
- The migration lock waits at most `-lock-timeout` (10 minutes by default).
  Ctrl-C, SIGTERM and `-timeout` cancel the statement in flight on the server.
- The history table gains a `state` column, added on the first run of this
  version. Commands that connect print the target database, without the
  password.
- Generated files and `pgc.lock.json` are replaced atomically.
- Migration scripts run without keeping their rows; pgc's own lookups refuse a
  result above 64 MiB.
- `connect_timeout` in the URL is honoured.

### Added
- `pgc migrate baseline <last-file>` records the files up to it as applied,
  with their checksums, for a database whose schema they already describe. It
  replaces inserting `adopted` rows by hand (such rows keep working).
- `pgc migrate resolve <file> applied|retry` settles a no-transaction file left
  unfinished.

## [0.8.2] - 2026-09-20

Patch release: a parameter named like the generated method body compiles.

### Fixed
- A query parameter named `q`, `ctx`, `row`, `rows`, `res`, `err` or `arg`
  used to shadow the receiver or a local of the generated method
  (`func (q *Queries) F(ctx context.Context, q *string)` - "q redeclared in
  this block"). Such a parameter now gets a trailing underscore, the same way
  a Go keyword does.

## [0.8.0] - 2026-08-11

Minor release: a nullable `json`/`jsonb` column now survives a SQL NULL.

### Fixed
- A nullable `json` or `jsonb` column is wrapped like any other nullable type,
  so `pointer` mode emits `*json.RawMessage` and `sqlnull` mode emits
  `sql.Null[json.RawMessage]`. Until now it was emitted bare, on the assumption
  that `json.RawMessage` encodes NULL by itself the way a nil slice does. It
  does not: `database/sql` recognises `*[]byte` by exact type, and
  `json.RawMessage` is a named type, so scanning a NULL failed at run time on a
  perfectly valid row. The workaround that finding this forces -
  `COALESCE(col, 'null'::jsonb)` - also erases the difference between "no value"
  and "the value is JSON null", which the database was keeping.

### Changed
- **Regenerating changes the type of nullable json/jsonb fields.** That is
  visible at compile time, and it is the point: the previous type could not
  hold what the column can contain. Code that worked around this with COALESCE
  can drop it. `NOT NULL` columns and `-- override: ... notnull` are untouched.

## [0.7.5] - 2026-08-05

### Fixed
- The outer-join warning keeps to the side the join can actually nullify. It
  listed every NOT NULL column of the result, including those from the inner
  side that the join never touches, so silencing it meant writing `notnull` on
  columns that were never at risk - the busywork the warning was meant to save.
  A `LEFT JOIN` names the table it makes nullable, so that is the table its
  columns are taken from. A `RIGHT` or `FULL` join, or a table the catalog does
  not know, gives the narrowing up and lists everything, as before.

## [0.7.4] - 2026-08-05

### Fixed
- The outer-join warning no longer goes quiet at the first override, which is
  what 0.7.3 made it do. One `nullable` on one column says nothing about the
  others from the outer side, so a query where the author had covered some and
  missed one - the likeliest mistake of the three - lost the only signal that
  the catalog was lying about it. The result is a NULL scanned into a value
  that cannot hold one, at run time.

### Changed
- The warning now names the columns it is about: those that come from a table,
  that the catalog reports NOT NULL, and that the query has not spoken for.
  Settling one with `nullable` or `notnull` drops it from the list, and
  settling them all stops the warning - so it goes quiet by being answered
  rather than by being partially acknowledged. This is what 0.7.3 was reaching
  for; naming the columns is what makes it safe to do.

## [0.7.3] - 2026-08-05

### Fixed
- `make check` no longer depends on the version guard added in 0.7.2. Between
  releases the constant is meant to be ahead of the newest tag, so the everyday
  command failed precisely when the work had been done in the right order. The
  guard stays on `dist` and `release`, which is where it belongs.
- The outer-join warning stays quiet once a query states the nullability of
  its result columns. It fired on every outer join, including the ones written
  correctly, so a project that had done the work still saw the warning on every
  run - and learned to scroll past it, which is exactly how the queries that do
  need it get missed.

## [0.7.2] - 2026-08-05

### Fixed
- `pgc version` prints the real version again, and `pgc.lock.json` records it:
  the constant had been left at `0.7.0` through the 0.7.1 release, so an
  installed 0.7.1 reported itself as 0.7.0 and stamped that into every
  snapshot it wrote.
- `make dist` and `make release` now refuse to run while the constant and the
  newest tag disagree. The constant has fallen behind twice; a check is worth
  more than remembering.

## [0.7.1] - 2026-08-05

### Documentation
- The README covers what 0.7.0 added: `@name` parameters in the quick-start
  query, the `initialisms` configuration, and the expressions that no longer
  come back as pointers.

## [0.7.0] - 2026-08-05

### Added
- **Generation no longer needs a database every time.** `pgc generate` records
  what the server said about every query in `pgc.lock.json`, beside the
  configuration; commit it, and a run with no database URL generates the
  identical package from that record. A fresh clone, a CI job and a container
  build stop needing a PostgreSQL of their own, and the file is the visible
  contract between the migrations, the `.sql` files and the generated Go.

  The record is only used while it is still true: every query carries a
  fingerprint of its SQL, and one that has changed - or that the record has
  never seen - is refused rather than generated from types read for a
  different statement. The migration files are fingerprinted too; a change
  there is a warning, since nothing offline can tell whether it matters.
- `pgc verify` re-describes everything against a database and reports how
  `pgc.lock.json` differs, exiting non-zero on any drift. It is the other half
  of generating without one: run it in the CI job that has a database, and let
  every other job read the record. It compares the recorded catalog as well as
  the queries, so `ALTER TYPE ... ADD VALUE` is reported: every statement still
  describes identically after it, while the generated constants, the values
  list and the parser all change.
- **Named parameters.** A query may write `@name` instead of `$N`; the names
  are numbered by first appearance before the statement reaches the server,
  and the generated argument takes the name written. A repeated `@name` is one
  parameter. Adding a column to a 26-parameter `INSERT` was an edit plus
  renumbering everything after it, and getting that wrong compiled cleanly and
  put values in the wrong columns. `-- override:` accepts `@name` as well. The
  two styles do not mix inside one query, and a query using names has no use
  for `-- param:`; both are errors.
- **Project initialisms.** `"initialisms": ["seo", "cdn"]` in `pgc.json` adds
  to the built-in list, so `seo_title` becomes `SEOTitle` rather than
  `SeoTitle`. The list only adds: a built-in cannot be removed, so the same
  schema gives the same names in every project.

### Changed
- `ai` is a built-in initialism. A column named `ai_generated` now generates
  `AIGenerated` where it was `AiGenerated`; rename the field at the call sites
  that use it.
- **A few expressions are no longer rendered as pointers.** `count(...)`,
  `coalesce(..., <literal>)` and non-null literals with a cast to a built-in
  type cannot produce NULL, so they come back as `int64` rather than `*int64`
  and the `-- override: <name> notnull` they used to need can go. Everything
  else - `max(...)`, `sum(...)`, `coalesce(a, b)` of two columns, arithmetic,
  scalar subqueries - stays nullable, and the inference gives up for the whole
  query when the output list cannot be lined up with the columns with
  certainty (a `*`, a `UNION`, a `WITH`, a `DISTINCT ON`). A rule that is right
  most of the time would be worse than none.

## [0.6.1] - 2026-08-05

### Fixed
- The generated `querier.go` no longer imports `encoding/json`, `time` or any
  other type-driven import for a query whose parameters collapse into an
  `XxxParams` struct. Past four parameters the interface signature spells out
  the struct name, not the individual types, so collecting those types for the
  import list produced an import the file never used and a generated package
  that did not compile.
- The four-argument threshold is written down once, as `gen.Query`'s
  `UsesParamStruct` method, and everything that depends on it reads it there:
  the method signature and the struct definition, the `Querier` interface and
  its import list, and the check that reserves the name `XxxParams` at package
  level. Those three sites each carried their own copy of the rule, which is
  how the import list came to disagree with the signature in the first place;
  a fourth copy decided whether a genuine name collision was reported at all.
- `pgc version` prints the real version again: the constant had been left at
  `0.5.1` through the 0.6.0 release.

## [0.6.0] - 2026-07-12

### Security
- The wire protocol client no longer trusts message field counts blindly: a
  `DataRow`, `ParameterDescription` or `RowDescription` with a negative count
  (for example `0xffff` read as `int16`) returns an error instead of panicking.
- A truncated authentication (`R`) message is rejected instead of being read as
  `AuthenticationOk` (its zeroed code).
- The SCRAM iteration count is bounded (ceiling `1<<24`; real servers use
  ~4096), so a hostile server cannot force unbounded PBKDF2 work, and a server
  nonce that merely equals the client nonce (no server suffix) is rejected.
- `migrate` pins `search_path` to `public` and fully qualifies the
  `pgc_migrations` bookkeeping table, so a decoy table in another schema cannot
  shadow the real migration history and hide pending migrations.

### Fixed
- Generated identifiers are always valid, compilable Go: `CamelCase` now
  capitalizes on a rune boundary (a non-ASCII column name is no longer mangled),
  drops non-identifier runes, and prefixes a leading digit or an empty result
  with `X`. A quoted PostgreSQL name that is not a valid Go identifier no longer
  produces code that fails to compile.
- The migration statement splitter understands `E'...'` escape strings, so a
  backslash-escaped quote with an embedded semicolon no longer splits a
  statement and breaks a no-transaction migration.
- Parameter-name inference reads a quoted identifier with a doubled quote whole
  (`"user""id"` is `user"id`), instead of truncating at the first inner quote.
- Two custom types from different packages that share a base name now get
  distinct selectors and explicit import aliases, and an import path element
  with a dash yields a valid selector, so the generated import block compiles.

## [0.5.1] - 2026-07-11

### Fixed
- With `json_tags` enabled, an embedded struct's json tag now follows the Go
  field name (its `as` alias when given) instead of the source table name. A
  query with `-- embed: users as Author` now tags the field `json:"author"`
  rather than `json:"users"`, so the tag matches the field a caller sees.
  Regular columns are unchanged.

## [0.5.0] - 2026-07-11

### Added
- `sslrootcert` in the connection URL: verify the server's certificate
  chain against a provider-issued CA file instead of the system roots -
  the usual arrangement for managed production databases. New `verify-ca`
  mode checks the chain without the host name; `require` with an
  `sslrootcert` is promoted to `verify-ca`, matching the standard
  connection-parameter behavior.

### Fixed
- A TLS negotiation failure now surfaces as a clean error instead of a
  panic.

## [0.4.1] - 2026-07-11

### Fixed
- `pgc migrate` no longer applies the 30-second protocol deadline to
  migration statements: an index build or a backfill now waits for as long
  as the server needs instead of killing the connection mid-DDL. Dead
  peers are still caught by TCP keepalives.

## [0.4.0] - 2026-07-11

### Added
- Every enum gets three companions - `Valid()`, `<Enum>Values()` and
  `Parse<Enum>(string)` - so application-side validation regenerates
  together with the schema and can never go stale after
  `ALTER TYPE ... ADD VALUE`.

### Changed
- Model reuse and `-- embed:` now match the table's full column **set** in
  any order, not only in physical attnum order. After
  `ALTER TABLE ADD COLUMN` the attnum order stops matching what a human
  writes; Scan arguments follow the SELECT order, mapped onto the right
  struct fields, so correctness is unchanged. The embed mismatch error now
  explains the rule instead of surfacing as a duplicate-field complaint.

## [0.3.1] - 2026-07-11

### Fixed
- `querier.go` no longer imports packages that only row struct fields use
  (an unused `"time"` import broke the build when a row carried a
  timestamp); the interface mentions structs by name alone.

## [0.3.0] - 2026-07-11

### Added
- `pgc migrate` applies the plain-SQL files of the migrations directory
  exactly once each, in name order, over pgc's own wire client - no
  external migration tool needed. Each file runs in its own transaction
  together with its bookkeeping row in `pgc_migrations`; a
  `-- pgc: no-transaction` first line opts a file out for statements
  PostgreSQL refuses inside transactions. File hashes are recorded and
  editing an applied file warns forever; out-of-order files apply with a
  warning; the whole run holds an advisory lock so concurrent runs queue.
  Forward-only by design - no down migrations.
- `pgc migrate status` lists applied and pending files.
- The `migrations` key in pgc.json names the directory (default
  `migrations`).

## [0.2.1] - 2026-07-11

### Added
- A step-by-step tutorial (`TUTORIAL.md`, Ukrainian `TUTORIAL.UK.md`):
  Docker database with compose, migrations, the full annotation language,
  generation, usage, the change loop, CI and troubleshooting - every
  command verified end to end on a clean machine.

### Fixed
- `$1 = ANY(col)` and `$1 = ALL(col)` now name the parameter after the
  column; `ANY`/`ALL`/`SOME`/`EXISTS`/`DISTINCT` can no longer be picked
  up as parameter names.

## [0.2.0] - 2026-07-11

### Added
- One-dimensional arrays of the basic types map to plain Go slices
  (`bigint[]` to `[]int64`), scanned and sent through generated adapters in
  `pgarray.go` that speak the array text format - no driver-specific array
  support needed. A nil slice is NULL; NULL elements and multidimensional
  arrays are rejected with a clear error.
- `-- embed: <table> [as <Field>]` nests a joined table's full row as its
  model struct inside the query's row struct.
- Go types from other modules in overrides and the `types` map, written
  with their full import path (`example.com/shop/money.Amount`).
- `"json_tags": true` adds `json:"column_name"` tags to model and row
  structs.
- `"interface": true` emits `querier.go` with a `Querier` interface that
  `*Queries` satisfies.
- The `rename` map accepts schema-qualified table names
  (`"audit.users": "AuditUser"`).
- Parameter names are inferred from `= ANY($1)` / `ALL($1)` comparisons.

### Fixed
- Domains now resolve to their base types instead of failing as
  unsupported.
- Two same-named tables from different schemas (or any other generated name
  collision) are reported as an error instead of emitting invalid Go.

## [0.1.0] - 2026-07-10

Initial release.

### Added
- `pgc generate` and `pgc check`: compile annotated SQL queries into a
  type-safe Go package, using a live development database as the type
  oracle - statements are prepared and described over the wire protocol,
  never executed and never parsed by pgc itself.
- Query annotations: `-- name: <Name> :one|:many|:iter|:exec|:execrows`,
  doc comments that become godoc, `-- override:` for per-column and
  per-parameter types and nullability, `-- param:` for explicit argument
  names.
- Parameter names inferred from the SQL (`id = $1`, INSERT column lists,
  `LIMIT`/`OFFSET`); `argN` as the fallback.
- Result shapes: a full table row returns the table's model struct, a
  projection returns a per-query row struct, a single column returns a bare
  value; up to three arguments stay positional, four or more become a
  params struct.
- `:iter` streams rows as an `iter.Seq2[T, error]` sequence.
- PostgreSQL enums become named string types with one constant per label.
- Nullability from the catalog (`pointer` or `sqlnull` rendering);
  expressions default to nullable; outer joins produce a warning asking
  for explicit overrides.
- `pgc describe`: print the parameter and column types of any statement.
- `pgc.json` configuration: queries dir, output dir and package, nullable
  mode, per-type Go replacements, table renames. The connection URL comes
  only from `PGC_DATABASE_URL`/`DATABASE_URL`/`-d`.
- Zero third-party dependencies in the tool and in the generated code:
  pgc speaks the wire protocol (SCRAM-SHA-256, MD5 and cleartext
  authentication, optional TLS) and the generated package imports only the
  standard library.
