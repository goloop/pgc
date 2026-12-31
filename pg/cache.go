package pg

import (
	"container/list"
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goloop/pgc/internal/pgtype"
	"github.com/goloop/pgc/internal/pgwire"
)

// Cap retained SQL and metadata independently of the configured entry
// count. A single large statement remains usable through an unnamed batch.
const (
	maxPlanBytes  = 8 << 20
	maxQueryBytes = 64 << 10
	// The server has no DDL notification for independent sessions. Bound
	// the lifetime of the original parameter OIDs, even on a hot plan.
	maxPlanAge = time.Minute
)

// A plan owns the result formats chosen from its own description.
type cacheEntry struct {
	pgwire.Plan
	query      string
	size       int
	parsedAt   time.Time
	custom     map[uint32]pgtype.Type
	setsConfig bool
}

// Each physical connection has a single owner. No cache lock is needed.
type statementCache struct {
	capacity         int
	conservative     bool
	integerDatetimes bool
	schema           *atomic.Uint64
	generation       uint64
	txSchema         bool
	txSettings       bool
	serial           uint64
	entries          map[string]*list.Element
	order            list.List
	bytes            int
	// Statements removed while a stream is active can be closed only at
	// the next ReadyForQuery boundary.
	pending []string
}

func (s *statementCache) clear() {
	s.entries = nil
	s.order.Init()
	s.bytes = 0
	s.pending = nil
}

func (s *statementCache) lookup(query string) *cacheEntry {
	if e := s.entries[query]; e != nil {
		plan := e.Value.(*cacheEntry)
		if time.Since(plan.parsedAt) >= maxPlanAge {
			s.remove(e)
			return nil
		}
		s.order.MoveToFront(e)
		return plan
	}
	return nil
}

func (s *statementCache) name(query string) string {
	if s.capacity <= 0 || len(query) > maxQueryBytes {
		return ""
	}
	s.serial++
	return "pgc_" + strconv.FormatUint(s.serial, 36)
}

func (s *statementCache) forget(e *list.Element) {
	entry := e.Value.(*cacheEntry)
	delete(s.entries, entry.query)
	s.order.Remove(e)
	s.bytes -= entry.size
}

func (s *statementCache) remove(e *list.Element) {
	s.pending = append(s.pending, e.Value.(*cacheEntry).Name)
	s.forget(e)
}

func (s *statementCache) invalidate() {
	for s.order.Len() != 0 {
		s.remove(s.order.Back())
	}
}

func (s *statementCache) schemaChanged() {
	s.invalidate()
	if s.schema != nil {
		s.generation = s.schema.Add(1)
	}
}

func (s *statementCache) refresh() {
	if s.schema != nil {
		if current := s.schema.Load(); current != s.generation {
			s.invalidate()
			s.generation = current
		}
	}
}

func (s *statementCache) newPlan(query string) *cacheEntry {
	p := &cacheEntry{Plan: pgwire.Plan{Name: s.planName(query)}}
	if p.Name != "" {
		p.parsedAt = time.Now()
	}
	return p
}

func (s *statementCache) resultFormats(columns []pgwire.Column) []int16 {
	var formats []int16
	for i, col := range columns {
		if pgtype.Binary(col.TypeOID, s.integerDatetimes) {
			if formats == nil {
				formats = make([]int16, len(columns))
			}
			formats[i] = 1
		}
	}
	return formats
}

func (s *statementCache) put(query string, plan *cacheEntry) {
	st := plan.Statement
	size := len(query) + len(st.ParamOIDs)*4 + len(st.Columns)*48 + 256
	// Reserve room even for database-local types first resolved by a
	// later call with a structured value in place of a scalar or NULL.
	for _, id := range st.ParamOIDs {
		if pgtype.Name(id) == "" {
			size += 64
		}
	}
	for _, col := range st.Columns {
		size += len(col.Name)
	}
	if plan.Formats == nil {
		plan.Formats = s.resultFormats(st.Columns)
	}
	if size > maxPlanBytes {
		s.pending = append(s.pending, plan.Name)
		plan.Name = ""
		return
	}
	if s.entries == nil {
		s.entries = make(map[string]*list.Element)
	}
	for s.order.Len() >= s.capacity || s.bytes+size > maxPlanBytes {
		s.remove(s.order.Back())
	}
	// A query may be a small substring of a much larger script.
	plan.query = strings.Clone(query)
	plan.setsConfig = setsConfig(query)
	plan.size = size
	s.entries[plan.query] = s.order.PushFront(plan)
	s.bytes += size
}

// Failed cleanup retires the connection. Never let an infrastructure
// failure replace the execution error or turn it into an implicit retry.
func (c *Conn) releasePlans() {
	if len(c.cache.pending) == 0 || !c.wire.Ready() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for names := range slices.Chunk(c.cache.pending, 256) {
		if err := c.wire.CloseStatements(ctx, names); err != nil {
			_ = c.Close()
			break
		}
	}
	c.cache.pending = nil
}

