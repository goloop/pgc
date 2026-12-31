// Package compile orchestrates one pgc run: parse the query files, ask the
// live database to describe every statement, resolve OIDs through the
// catalog, decide names and Go types, and hand a fully resolved model to
// gen. All policy lives here; gen only renders.
package compile

import (
	"fmt"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/goloop/pgc/internal/catalog"
	"github.com/goloop/pgc/internal/config"
	"github.com/goloop/pgc/internal/gen"
	"github.com/goloop/pgc/internal/pgwire"
)

// DB is the slice of pgwire.Conn that compilation needs; tests substitute a
// fake.
type DB interface {
	Describe(query string) (*pgwire.Statement, error)
	Query(sql string) ([][]pgwire.Value, error)
}

// Result carries the rendered files plus any warnings worth showing.
type Result struct {
	Files    []gen.OutFile
	Warnings []string
}

// Described is one parsed query with what the server said about it.
type Described struct {
	Query     qfQuery
	Statement *pgwire.Statement
}

// Queries reads and parses the .sql files of a run. It touches no database,
// so both the live and the recorded paths start from the same list.
func Queries(cfg config.Config) ([]qfQuery, error) {
	return queryfileParse(cfg.Queries)
}

// Describe asks the server about every query and loads the slice of the
// system catalogs they touch. This is the only step that needs a database.
func Describe(db DB, queries []qfQuery) ([]Described, *catalog.Catalog, error) {
	var ds []Described
	var typeOIDs, tableOIDs []uint32
	for _, q := range queries {
		st, err := db.Describe(q.SQL)
		if err != nil {
			return nil, nil, fmt.Errorf("%s:%d: %s: %w", q.File, q.Line, q.Name, err)
		}
		typeOIDs = append(typeOIDs, st.ParamOIDs...)
		for _, col := range st.Columns {
			typeOIDs = append(typeOIDs, col.TypeOID)
			if col.TableOID != 0 {
				tableOIDs = append(tableOIDs, col.TableOID)
			}
		}
		ds = append(ds, Described{q, st})
	}

	cat, err := catalog.Load(db, typeOIDs, tableOIDs)
	if err != nil {
		return nil, nil, err
	}
	return ds, cat, nil
}

// Run compiles every query in cfg.Queries against the database behind db.
func Run(db DB, cfg config.Config) (*Result, error) {
	queries, err := Queries(cfg)
	if err != nil {
		return nil, err
	}
	ds, cat, err := Describe(db, queries)
	if err != nil {
		return nil, err
	}
	return Build(cfg, ds, cat)
}

// Build renders the package from queries the server has already described.
// The description may have come from a live connection or from a recorded
// snapshot; from here on nothing can tell the difference.
func Build(cfg config.Config, ds []Described, cat *catalog.Catalog) (*Result, error) {
	if !token.IsIdentifier(cfg.Package) || cfg.Package == "_" {
		return nil, fmt.Errorf("config: %q is not a Go package name; set "+
			"\"package\" (it defaults to the last element of \"out\")", cfg.Package)
	}
	c := &compiler{
		cfg: cfg, cat: cat,
		namer:       gen.NewNamer(cfg.Initialisms...),
		models:      map[uint32]gen.Model{},
		enums:       map[uint32]gen.Enum{},
		helpers:     map[string]bool{},
		typeImports: map[string]string{},
		importSel:   map[string]string{},
		// The generated files import these under their own names.
		selUsed: map[string]string{
			"context": "context", "iter": "iter", "time": "time",
			"json": "encoding/json", "sql": "database/sql",
		},
		importAlias: map[string]string{},
	}
	files := map[string]*gen.SrcFile{}
	var fileOrder []string
	for _, d := range ds {
		gq, err := c.compileQuery(d.Query, d.Statement)
		if err != nil {
			return nil, err
		}
		key := d.Query.File
		if files[key] == nil {
			base := filepath.Base(key)
			files[key] = &gen.SrcFile{
				Source: filepath.ToSlash(key),
				Out:    base + ".go",
			}
			fileOrder = append(fileOrder, key)
		}
		files[key].Queries = append(files[key].Queries, gq)
	}

	in := gen.Input{
		Package:       cfg.Package,
		Namer:         c.namer,
		TypeImports:   c.typeImports,
		ImportAliases: c.importAlias,
		JSONTags:      cfg.JSONTags,
		EmitInterface: cfg.Interface,
	}
	for _, m := range c.models {
		in.Models = append(in.Models, m)
	}
	sort.Slice(in.Models, func(i, j int) bool {
		return in.Models[i].Name < in.Models[j].Name
	})
	for _, e := range c.enums {
		in.Enums = append(in.Enums, e)
	}
	sort.Slice(in.Enums, func(i, j int) bool {
		return in.Enums[i].Name < in.Enums[j].Name
	})
	for h := range c.helpers {
		in.ArrayHelpers = append(in.ArrayHelpers, h)
	}
	sort.Strings(in.ArrayHelpers)
	for _, key := range fileOrder {
		in.Files = append(in.Files, *files[key])
	}

	if err := checkNameCollisions(in); err != nil {
		return nil, err
	}

	rendered, err := gen.Render(in)
	if err != nil {
		return nil, err
	}
	return &Result{Files: rendered, Warnings: c.warnings}, nil
}

