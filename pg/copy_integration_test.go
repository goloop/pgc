//go:build integration

package pg_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/goloop/pgc/pg"
)

func TestIntegrationCopy(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE cargo(id int PRIMARY KEY, txt text NOT NULL)")
	const load = "COPY cargo FROM STDIN WITH (FORMAT csv)"
	const dump = "COPY (SELECT * FROM cargo ORDER BY id) TO STDOUT WITH (FORMAT csv)"
	var in, out bytes.Buffer
	for i := range 4000 {
		fmt.Fprintf(&in, "%d,\"row,%d %s\"\n", i, i, strings.Repeat("т", 20))
	}
	original := in.String()
	if n, err := pg.CopyFrom(ctx, c, load, &in); err != nil || n != 4000 {
		t.Fatal(n, err)
	}
	if n, err := pg.CopyTo(ctx, c, dump, &out); err != nil || n != 4000 || out.String() != original {
		t.Fatal(n, out.Len(), err)
	}
	if n, err := pg.CopyFrom(ctx, c, load, strings.NewReader("")); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	var binary bytes.Buffer
	if n, err := pg.CopyTo(ctx, c, "COPY cargo TO STDOUT BINARY", &binary); err != nil || n != 4000 {
		t.Fatal(n, err)
	}
	run(t, c, "TRUNCATE cargo")
	if n, err := pg.CopyFrom(ctx, c, "COPY cargo FROM STDIN BINARY", &binary); err != nil || n != 4000 {
		t.Fatal(n, err)
	}
	out.Reset()
	if n, err := pg.CopyTo(ctx, c, dump, &out); err != nil || n != 4000 || out.String() != original {
		t.Fatal(n, out.Len(), err)
	}
}

func TestIntegrationCopyTx(t *testing.T) {
	ctx := t.Context()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE cargo(id int CONSTRAINT cargo_key PRIMARY KEY)")
	const load = "COPY cargo FROM STDIN"
	for _, commit := range []bool{false, true} {
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		n, err := pg.CopyFromTx(ctx, tx, load, iotest.OneByteReader(strings.NewReader("1\n2\n")))
		if n != 2 || err != nil {
			t.Fatal(n, err)
		}
		run(t, tx, "SAVEPOINT upload")
		n, err = pg.CopyFromTx(ctx, tx, load, strings.NewReader("3\n1\n"))
		var se *pg.Error
		if n != 0 || !errors.As(err, &se) || se.ConstraintName != "cargo_key" || errors.Is(err, pg.ErrOutcomeUnknown) {
			t.Fatal(n, err)
		}
		run(t, tx, "ROLLBACK TO upload")
		var out bytes.Buffer
		n, err = pg.CopyToTx(ctx, tx, "COPY (SELECT id FROM cargo ORDER BY id) TO STDOUT", &out)
		if n != 2 || err != nil || out.String() != "1\n2\n" {
			t.Fatal(n, out.String(), err)
		}
		want := 0
		if commit {
			err = tx.Commit()
			want = 2
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM cargo").Scan(&count); err != nil || count != want {
			t.Fatal(count, err)
		}
	}
}

type shortWriter struct{ err error }

func (w shortWriter) Write([]byte) (int, error) { return 0, w.err }

type repeatBadInput struct{}

func (repeatBadInput) Read(p []byte) (int, error) {
	for i := 0; i < len(p); i += 2 {
		p[i], p[i+1] = 'x', '\n'
	}
	return len(p), nil
}

func TestIntegrationCopyErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	c := session(t, database(t))
	run(t, c, "CREATE TEMP TABLE cargo(id int)")
	const load = "COPY cargo FROM STDIN"
	const dump = "COPY (SELECT generate_series(1,128)) TO STDOUT"
	appErr := errors.New("private source path")
	n, err := pg.CopyFrom(ctx, c, load, io.MultiReader(strings.NewReader("1\n"), iotest.ErrReader(appErr)))
	var se *pg.Error
	if n != 0 || !errors.Is(err, appErr) || !errors.As(err, &se) || strings.Contains(se.Message, appErr.Error()) || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatal(n, err)
	}
	var count int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM cargo").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	// No EOF is forthcoming. The server's rejection must stop the upload.
	n, err = pg.CopyFrom(ctx, c, load, repeatBadInput{})
	if n != 0 || !errors.As(err, &se) || se.Code != "22P02" || errors.Is(err, pg.ErrOutcomeUnknown) {
		t.Fatal(n, err)
	}
	if n, err = pg.CopyTo(ctx, c, dump, shortWriter{appErr}); n != 0 || !errors.Is(err, appErr) {
		t.Fatal(n, err)
	}
	if n, err = pg.CopyTo(ctx, c, dump, shortWriter{}); n != 0 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(n, err)
	}
	if n, err = pg.CopyTo(ctx, c, "COPY (SELECT 1/(i-3) FROM generate_series(1,5)i) TO STDOUT", io.Discard); n != 0 || !errors.As(err, &se) || se.Code != "22012" {
		t.Fatal(n, err)
	}
	for _, bad := range []string{"INSERT INTO cargo VALUES(1)", "COPY invalid syntax", load + "; DELETE FROM cargo", dump} {
		if _, err := pg.CopyFrom(ctx, c, bad, strings.NewReader("1\n")); err == nil || errors.Is(err, driver.ErrBadConn) {
			t.Fatal(bad, err)
		}
		if err := c.PingContext(ctx); err != nil {
			t.Fatal(bad, err)
		}
	}
	if _, err := pg.CopyTo(ctx, c, load, io.Discard); err == nil {
		t.Fatal("unexpected direction accepted")
	}
	if err := c.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationCancelCopy(t *testing.T) {
	db := database(t)
	c := session(t, db)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	n, err := pg.CopyTo(ctx, c, "COPY (SELECT pg_sleep(4)) TO STDOUT", io.Discard)
	if n != 0 || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(n, err)
	}
	c.Close()
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type cancelReader struct{ stop context.CancelFunc }

func (r cancelReader) Read(b []byte) (int, error) {
	r.stop()
	return copy(b, "1\n"), io.EOF
}

func TestIntegrationCancelCopyInput(t *testing.T) {
	db := database(t)
	c := session(t, db)
	run(t, c, "CREATE TEMP TABLE cargo(id int)")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, err := pg.CopyFrom(ctx, c, "COPY cargo FROM STDIN", cancelReader{cancel})
	if n != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, driver.ErrBadConn) {
		t.Fatal(n, err)
	}
	c.Close()
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}
