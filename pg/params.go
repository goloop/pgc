package pg

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/goloop/pgc/internal/pgtype"
	"github.com/goloop/pgc/internal/pgwire"
)

// An execution owns the parameter values across a possible re-prepare.
// Reuse their bytes only if a fresh Parse inferred the same input types.
type execution struct {
	args    []driver.NamedValue
	typed   bool
	binding bool
	ids     []uint32
	params  parameters
}

func (call *execution) run(ctx context.Context, c *Conn, query string, plan *cacheEntry) (_ *pgwire.Stream, err error) {
	if !call.typed {
		call.binding = true
		return c.wire.Execute(ctx, &plan.Plan, query, call.params.values)
	}
	call.binding = false
	known := plan.Statement != nil
	binding, err := c.wire.BindPlan(ctx, &plan.Plan, query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := binding.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	ids := binding.Statement().ParamOIDs
	if len(call.args) != len(ids) {
		return nil, fmt.Errorf("pg: expected %d arguments, got %d", len(ids), len(call.args))
	}
	if !slices.Equal(call.ids, ids) {
		var missing []uint32
		for i, id := range ids {
			if pgtype.NeedsType(id, call.args[i].Value) && plan.custom[id].OID == 0 {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			resolved, err := lookupTypes(binding, missing)
			if err != nil {
				return nil, err
			}
			if plan.custom == nil {
				plan.custom = resolved
			} else {
				maps.Copy(plan.custom, resolved)
			}
		}
		call.params, err = call.encode(ids, plan.custom, known)
		if err != nil {
			return nil, err
		}
		call.ids = ids
	}
	if call.params.nulls {
		// array_nulls is not reported by ParameterStatus. A SET LOCAL,
		// set_config or backend switch can change it between statements.
		enabled := false
		err = binding.Inspect("SELECT pg_catalog.current_setting('array_nulls')", nil, func(row [][]byte) error {
			enabled = len(row) == 1 && string(row[0]) == "on"
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !enabled {
			return nil, errors.New("pg: a slice with NULL elements requires array_nulls=on")
		}
	}
	if !known {
		plan.Formats = c.cache.resultFormats(binding.Statement().Columns)
	}
	call.binding = true
	return binding.Execute(call.params.values, call.params.formats, plan.Formats)
}

type parameters struct {
	values  [][]byte
	formats []int16
	nulls   bool
}

func (call *execution) encode(ids []uint32, custom map[uint32]pgtype.Type, known bool) (parameters, error) {
	params := parameters{values: make([][]byte, len(call.args))}
	copied := false
	for i, arg := range call.args {
		if arg.Name != "" {
			return parameters{}, errors.New("pg: use positional parameters")
		}
		var typ pgtype.Type
		if len(ids) > 0 {
			typ = custom[ids[i]]
			if typ.OID == 0 {
				typ = pgtype.Lookup(ids[i])
			}
		}
		if known && typ.Element != 0 {
			items, err := pgtype.ArrayValues(arg.Value)
			if err != nil {
				return parameters{}, fmt.Errorf("pg: argument $%d: %w", i+1, err)
			}
			if items != nil {
				if !copied {
					call.args = slices.Clone(call.args)
					copied = true
				}
				arg.Value = items
				call.args[i] = arg
			}
		}
		p, err := typ.EncodeParameter(arg.Value)
		if err != nil {
			return parameters{}, fmt.Errorf("pg: argument $%d: %w", i+1, err)
		}
		if p.Binary {
			if params.formats == nil {
				params.formats = make([]int16, len(call.args))
			}
			params.formats[i] = 1
		}
		params.values[i] = p.Data
		params.nulls = params.nulls || p.NullTokens
	}
	return params, nil
}

// Resolve domains before choosing bytea, date or array encoding. Follow the
// element's domain chain as well, retaining the array's delimiter.
const typeQuery = `
WITH RECURSIVE types(original, id, array_id, delimiter) AS (
    SELECT t.oid, t.oid, 0::pg_catalog.oid, t.typdelim
    FROM pg_catalog.pg_type AS t WHERE t.oid OPERATOR(pg_catalog.=) ANY($1::pg_catalog.oid[])
  UNION ALL
    SELECT types.original,
           CASE WHEN t.typbasetype OPERATOR(pg_catalog.<>) 0 THEN t.typbasetype ELSE t.typelem END,
           CASE WHEN t.typbasetype OPERATOR(pg_catalog.<>) 0 THEN types.array_id ELSE t.oid END,
           CASE WHEN t.typbasetype OPERATOR(pg_catalog.<>) 0 THEN types.delimiter ELSE t.typdelim END
    FROM types JOIN pg_catalog.pg_type AS t ON t.oid OPERATOR(pg_catalog.=) types.id
    WHERE t.typbasetype OPERATOR(pg_catalog.<>) 0 OR (t.typcategory OPERATOR(pg_catalog.=) 'A' AND t.typelem OPERATOR(pg_catalog.<>) 0 AND types.array_id OPERATOR(pg_catalog.=) 0)
)
SELECT types.original, types.id, types.array_id, types.delimiter
FROM types JOIN pg_catalog.pg_type AS t ON t.oid OPERATOR(pg_catalog.=) types.id
WHERE t.typbasetype OPERATOR(pg_catalog.=) 0 AND (t.typcategory OPERATOR(pg_catalog.<>) 'A' OR t.typelem OPERATOR(pg_catalog.=) 0 OR types.array_id OPERATOR(pg_catalog.<>) 0)`

var errMissingType = errors.New("pg: parameter type no longer exists")

func lookupTypes(binding *pgwire.Binding, ids []uint32) (map[uint32]pgtype.Type, error) {
	value, err := pgtype.Lookup(1028).Encode(ids)
	if err != nil {
		return nil, err
	}
	resolved := make(map[uint32]pgtype.Type, len(ids))
	for _, id := range ids {
		resolved[id] = pgtype.Type{}
	}
	err = binding.Inspect(typeQuery, [][]byte{value}, func(row [][]byte) error {
		if len(row) != 4 || len(row[3]) != 1 {
			return errors.New("pg: invalid catalog result")
		}
		var fields [3]uint32
		for i := range fields {
			n, err := strconv.ParseUint(string(row[i]), 10, 32)
			if err != nil {
				return err
			}
			fields[i] = uint32(n)
		}
		if prev, ok := resolved[fields[0]]; !ok || prev.OID != 0 {
			return errors.New("pg: unexpected type in catalog result")
		}
		t := pgtype.Lookup(fields[1])
		if fields[2] != 0 {
			t = pgtype.Type{OID: fields[2], Element: fields[1], Delimiter: row[3][0]}
		}
		resolved[fields[0]] = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if resolved[id].OID == 0 {
			return nil, errMissingType
		}
	}
	return resolved, nil
}
