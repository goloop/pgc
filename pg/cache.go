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
	"time"

	"github.com/goloop/pgc/internal/pgtype"
	"github.com/goloop/pgc/internal/pgwire"
)

// Cap retained SQL and metadata independently of the configured entry
// count. A single large statement remains usable through an unnamed batch.
const maxPlanBytes = 8 << 20

// A plan owns the result formats chosen from its own description.
type cacheEntry struct {
	pgwire.Plan
	query string
	size  int
}

// Each physical connection has a single owner. No cache lock is needed.
type statementCache struct {
	capacity int
	serial   uint64
	entries  map[string]*list.Element
	order    list.List
	bytes    int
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
		s.order.MoveToFront(e)
		return e.Value.(*cacheEntry)
	}
	return nil
}

func (s *statementCache) name(query string) string {
	if s.capacity <= 0 || len(query) > 64<<10 {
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

func resultFormats(columns []pgwire.Column) []int16 {
	var formats []int16
	for i, col := range columns {
		if pgtype.Binary(col.TypeOID) {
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
	for _, col := range st.Columns {
		size += len(col.Name)
	}
	plan.Formats = resultFormats(st.Columns)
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
	if s != nil {
		switch {
		case s.Discarded():
			c.cache.clear()
		case s.Deallocated():
			// The command tag omits the name. Protocol Close also
			// succeeds for a statement that has already been removed.
			for c.cache.order.Len() > 0 {
				c.cache.remove(c.cache.order.Back())
			}
		}
	}
	if e := c.cache.entries[query]; e != nil && err != nil && err != io.EOF {
		var se *Error
		if errors.As(err, &se) && len(se.Code) == 5 {
			switch se.Code[:2] {
			case "0A", "26", "42", "XX":
				c.cache.remove(e)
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
		for _, id := range plan.Statement.ParamOIDs {
			if pgtype.Name(id) == "" {
				// Database-local types can disappear and be recreated.
				s.pending = append(s.pending, plan.Name)
				return
			}
		}
		s.put(query, plan)
	} else if plan.Parsed {
		s.pending = append(s.pending, plan.Name)
	}
}

func (c *Conn) describe(ctx context.Context, query string) (*cacheEntry, error) {
	// Explicit Prepare validates against the current schema, even when
	// another handle already executed this text on the same connection.
	if e := c.cache.entries[query]; e != nil {
		c.cache.remove(e)
	}
	plan := &cacheEntry{Plan: pgwire.Plan{Name: c.cache.planName(query)}}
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

func (c *Conn) extended(ctx context.Context, query string, args []driver.NamedValue) (*pgwire.Stream, error) {
	if needsDescription(args) {
		s, err := c.typed(ctx, query, args)
		if err != nil {
			return nil, c.observe(s, query, err)
		}
		return s, nil
	}
	params, err := encode(args, nil, nil)
	if err != nil {
		return nil, err
	}
	if plan := c.cache.lookup(query); plan != nil {
		idle := c.wire.TxStatus() == 'I'
		s, err := c.wire.Execute(ctx, &plan.Plan, query, params.values)
		if err == nil {
			return s, nil
		}

		// Only a failed lookup of this name, before BindComplete, proves
		// that no input function or Execute ran. SQL can raise 26000 too.
		se, server := err.(*Error)
		missing := s == nil && server && se.Code == "26000" && se.Routine == "FetchPreparedStatement" && se.Where == "" && c.wire.Ready()
		if !missing {
			return nil, c.observe(s, query, err)
		}
		c.cache.forget(c.cache.entries[query])
		if !idle || c.wire.TxStatus() != 'I' || ctx.Err() != nil {
			return nil, err
		}
		// Fall through once, with the same encoded values. A failed fresh
		// Parse or Bind is returned directly.
	}
	var s *pgwire.Stream
	if name := c.cache.planName(query); name == "" {
		s, err = c.wire.Execute(ctx, &pgwire.Plan{}, query, params.values)
	} else {
		plan := &cacheEntry{Plan: pgwire.Plan{Name: name}}
		s, err = c.wire.Execute(ctx, &plan.Plan, query, params.values)
		c.cache.remember(query, plan)
	}
	if err != nil {
		return nil, c.observe(s, query, err)
	}
	return s, nil
}
