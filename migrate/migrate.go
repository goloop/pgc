// Package migrate runs pgc migrations from a trusted fs.FS. Applications
// can embed their SQL files and use the CLI's history and advisory lock
// without installing the pgc executable or extracting files to disk.
package migrate

import (
	"context"
	"errors"
	"io/fs"
	"time"

	engine "github.com/goloop/pgc/internal/migrate"
	"github.com/goloop/pgc/internal/pgwire"
)

// Result lists committed files in execution order and any cleanup warnings.
// Even on error, Result can report files committed earlier in the run.
type Result = engine.Result

// Migration describes a single pending, applied or inconsistent file.
type Migration = engine.Migration

// Options configure Apply. History drift always stops the run.
type Options struct {
	// LockTimeout bounds the wait for another migration run. The default
	// is ten minutes. Use a context deadline to limit the entire operation.
	LockTimeout time.Duration
}

// Apply runs the .sql files at the root of source in lexical order.
// Use fs.Sub to select a directory inside an embed.FS. Each transaction
// and its history record commit together. A first line containing
// "-- pgc: no-transaction" opts a file into the CLI's nontransactional
// protocol. Use pgc migrate resolve after reviewing an interrupted file.
func Apply(ctx context.Context, dsn string, source fs.FS, opts Options) (*Result, error) {
	if opts.LockTimeout < 0 {
		return nil, errors.New("migrate: negative lock timeout")
	}
	if opts.LockTimeout == 0 {
		opts.LockTimeout = 10 * time.Minute
	}
	return run(ctx, dsn, source, func(db engine.DB) (*Result, error) {
		return engine.RunFS(db, source, engine.Options{LockTimeout: opts.LockTimeout})
	})
}

// Status compares the .sql files at the root of source with the database
// without applying changes or creating the migration history table.
func Status(ctx context.Context, dsn string, source fs.FS) ([]Migration, error) {
	return run(ctx, dsn, source, func(db engine.DB) ([]Migration, error) {
		return engine.StatusFS(db, source)
	})
}

func run[T any](ctx context.Context, dsn string, source fs.FS, op func(engine.DB) (T, error)) (T, error) {
	var zero T
	if source == nil {
		return zero, errors.New("migrate: nil file system")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	cfg, err := pgwire.ParseURL(dsn)
	if err != nil {
		return zero, err
	}
	conn, err := pgwire.Dial(ctx, cfg)
	if err != nil {
		return zero, err
	}
	defer conn.Close()
	conn.SetOpTimeout(0)

	// Cancel an active query over the protocol's second connection. A
	// cancellation between requests must also prevent starting a new file.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		timeout, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Cancel(timeout)
		// Cancel is advisory and can race the start of a statement or
		// fail to connect. No further queries will reuse this session.
		conn.Abort()
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()
	result, err := op(session{ctx: ctx, Conn: conn})
	if err != nil && ctx.Err() != nil {
		return result, errors.Join(ctx.Err(), err)
	}
	return result, err
}

type session struct {
	ctx context.Context
	*pgwire.Conn
}

func (s session) Exec(sql string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.Conn.Exec(sql)
}

func (s session) Query(sql string) ([][]pgwire.Value, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	return s.Conn.Query(sql)
}
