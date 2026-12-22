//go:build integration

package main

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"
	"time"

	cli "github.com/goloop/pgc/internal/migrate"
	"github.com/goloop/pgc/migrate"
)

func TestIntegrationEmbedded(t *testing.T) {
	conn, dsn := freshDB(t)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	const first = "CREATE TABLE letters (id INT PRIMARY KEY); SELECT pg_sleep(0.2);"
	source := fstest.MapFS{"01.sql": {Data: []byte(first)}}
	initial, err := migrate.Status(ctx, dsn, source)
	if err != nil || len(initial) != 1 || initial[0].State != "pending" || one(t, conn, "SELECT to_regclass('public.pgc_migrations') IS NULL") != "t" {
		t.Fatalf("initial=%v err=%v", initial, err)
	}
	type outcome struct {
		result *migrate.Result
		err    error
	}
	done := make(chan outcome, 2)
	for range 2 {
		go func() {
			res, err := migrate.Apply(ctx, dsn, source, migrate.Options{})
			done <- outcome{res, err}
		}()
	}
	n := 0
	for range 2 {
		out := <-done
		if out.err != nil {
			t.Fatal(out.err)
		}
		n += len(out.result.Applied)
	}
	if n != 1 {
		t.Fatalf("concurrent runs applied %d files", n)
	}
	dir := files(t, map[string]string{"01.sql": first})
	list, err := cli.Status(conn, dir)
	if err != nil || len(list) != 1 || list[0].State != "applied" {
		t.Fatalf("CLI history=%v err=%v", list, err)
	}
	source["01.sql"].Data = []byte(first + "\n")
	source["02.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO letters VALUES (1);")}
	if _, err := migrate.Apply(ctx, dsn, source, migrate.Options{}); err == nil {
		t.Fatal("accepted drift")
	}
	if one(t, conn, "SELECT count(*) FROM letters") != "0" {
		t.Fatal("wrote after drift")
	}
	source["01.sql"].Data = []byte(first)
	source["03.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO letters VALUES (2); SELECT 1/0;")}
	res, err := migrate.Apply(ctx, dsn, source, migrate.Options{})
	if err == nil || res == nil || len(res.Applied) != 1 || res.Applied[0] != "02.sql" || one(t, conn, "SELECT sum(id) FROM letters") != "1" {
		t.Fatalf("rollback result=%v err=%v", res, err)
	}
	source["03.sql"].Data = []byte("INSERT INTO letters VALUES (2); SELECT pg_sleep(20);")
	start := time.Now()
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := migrate.Apply(short, dsn, source, migrate.Options{}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("cancellation took %v, err=%v", time.Since(start), err)
	}
	source["03.sql"].Data = []byte("INSERT INTO letters VALUES (2);")
	source["04.sql"] = &fstest.MapFile{Data: []byte("-- pgc: no-transaction\nCREATE INDEX CONCURRENTLY letters_idx ON letters (id);")}
	res, err = migrate.Apply(ctx, dsn, source, migrate.Options{LockTimeout: 3 * time.Second})
	if err != nil || len(res.Applied) != 2 || one(t, conn, "SELECT sum(id) FROM letters") != "3" {
		t.Fatalf("retry result=%v err=%v", res, err)
	}
}