// checkNameCollisions rejects generated packages where two type names
// collide - two same-named tables from different schemas, a model named
// like a row struct, and so on. Colliding silently would produce invalid Go.
func checkNameCollisions(in gen.Input) error {
	owners := map[string]string{
		"DBTX": "the generated plumbing", "Queries": "the generated plumbing",
		"Querier": "the generated plumbing", "New": "the generated plumbing",
	}
	// Methods of Queries live in their own namespace; WithTx is the one the
	// plumbing declares.
	methods := map[string]string{"WithTx": "the generated plumbing"}
	claim := func(name, owner string) error {
		if prev, ok := owners[name]; ok {
			return fmt.Errorf(
				"generated name %s collides: %s and %s; rename one, e.g. "+
					`"rename": {"schema.table": "Other"}`, name, prev, owner)
		}
		owners[name] = owner
		return nil
	}

	for _, m := range in.Models {
		if err := claim(m.Name, "the model of table "+m.Table); err != nil {
			return err
		}
		if err := checkFieldNames(in.Namer, m.Fields, "the model of table "+m.Table); err != nil {
			return err
		}
	}
	for _, e := range in.Enums {
		if err := claim(e.Name, "the enum "+e.DBName); err != nil {
			return err
		}
		for _, v := range e.Values {
			if err := claim(v.Name, fmt.Sprintf("the label %q of enum %s", v.Value, e.DBName)); err != nil {
				return err
			}
		}
		// The enum's companions are package-level names too.
		if err := claim(e.Name+"Values", "the values list of enum "+e.DBName); err != nil {
			return err
		}
		if err := claim("Parse"+e.Name, "the parser of enum "+e.DBName); err != nil {
			return err
		}
	}
	for _, f := range in.Files {
		for _, q := range f.Queries {
			if prev, ok := methods[q.Name]; ok {
				return fmt.Errorf("query %s collides with %s; rename the query",
					q.Name, prev)
			}
			methods[q.Name] = "the query " + q.Name
			if q.Ret.Kind == gen.RetRow {
				if err := claim(q.Ret.Type, "the row struct of "+q.Name); err != nil {
					return err
				}
			}
			if q.UsesParamStruct() {
				if err := claim(q.Name+"Params", "the params struct of "+q.Name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkFieldNames rejects a struct whose columns map to the same Go field:
// user_id and "user-ID" both become UserID, and two fields of one name is a
// struct that does not compile.
func checkFieldNames(n *gen.Namer, fields []gen.Field, owner string) error {
	seen := map[string]string{}
	for _, f := range fields {
		name := n.CamelCase(f.Name)
		if f.GoName != "" {
			name = f.GoName
		}
		if prev, ok := seen[name]; ok {
			return fmt.Errorf("%s: columns %q and %q both become the field %s; "+
				"rename one of them", owner, prev, f.Name, name)
		}
		seen[name] = f.Name
	}
	return nil
}

// unspokenColumns lists the result columns an outer join could turn NULL that
// the query has not settled: those that come from a table, that the catalog
// reports NOT NULL, and that carry no override. A column the author has
// spoken for - either way - is not one to be warned about again.
func (c *compiler) unspokenColumns(q qfQuery, st *pgwire.Statement) []string {
	outer := c.outerTables(q.SQL)

	var out []string
	for _, col := range st.Columns {
		if col.TableOID == 0 || !c.cat.NotNull(col.TableOID, col.Attnum) {
			continue
		}
		if outer != nil && !outer[col.TableOID] {
			continue
		}
		if overrideForColumn(q, col.Name) != nil {
			continue
		}
		out = append(out, col.Name)
	}
	return out
}

// outerTables reports which tables a query's joins can fill with NULLs, or nil
// when that cannot be narrowed down and every NOT NULL column is a candidate.
//
// A LEFT JOIN names the table it makes nullable, and that is the join people
// write; reading the name off it keeps the warning to the columns actually at
// risk, instead of asking for a "notnull" on every column of the inner side.
// RIGHT and FULL nullify a side the join does not name, so their presence
// gives the narrowing up rather than guessing at it - as does a table this
// catalog has never heard of.
func (c *compiler) outerTables(sql string) map[uint32]bool {
	if rightOrFullRe.MatchString(sql) {
		return nil
	}

	matches := leftJoinRe.FindAllStringSubmatch(sql, -1)
	if len(matches) == 0 || len(matches) != len(outerJoinRe.FindAllString(sql, -1)) {
		// None, or one that joins a subquery or a quoted name.
		return nil
	}

	oids := map[uint32]bool{}
	for _, m := range matches {
		tables := c.tablesNamed(m[1])
		if len(tables) == 0 {
			return nil
		}
		// A namesake from another schema only matters to a query that
		// returns its columns too; then the warning covers both.
		for _, t := range tables {
			oids[t.OID] = true
		}
	}
	return oids
}

type compiler struct {
	cfg         config.Config
	cat         *catalog.Catalog
	namer       *gen.Namer           // the one speller of every generated identifier
	models      map[uint32]gen.Model // tables emitted as model structs
	enums       map[uint32]gen.Enum  // enum types emitted alongside models
	helpers     map[string]bool      // array adapters in use
	typeImports map[string]string    // custom type expr to import path
	importSel   map[string]string    // import path to chosen package selector
	selUsed     map[string]string    // selector to the import path that owns it
	importAlias map[string]string    // import path to alias (only when needed)
	warnings    []string
}

var outerJoinRe = regexp.MustCompile(`(?i)\b(left|right|full)\s+(outer\s+)?join\b`)

// leftJoinRe captures the table a LEFT JOIN brings in - the side the join can
// fill with NULLs. The name may be schema-qualified and may be followed by an
// alias, which is not captured because only the table is looked up.
var leftJoinRe = regexp.MustCompile(
	`(?i)\bleft\s+(?:outer\s+)?join\s+([a-zA-Z_][\w$]*(?:\.[a-zA-Z_][\w$]*)?)`)

// rightOrFullRe finds the join kinds whose nullable side is not the table the
// join names: RIGHT nullifies what came before it, FULL nullifies both.
var rightOrFullRe = regexp.MustCompile(`(?i)\b(right|full)\s+(outer\s+)?join\b`)

// compileQuery resolves one query's parameters, result shape and doc.
func (c *compiler) compileQuery(q qfQuery, st *pgwire.Statement) (gen.Query, error) {
	fail := func(err error) (gen.Query, error) {
		return gen.Query{}, fmt.Errorf("%s:%d: %s: %w", q.File, q.Line, q.Name, err)
	}

	var colNames []string
	for _, col := range st.Columns {
		colNames = append(colNames, col.Name)
	}
	if err := checkOverrides(q, len(st.ParamOIDs), colNames); err != nil {
		return fail(err)
	}

	params, err := c.compileParams(q, st)
	if err != nil {
		return fail(err)
	}
	ret, err := c.compileRet(q, st)
	if err != nil {
		return fail(err)
	}

	switch q.Command {
	case "one", "many", "iter":
		if ret.Kind == gen.RetNone {
			return fail(fmt.Errorf("statement returns no rows; use :exec"))
		}
	case "exec", "execrows":
		// The rows are discarded, so nothing of their shape may reach the
		// generated file: a row struct nobody reads, or an import only the
		// result type needed, which would not compile.
		ret = gen.Ret{Kind: gen.RetNone}
	}

	// An outer join makes the catalog wrong: it reports the joined table's
	// columns as NOT NULL while the join can make them NULL. Which columns
	// come from the outer side cannot be known without parsing the SQL, so
	// the warning lists the ones that could be - table columns the catalog
	// calls NOT NULL that the query has not spoken for - and goes quiet when
	// there are none left.
	//
	// Naming them is what makes it act on: a warning that repeats on a query
	// already dealt with teaches the reader to skip warnings, and one that
	// stops at the first override goes quiet on the half-finished query,
	// which is where the mistake actually lives.
	if outerJoinRe.MatchString(q.SQL) {
		if unspoken := c.unspokenColumns(q, st); len(unspoken) > 0 {
			c.warnings = append(c.warnings, fmt.Sprintf(
				"%s:%d: %s uses an outer join, which can make a NOT NULL "+
					"column NULL; the catalog cannot see which side is outer. "+
					"Add \"-- override: <column> nullable\" for those from it, "+
					"or \"notnull\" to say they are safe: %s",
				q.File, q.Line, q.Name, strings.Join(unspoken, ", ")))
		}
	}

	return gen.Query{
		Name:    q.Name,
		Doc:     docFor(q),
		Command: q.Command,
		SQL:     q.SQL,
		Params:  params,
		Ret:     ret,
	}, nil
}

// compileParams names and types the $N parameters. Parameters default to
// NOT NULL; an override can hand in a pointer type.
func (c *compiler) compileParams(q qfQuery, st *pgwire.Statement) ([]gen.Param, error) {
	names := inferParamNames(q, len(st.ParamOIDs))
	params := make([]gen.Param, 0, len(st.ParamOIDs))
	for i, oid := range st.ParamOIDs {
		n := i + 1
		override := overrideForParam(q, n)
		expr, helper, err := c.goType(oid, true, override)
		if err != nil {
			return nil, fmt.Errorf("parameter $%d: %w", n, err)
		}
		params = append(params, gen.Param{Name: names[n], Type: expr, Helper: helper})
	}
	return params, nil
}

// compileRet decides between no result, a scalar, a full-table model and a
// per-query row struct, honoring "-- embed:" annotations.
func (c *compiler) compileRet(q qfQuery, st *pgwire.Statement) (gen.Ret, error) {
	cols := st.Columns
	if len(cols) == 0 {
		return gen.Ret{Kind: gen.RetNone}, nil
	}

	if len(cols) == 1 && len(q.Embeds) == 0 {
		expr, helper, err := c.columnType(q, cols[0], 0, len(cols))
		if err != nil {
			return gen.Ret{}, err
		}
		return gen.Ret{Kind: gen.RetScalar, Type: expr, Helper: helper}, nil
	}

	if len(q.Embeds) == 0 {
		if table, ok := c.sameTable(cols); ok && isPermutation(cols, table) {
			model, fields, err := c.selectOrderedFields(cols, table)
			if err != nil {
				return gen.Ret{}, err
			}
			fits, err := c.overridesFit(q, cols, 0, fields)
			if err != nil {
				return gen.Ret{}, err
			}
			// An override that changes a column's type - "nullable" on the
			// inner side of a LEFT JOIN, say - rules the table's model out:
			// the query then gets a row struct of its own that says what it
			// actually returns.
			if fits {
				return gen.Ret{Kind: gen.RetModel, Type: model.Name, Fields: fields}, nil
			}
		}
	}

	// A projection: build the per-query row struct, folding embedded runs.
	embeds := q.Embeds
	seen := map[string]bool{}
	var fields []gen.Field
	addName := func(goName string) error {
		if seen[goName] {
			return fmt.Errorf("duplicate result field %s; disambiguate "+
				"with AS or \"embed: ... as <Name>\"", goName)
		}
		seen[goName] = true
		return nil
	}

	for i := 0; i < len(cols); {
		if len(embeds) > 0 {
			table, err := c.tableByName(embeds[0].Table, cols)
			if err != nil {
				return gen.Ret{}, err
			}
			if n := len(table.Columns); i+n <= len(cols) && isPermutation(cols[i:i+n], table) {
				model, children, err := c.selectOrderedFields(cols[i:i+n], table)
				if err != nil {
					return gen.Ret{}, err
				}
				fits, err := c.overridesFit(q, cols, i, children)
				if err != nil {
					return gen.Ret{}, err
				}
				if !fits {
					return gen.Ret{}, fmt.Errorf(
						"embed %s: an override changes the type of one of its "+
							"columns, which the shared %s struct cannot carry; "+
							"select the columns without the embed to get a row "+
							"struct of their own", embeds[0].Table, model.Name)
				}
				goName := embeds[0].As
				if goName == "" {
					goName = model.Name
				}
				if err := addName(goName); err != nil {
					return gen.Ret{}, err
				}
				fields = append(fields, gen.Field{
					Name:   table.Name,
					GoName: goName,
					Type:   model.Name,
					Embed:  children,
				})
				i += n
				embeds = embeds[1:]
				continue
			}
		}

		col := cols[i]
		if col.Name == "" || col.Name == "?column?" {
			return gen.Ret{}, fmt.Errorf(
				"a result column has no name; give it one with AS")
		}
		if err := addName(c.namer.CamelCase(col.Name)); err != nil {
			return gen.Ret{}, err
		}
		expr, helper, err := c.columnType(q, col, i, len(cols))
		if err != nil {
			return gen.Ret{}, err
		}
		fields = append(fields, gen.Field{Name: col.Name, Type: expr, Helper: helper})
		i++
	}
	if len(embeds) > 0 {
		return gen.Ret{}, fmt.Errorf(
			"embed %s: the result has no contiguous run of that table's "+
				"full column set (all columns, side by side, any order); "+
				"selecting them with .* always works", embeds[0].Table)
	}
	return gen.Ret{Kind: gen.RetRow, Type: q.Name + "Row", Fields: fields}, nil
}

// tablesNamed lists the loaded tables of a name, optionally schema-qualified.
func (c *compiler) tablesNamed(name string) []*catalog.Table {
	var out []*catalog.Table
	for _, t := range c.cat.Tables() {
		if t.Name == name || t.Schema+"."+t.Name == name {
			out = append(out, t)
		}
	}
	return out
}

// tableByName finds a loaded table by name, optionally schema-qualified. When
// several schemas have a table of that name, the one the query returns columns
// of is meant; the name is ambiguous only when more than one of them is.
func (c *compiler) tableByName(name string, cols []pgwire.Column) (*catalog.Table, error) {
	named := c.tablesNamed(name)
	var used []*catalog.Table
	for _, t := range named {
		if slices.ContainsFunc(cols, func(col pgwire.Column) bool { return col.TableOID == t.OID }) {
			used = append(used, t)
		}
	}
	if len(named) > 1 && len(used) > 0 {
		named = used
	}
	switch len(named) {
	case 0:
		return nil, fmt.Errorf(
			"embed %s: the query returns no columns of that table", name)
	case 1:
		return named[0], nil
	}
	return nil, fmt.Errorf(
		"embed %s is ambiguous; qualify it as schema.table", name)
}

// sameTable returns the loaded table when every column originates from the
// same one.
func (c *compiler) sameTable(cols []pgwire.Column) (*catalog.Table, bool) {
	first := cols[0].TableOID
	if first == 0 {
		return nil, false
	}
	for _, col := range cols {
		if col.TableOID != first {
			return nil, false
		}
	}
	return c.cat.Table(first)
}

// isPermutation reports whether cols is exactly table's full column set -
// every column present once, in any order. Column order in a SELECT is
// irrelevant on purpose: after ALTER TABLE ADD COLUMN the physical attnum
// order no longer matches what a human writes.
func isPermutation(cols []pgwire.Column, table *catalog.Table) bool {
	if len(cols) != len(table.Columns) {
		return false
	}
	byAttnum := make(map[int16]string, len(table.Columns))
	for _, tc := range table.Columns {
		byAttnum[tc.Attnum] = tc.Name
	}
	for _, col := range cols {
		name, ok := byAttnum[col.Attnum]
		if col.TableOID != table.OID || !ok || name != col.Name {
			return false
		}
		delete(byAttnum, col.Attnum)
	}
	return true
}

// selectOrderedFields builds the scan fields for a full-table match in the
// SELECT's own order, each mapped onto the model's field of the same column.
func (c *compiler) selectOrderedFields(
	cols []pgwire.Column,
	table *catalog.Table,
) (gen.Model, []gen.Field, error) {
	model, err := c.modelFor(table)
	if err != nil {
		return gen.Model{}, nil, err
	}
	byName := make(map[string]gen.Field, len(model.Fields))
	for _, f := range model.Fields {
		byName[f.Name] = f
	}
	fields := make([]gen.Field, 0, len(cols))
	for _, col := range cols {
		fields = append(fields, byName[col.Name])
	}
	return model, fields, nil
}

// overridesFit reports whether the query's overrides leave the columns
// cols[from:from+len(fields)] typed exactly as the model fields they would
// scan into. A model is shared by every query of its table, so it can only
// be reused when the query asks nothing different of it.
func (c *compiler) overridesFit(
	q qfQuery, cols []pgwire.Column, from int, fields []gen.Field,
) (bool, error) {
	for k, f := range fields {
		col := cols[from+k]
		if overrideForColumn(q, col.Name) == nil {
			continue
		}
		expr, helper, err := c.columnType(q, col, from+k, len(cols))
		if err != nil {
			return false, err
		}
		if expr != f.Type || helper != f.Helper {
			return false, nil
		}
	}
	return true, nil
}

// modelFor returns (building on first use) the model struct of a table.
// The rename map is consulted with the schema-qualified name first, then
// the bare table name; without an entry the CamelCase of the table name is
// used as-is.
func (c *compiler) modelFor(table *catalog.Table) (gen.Model, error) {
	if m, ok := c.models[table.OID]; ok {
		return m, nil
	}

	name := c.cfg.Rename[table.Schema+"."+table.Name]
	if name == "" {
		name = c.cfg.Rename[table.Name]
	}
	if name == "" {
		name = c.namer.CamelCase(table.Name)
	}
	display := table.Name
	if table.Schema != "public" {
		display = table.Schema + "." + table.Name
	}
	m := gen.Model{Name: name, Table: display}
	for _, col := range table.Columns {
		expr, helper, err := c.goType(col.TypeOID, col.NotNull, nil)
		if err != nil {
			return gen.Model{}, fmt.Errorf("table %s, column %s: %w",
				display, col.Name, err)
		}
		m.Fields = append(m.Fields, gen.Field{Name: col.Name, Type: expr, Helper: helper})
	}
	c.models[table.OID] = m
	return m, nil
}

// columnType resolves one result column, honoring its override and the
// catalog's attnotnull when the column has a table origin.
//
// A column with no table origin is an expression, which the catalog knows
// nothing about; a short list of expressions that cannot produce NULL is
// recognised instead, so a count does not come back as a pointer. Everything
// else stays nullable - see neverNull.
func (c *compiler) columnType(
	q qfQuery, col pgwire.Column, index, columns int,
) (string, string, error) {
	notNull := false
	if col.TableOID != 0 {
		notNull = c.cat.NotNull(col.TableOID, col.Attnum)
	} else {
		notNull = expressionNotNull(q.SQL, index, columns)
	}
	expr, helper, err := c.goType(col.TypeOID, notNull, overrideForColumn(q, col.Name))
	if err != nil {
		return "", "", fmt.Errorf("column %q: %w", col.Name, err)
	}
	return expr, helper, nil
}
