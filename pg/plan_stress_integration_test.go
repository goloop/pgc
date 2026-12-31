//go:build integration

package pg_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goloop/pgc/pg"
)

// Keep DDL on a separate connector. Half the queries have a stable
// result type during ALTER, the rest require result revalidation.
// Every successful row must belong to the original caller.
func TestIntegrationConcurrentPlanChanges(t *testing.T) {
	for _, conservative := range []bool{false, true} {
		t.Run(fmt.Sprintf("conservative=%t", conservative), func(t *testing.T) {
			stressPlans(t, conservative)
		})
	}
}

func stressPlans(t *testing.T, conservative bool) {
	const workers, connections = 32, 8
	name := fmt.Sprintf("plan_changes_%d", time.Now().UnixNano())
	ddl := session(t, database(t))
	killer := session(t, database(t))
	run(t, ddl, "CREATE TABLE "+name+"(id bigint PRIMARY KEY, v timestamp, payload bytea)")
	defer run(t, ddl, "DROP TABLE "+name)
	db := configured(t, func(cfg *pg.Config) {
		cfg.ConservativePlans = conservative
		cfg.RuntimeParams["application_name"] = name
		cfg.RuntimeParams["timezone"] = "UTC"
	})
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	defer db.Close()

	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	var completed, changed, cancelled, terminated, stale, disconnects, unavailable atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		types := []string{"timestamptz", "timestamp"}
		for ctx.Err() == nil {
			sqlType := types[changed.Load()%2]
			_, err := ddl.ExecContext(t.Context(), "TRUNCATE "+name+"; ALTER TABLE "+name+" ALTER v TYPE "+sqlType)
			if err != nil {
				t.Error(err)
				stop()
				return
			}
			changed.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		// Only sessions opened by this subtest are eligible.
		const terminate = `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			WHERE datname = current_database() AND usename = current_user
			AND application_name = $1 AND backend_type = 'client backend'
			ORDER BY (state = 'active') DESC LIMIT 1`
		for ctx.Err() == nil {
			time.Sleep(70 * time.Millisecond)
			var killed bool
			err := killer.QueryRowContext(t.Context(), terminate, name).Scan(&killed)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				t.Error(err)
				stop()
				return
			}
			if killed {
				terminated.Add(1)
			}
		}
	}()

	const wall = "2026-02-03 12:00:00.123456"
	const instant = "2026-02-03 07:00:00.123456"
	value := time.Date(2026, 2, 3, 12, 0, 0, 123456000, time.FixedZone("east", 5*3600))
	prefix := "INSERT INTO " + name + " VALUES ($1,$2,$3) RETURNING id,pg_typeof(v)::text,"
	queries := []string{prefix + "v::text,payload", prefix + "v,payload"}
	wg.Add(workers)
	for worker := range workers {
		go func() {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				token := int64(worker)<<32 | int64(i)
				data := binary.BigEndian.AppendUint64(nil, uint64(token))
				var got int64
				var typ string
				var stamp any
				var payload []byte
				request := ctx
				var cancel context.CancelFunc
				if (i+worker)%5 == 0 {
					request, cancel = context.WithTimeout(ctx, time.Duration(1+worker%4)*500*time.Microsecond)
				}
				err := db.QueryRowContext(request, queries[(i+worker)%2], token, value, data).Scan(&got, &typ, &stamp, &payload)
				if cancel != nil {
					cancel()
				}
				if err != nil {
					var se *pg.Error
					errors.As(err, &se)
					switch {
					case err == driver.ErrBadConn:
						// The pool can exhaust its retries when consecutive
						// idle connections have been killed before checkout.
						unavailable.Add(1)
					case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), se != nil && se.Code == "57014":
						cancelled.Add(1)
					case se != nil && se.Code == "57P01", errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
						errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
						disconnects.Add(1)
					default:
						t.Errorf("unexpected error: %v", err)
						stop()
					}
					continue
				}
				if got != token || !bytes.Equal(payload, data) {
					t.Errorf("received another request's row: %d %x, expected %d %x", got, payload, token, data)
					stop()
					return
				}
				want, other := wall, instant
				if typ == "timestamp with time zone" {
					want, other = instant, wall
				} else if typ != "timestamp without time zone" {
					t.Errorf("unexpected type %s", typ)
					stop()
					return
				}
				var actual string
				switch v := stamp.(type) {
				case time.Time:
					actual = v.Format("2006-01-02 15:04:05.000000")
				case string:
					actual = v
					if typ == "timestamp with time zone" {
						want, other = want+"+00", other+"+00"
					}
				}
				if actual != want {
					// A fixed input OID can survive independent DDL when
					// the server accepts a cast and the result is text.
					if conservative || actual != other || (i+worker)%2 != 0 {
						t.Errorf("unexpected %s value %q, want %q", typ, actual, want)
						stop()
						return
					}
					stale.Add(1)
				}
				completed.Add(1)
			}
		}()
	}
	wg.Wait()
	t.Logf("ok=%d alters=%d kills=%d disconnects=%d unavailable=%d cancelled=%d stale=%d", completed.Load(),
		changed.Load(), terminated.Load(), disconnects.Load(), unavailable.Load(), cancelled.Load(), stale.Load())
	if completed.Load() == 0 || changed.Load() < 2 || terminated.Load() == 0 || cancelled.Load() == 0 {
		t.Error("incomplete workload")
	}
}