// Observe completed commands and invalidate dependent result metadata on
// server errors, including datatype mismatches during revalidation.
func (c *Conn) observe(s *pgwire.Stream, query string, err error) error {
	var changes pgwire.PlanChanges
	if s != nil {
		changes = s.PlanChanges()
		switch {
		case s.Discarded():
			c.cache.clear()
		case s.Deallocated():
			// The command tag omits the name. Protocol Close also
			// succeeds for a statement that has already been removed.
			c.cache.invalidate()
		}
	}
	// Settings and DDL are transactional, prepared statements are not.
	// Retire plans parsed under temporary definitions on rollback (also
	// ROLLBACK TO), and after SET LOCAL or ON COMMIT DROP takes effect.
	cache := &c.cache
	var settings bool
	if e := cache.entries[query]; e != nil {
		settings = e.Value.(*cacheEntry).setsConfig
	} else {
		settings = setsConfig(query)
	}
	settings = settings || changes.Settings && !keepPlansOnSet(query)
	cache.txSchema = cache.txSchema || changes.Schema
	cache.txSettings = cache.txSettings || settings
	idle := c.wire.TxStatus() == 'I'
	if (idle || changes.Boundary) && (cache.txSchema || cache.txSettings) {
		if cache.txSchema {
			cache.schemaChanged()
		} else {
			cache.invalidate()
		}
		if idle {
			cache.txSchema, cache.txSettings = false, false
		}
	} else if changes.Schema || settings {
		cache.invalidate()
	}
	if err != nil && err != io.EOF {
		var se *Error
		if e := cache.entries[query]; e != nil && errors.As(err, &se) && len(se.Code) == 5 {
			switch se.Code[:2] {
			case "0A", "26", "42", "XX":
				cache.remove(e)
			}
		}
	}
	c.releasePlans()
	return err
}

// Track ParseComplete separately. Even when the next Bind or Describe
// fails, a successfully parsed statement must be closed or retained.
func (s *statementCache) remember(query string, plan *cacheEntry) {
	if plan.Name == "" {
		return
	}
	if plan.Statement != nil {
		if s.conservative && !plan.builtinInputs() {
			s.pending = append(s.pending, plan.Name)
			return
		}
		s.put(query, plan)
	} else if plan.Parsed {
		s.pending = append(s.pending, plan.Name)
	}
}

func (c *Conn) describe(ctx context.Context, query string) (*cacheEntry, error) {
	c.cache.refresh()
	// Explicit Prepare validates against the current schema, even when
	// another handle already executed this text on the same connection.
	if e := c.cache.entries[query]; e != nil {
		c.cache.remove(e)
	}
	plan := c.cache.newPlan(query)
	err := c.wire.Prepare(ctx, &plan.Plan, query)
	c.cache.remember(query, plan)
	c.releasePlans()
	return plan, err
}

// Scalar text is unambiguous. Bytes, times, slices and other structured
// parameters need the server's input types before they can be encoded.
func needsDescription(args []driver.NamedValue) bool {
	for _, arg := range args {
		if pgtype.NeedsType(0, arg.Value) {
			return true
		}
	}
	return false
}

// Only a direct backend diagnostic before BindComplete can identify a
// stale name or description. A nested query can produce the same codes.
func bindRejection(err error) (missing, changed bool) {
	se, ok := err.(*Error)
	if !ok || se.Where != "" || se.InternalQuery != "" {
		return false, false
	}
	switch se.Code {
	case "26000":
		missing = se.Routine == "FetchPreparedStatement" && (se.File == "" || se.File == "prepare.c")
	case "0A000":
		changed = se.Routine == "RevalidateCachedQuery" && (se.File == "" || se.File == "plancache.c")
	}
	return missing, changed
}

// A lookup failure precedes input conversion. Result revalidation runs
// later in Bind, after input functions and domain checks may have run.
func (plan *cacheEntry) builtinInputs() bool {
	for _, id := range plan.Statement.ParamOIDs {
		if pgtype.Name(id) == "" {
			return false
		}
	}
	return true
}

func (c *Conn) extended(ctx context.Context, query string, args []driver.NamedValue) (*pgwire.Stream, error) {
	call := execution{args: args, typed: needsDescription(args)}
	if !call.typed {
		var err error
		call.params, err = call.encode(nil, nil, false)
		if err != nil {
			return nil, err
		}
	}
	cache := &c.cache
	cache.refresh()
	if call.typed && cache.conservative {
		// Re-infer under the same locks as Bind, even for a *sql.Stmt.
		s, err := call.run(ctx, c, query, &cacheEntry{})
		if err != nil {
			return nil, c.observe(s, query, err)
		}
		return s, nil
	}
	if plan := cache.lookup(query); plan != nil {
		idle := c.wire.TxStatus() == 'I'
		s, err := call.run(ctx, c, query, plan)
		if err == nil {
			return s, nil
		}
		var missing, changed bool
		if s == nil && call.binding {
			missing, changed = bindRejection(err)
		}
		retry := missing || changed && plan.builtinInputs()
		if changed {
			// The first changed result is also evidence for sibling
			// plans and other connections, even if this transaction
			// must pass the error back to its caller.
			cache.schemaChanged()
		} else if missing {
			cache.forget(cache.entries[query])
		} else if s == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			// Even local conversion or input errors can indicate a stale
			// type. Evict without replaying an ambiguous error.
			cache.remove(cache.entries[query])
		}
		if retry && idle && ctx.Err() != nil {
			// The server finished before the cancellation reached it,
			// but there is no budget for a new Parse.
			return nil, c.observe(s, query, errors.Join(ctx.Err(), err))
		}
		if !retry || !idle || !c.wire.Ready() || c.wire.TxStatus() != 'I' {
			return nil, c.observe(s, query, err)
		}
	}
	// One fresh attempt. A second rejection is returned directly.
	plan := cache.newPlan(query)
	s, err := call.run(ctx, c, query, plan)
	if err != nil {
		if plan.Parsed && plan.Name != "" {
			cache.pending = append(cache.pending, plan.Name)
		}
		return nil, c.observe(s, query, err)
	}
	cache.remember(query, plan)
	return s, nil
}
