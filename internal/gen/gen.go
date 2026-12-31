// Package gen renders the generated Go source. It consumes a fully resolved
// model - names, Go types and SQL already decided - and owns nothing but the
// shape of the output. The golden tests in this package are the enforced
// specification of that shape.
package gen

import (
	"fmt"
	"go/format"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Input is one generated package.
type Input struct {
	Package string
	Enums   []Enum
	Models  []Model
	Files   []SrcFile

	// TypeImports maps a type expression to the import path it needs, for
	// types from packages other than the well-known standard ones.
	TypeImports map[string]string

	// ImportAliases maps an import path to the alias it must be imported under,
	// set only when the natural package name would collide with another import
	// or is not a valid identifier. Paths absent from the map use no alias.
	ImportAliases map[string]string

	// ArrayHelpers names the array adapter types (int64Array, ...) that
	// queries use; when non-empty a pgarray.go is emitted.
	ArrayHelpers []string

	// JSONTags adds `json:"column_name"` tags to model and row structs.
	JSONTags bool

	// EmitInterface emits querier.go with a Querier interface that
	// *Queries satisfies.
	EmitInterface bool

	// Namer spells database identifiers as Go ones, including any
	// project-specific initialisms. Render substitutes the built-in set when
	// this is nil, so every name in one package comes from one Namer.
	Namer *Namer
}

// Enum is a PostgreSQL enum rendered as a named string type with one
// constant per label.
type Enum struct {
	Name   string // Go type name
	DBName string // PostgreSQL type name
	Values []EnumValue
}

// EnumValue is one enum label.
type EnumValue struct {
	Name  string // Go constant name, e.g. OrderStatusPending
	Value string // database label, e.g. pending
}

// Model is a struct mirroring one database table.
type Model struct {
	Name   string // Go type name
	Table  string // database table name
	Fields []Field
}

// Field pairs a raw database column name with a resolved Go type. The Go
// field name is derived here, in one place, so every emitter agrees.
type Field struct {
	Name string // database name, e.g. created_at
	Type string // Go type expression, e.g. time.Time

	// GoName overrides the derived CamelCase field name (used by embeds).
	GoName string

	// Helper names the array adapter used to scan and send this field,
	// e.g. int64Array; empty for ordinary types.
	Helper string

	// Embed nests another struct's fields: the field is scanned as its
	// children, one level deep.
	Embed []Field
}

// goName returns the Go field name. The Namer is required rather than
// defaulted: a field named by the built-in initialisms while the rest of the
// package used a project's own would be a name spelled two ways.
func (f Field) goName(n *Namer) string {
	if f.GoName != "" {
		return f.GoName
	}
	return n.CamelCase(f.Name)
}

// jsonTag returns the json tag for the field. A column keeps its source name;
// an embedded struct is synthetic (it has no column), so its tag follows the
// Go field name - the `as` alias when one is given - instead of the source
// table name.
func (f Field) jsonTag(n *Namer) string {
	if f.Embed != nil {
		return snakeCase(f.goName(n))
	}
	return f.Name
}

// SrcFile is the queries of one source .sql file.
type SrcFile struct {
	Source  string // header path, e.g. queries/users.sql
	Out     string // output name, e.g. users.sql.go
	Queries []Query
}

// Query is one fully resolved query.
type Query struct {
	Name    string // exported Go name
	Doc     string // full doc sentence(s), starting with Name
	Command string // one, many, exec or execrows
	SQL     string
	Params  []Param
	Ret     Ret
}

// UsesParamStruct reports whether the query passes its arguments as a
// generated XxxParams struct rather than one positional argument each.
//
// This is the one place the four-argument threshold is written down. Three
// things depend on it and must never disagree: the method signature and the
// struct definition, the Querier interface and its import list (a collapsed
// signature names the struct, not the parameter types, so those types must
// not pull imports in), and the collision check that reserves the name
// XxxParams at package level.
func (q Query) UsesParamStruct() bool { return len(q.Params) >= 4 }

// Param is one $N argument with its database-side name and Go type.
type Param struct {
	Name   string // raw name, e.g. user_id or arg2
	Type   string
	Helper string // array adapter for sending, e.g. int64Array
}

// RetKind says what a query returns per row.
type RetKind int

const (
	RetNone   RetKind = iota // no result set
	RetScalar                // a single column
	RetModel                 // a full table row, scanned into a model
	RetRow                   // a projection, scanned into a per-query struct
)

// Ret describes a query's result shape. Type holds the scalar Go type or
// the struct name; Fields holds the columns in scan order (and, for RetRow,
// the struct definition). Helper is the array adapter of a scalar result.
type Ret struct {
	Kind   RetKind
	Type   string
	Helper string
	Fields []Field
}

// OutFile is one rendered file.
type OutFile struct {
	Name string
	Data []byte
}

// Render produces db.go, models.go (when there are models) and one file per
// source .sql file, each gofmt-formatted.
func Render(in Input) ([]OutFile, error) {
	var out []OutFile

	// Settled once, here, so no emitter can fall back to a different set and
	// spell the same column two ways.
	if in.Namer == nil {
		in.Namer = NewNamer()
	}
	in.Namer.reserve(in)

	add := func(name string, src string) error {
		formatted, err := format.Source([]byte(src))
		if err != nil {
			return fmt.Errorf("gen: %s: %w (internal bug)", name, err)
		}
		out = append(out, OutFile{Name: name, Data: formatted})
		return nil
	}

	if err := add("db.go", emitDB(in.Package)); err != nil {
		return nil, err
	}
	if len(in.Models) > 0 || len(in.Enums) > 0 {
		if err := add("models.go", emitModels(in)); err != nil {
			return nil, err
		}
	}
	if len(in.ArrayHelpers) > 0 {
		if err := add("pgarray.go", emitArrays(in)); err != nil {
			return nil, err
		}
	}
	if in.EmitInterface {
		if err := add("querier.go", emitQuerier(in)); err != nil {
			return nil, err
		}
	}
	for _, f := range in.Files {
		if err := add(f.Out, emitFile(in, f)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const header = "// Code generated by pgc. DO NOT EDIT.\n"

// emitDB renders the fixed plumbing: DBTX, Queries, New and WithTx.
func emitDB(pkg string) string {
	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, "\npackage %s\n\n", pkg)
	b.WriteString(`import (
	"context"
	"database/sql"
)

// DBTX is the subset of database/sql methods the generated queries need.
// Both *sql.DB and *sql.Tx satisfy it, so the same Queries value works
// inside and outside a transaction.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Queries exposes one method per SQL query. Create it once with New and
// share it: the value is immutable and safe for concurrent use.
type Queries struct {
	db DBTX
}

// New returns a Queries bound to db, which is usually *sql.DB.
func New(db DBTX) *Queries {
	return &Queries{db: db}
}

// WithTx returns a copy of q that runs its queries inside tx.
func (q *Queries) WithTx(tx *sql.Tx) *Queries {
	return &Queries{db: tx}
}
`)
	return b.String()
}

// emitModels renders one struct per table, preceded by the enum types.
func emitModels(in Input) string {
	var types []string
	for _, m := range in.Models {
		for _, f := range m.Fields {
			types = append(types, f.Type)
		}
	}

	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, "\npackage %s\n", in.Package)
	b.WriteString(emitImports(in, nil, types))

	for _, e := range in.Enums {
		fmt.Fprintf(&b, "\n// %s mirrors the PostgreSQL enum %s.\n", e.Name, e.DBName)
		fmt.Fprintf(&b, "type %s string\n", e.Name)
		fmt.Fprintf(&b, "\n// The %s values.\nconst (\n", e.DBName)
		for _, v := range e.Values {
			fmt.Fprintf(&b, "\t%s %s = %q\n", v.Name, e.Name, v.Value)
		}
		b.WriteString(")\n")

		recv := firstLetter(e.Name)
		var consts []string
		for _, v := range e.Values {
			consts = append(consts, v.Name)
		}

		fmt.Fprintf(&b, "\n// Valid reports whether %s is one of the %s values.\n",
			recv, e.DBName)
		if len(consts) == 0 {
			fmt.Fprintf(&b, "func (%s %s) Valid() bool { return false }\n",
				recv, e.Name)
		} else {
			fmt.Fprintf(&b, "func (%s %s) Valid() bool {\n\tswitch %s {\n\tcase %s:\n"+
				"\t\treturn true\n\t}\n\treturn false\n}\n",
				recv, e.Name, recv, strings.Join(consts, ", "))
		}

		fmt.Fprintf(&b, "\n// %sValues lists the %s values, in declaration order. "+
			"The slice is\n// a fresh copy on every call.\n", e.Name, e.DBName)
		fmt.Fprintf(&b, "func %sValues() []%s {\n\treturn []%s{%s}\n}\n",
			e.Name, e.Name, e.Name, strings.Join(consts, ", "))

		fmt.Fprintf(&b, "\n// Parse%s converts s into a %s, reporting whether s "+
			"is one of the\n// %s values.\n", e.Name, e.Name, e.DBName)
		fmt.Fprintf(&b, "func Parse%s(s string) (%s, bool) {\n\tv := %s(s)\n"+
			"\treturn v, v.Valid()\n}\n", e.Name, e.Name, e.Name)
	}

	for _, m := range in.Models {
		fmt.Fprintf(&b, "\n// %s mirrors one row of the %s table.\n", m.Name, m.Table)
		fmt.Fprintf(&b, "type %s struct {\n", m.Name)
		emitStructFields(&b, in, m.Fields)
		b.WriteString("}\n")
	}
	return b.String()
}

// emitStructFields renders struct fields, with json tags when configured.
func emitStructFields(b *strings.Builder, in Input, fields []Field) {
	for _, f := range fields {
		if in.JSONTags {
			fmt.Fprintf(b, "\t%s %s `json:%q`\n",
				f.goName(in.Namer), f.Type, f.jsonTag(in.Namer))
			continue
		}
		fmt.Fprintf(b, "\t%s %s\n", f.goName(in.Namer), f.Type)
	}
}

// emitFile renders the queries of one source file.
func emitFile(in Input, f SrcFile) string {
	base := []string{"context"}
	var types []string
	for _, q := range f.Queries {
		if q.Command == "iter" {
			base = append(base, "iter")
		}
		types = append(types, queryTypes(q)...)
	}

	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, "// Source: %s\n", f.Source)
	fmt.Fprintf(&b, "\npackage %s\n", in.Package)
	b.WriteString(emitImports(in, base, types))

	for _, q := range f.Queries {
		emitQuery(&b, in, q)
	}
	return b.String()
}

// queryTypes lists the type expressions a query's signature and row struct
// mention, for import resolution.
func queryTypes(q Query) []string {
	var types []string
	for _, p := range q.Params {
		types = append(types, p.Type)
	}
	if q.Ret.Kind == RetScalar {
		types = append(types, q.Ret.Type)
	}
	if q.Ret.Kind == RetRow {
		for _, fl := range q.Ret.Fields {
			types = append(types, fl.Type)
		}
	}
	return types
}

// usesPackage reports whether a type expression names a type of the standard
// package with that selector: "time" is in *time.Time, not in mytime.Stamp.
func usesPackage(expr, selector string) bool {
	for _, m := range selectorRe.FindAllStringSubmatch(expr, -1) {
		if m[1] == selector {
			return true
		}
	}
	return false
}

var selectorRe = regexp.MustCompile(`([\pL_][\pL\pN_]*)\.`)

// emitImports renders the import block: the base imports plus whatever the
// type expressions require, standard library first, other modules after a
// blank line.
func emitImports(in Input, base []string, types []string) string {
	need := map[string]bool{}
	for _, imp := range base {
		need[imp] = true
	}
	for _, t := range types {
		if usesPackage(t, "time") {
			need["time"] = true
		}
		if usesPackage(t, "json") {
			need["encoding/json"] = true
		}
		if usesPackage(t, "sql") {
			need["database/sql"] = true
		}
		if imp := in.TypeImports[bareType(t)]; imp != "" {
			need[imp] = true
		}
	}
	if len(need) == 0 {
		return ""
	}

	var std, ext []string
	for imp := range need {
		if external(imp) {
			ext = append(ext, imp)
		} else {
			std = append(std, imp)
		}
	}
	sort.Strings(std)
	sort.Strings(ext)

	importLine := func(imp string) string {
		if alias := in.ImportAliases[imp]; alias != "" {
			return fmt.Sprintf("%s %q", alias, imp)
		}
		return fmt.Sprintf("%q", imp)
	}

	if len(std)+len(ext) == 1 {
		return fmt.Sprintf("\nimport %s\n", importLine(append(std, ext...)[0]))
	}
	var b strings.Builder
	b.WriteString("\nimport (\n")
	for _, imp := range std {
		fmt.Fprintf(&b, "\t%s\n", importLine(imp))
	}
	if len(std) > 0 && len(ext) > 0 {
		b.WriteString("\n")
	}
	for _, imp := range ext {
		fmt.Fprintf(&b, "\t%s\n", importLine(imp))
	}
	b.WriteString(")\n")
	return b.String()
}

// bareType strips the nullability and slice wrappers a type expression may
// have gained after its import was registered: *big.Int, []big.Int and
// sql.Null[big.Int] all need the import recorded for big.Int.
func bareType(t string) string {
	for {
		switch {
		case strings.HasPrefix(t, "*"):
			t = t[1:]
		case strings.HasPrefix(t, "[]"):
			t = t[2:]
		case strings.HasPrefix(t, "sql.Null[") && strings.HasSuffix(t, "]"):
			t = t[len("sql.Null[") : len(t)-1]
		default:
			return t
		}
	}
}

// external reports whether an import path names a module outside the
// standard library.
func external(imp string) bool {
	first, _, _ := strings.Cut(imp, "/")
	return strings.Contains(first, ".")
}

// emitQuery renders one const + optional structs + the method.
func emitQuery(b *strings.Builder, in Input, q Query) {
	constName := in.Namer.constName(q.Name)
	fmt.Fprintf(b, "\nconst %s = %s\n", constName, backquote(q.SQL))

	// Params struct from four arguments up.
	useParamsStruct := q.UsesParamStruct()
	fieldNames := in.Namer.paramFieldNames(q)
	if useParamsStruct {
		fmt.Fprintf(b, "\n// %sParams holds the arguments of %s.\n", q.Name, q.Name)
		fmt.Fprintf(b, "type %sParams struct {\n", q.Name)
		for i, p := range q.Params {
			fmt.Fprintf(b, "\t%s %s\n", fieldNames[i], p.Type)
		}
		b.WriteString("}\n")
	}

	if q.Ret.Kind == RetRow {
		fmt.Fprintf(b, "\n// %s is the result row of %s.\n", q.Ret.Type, q.Name)
		fmt.Fprintf(b, "type %s struct {\n", q.Ret.Type)
		emitStructFields(b, in, q.Ret.Fields)
		b.WriteString("}\n")
	}

	b.WriteString("\n")
	b.WriteString(wrapComment(q.Doc))

	// Every local the body declares is allocated against the names it
	// already refers to: the body identifiers, the parameters, Go's
	// predeclared identifiers (an accumulator named append would break
	// the append call) and the query's own SQL constant, which a local
	// declared before the query call would shadow - the driver would be
	// handed an empty string instead of the statement.
	taken := map[string]bool{constName: true}
	for name := range bodyIdents {
		taken[name] = true
	}
	for name := range predeclared {
		taken[name] = true
	}
	// The packages and types the body spells (time in *time.Time, the row
	// struct, an adapter) may not be shadowed by a local either.
	for _, expr := range append(queryTypes(q), q.Ret.Helper) {
		for _, id := range typeIdentRe.FindAllString(expr, -1) {
			taken[id] = true
		}
	}
	for _, p := range q.Params {
		for _, id := range typeIdentRe.FindAllString(p.Helper, -1) {
			taken[id] = true
		}
	}
	argNames := in.Namer.paramNames(q)
	for _, name := range argNames {
		taken[name] = true
	}

	// The argument list of the call site; array parameters ride their
	// adapter type so the driver sees a Valuer.
	wrap := func(expr string, p Param) string {
		if p.Helper != "" {
			return p.Helper + "(" + expr + ")"
		}
		return expr
	}
	var parts []string
	for i, p := range q.Params {
		if useParamsStruct {
			parts = append(parts, wrap("arg."+fieldNames[i], p))
			continue
		}
		parts = append(parts, wrap(argNames[i], p))
	}
	callArgs := strings.Join(parts, ", ")
	if callArgs != "" {
		callArgs = ", " + callArgs
	}

	sig := signatureParams(q.Params, argNames, useParamsStruct, q.Name)
	itemVar := unique(itemVarName(q.Ret), taken)

	switch q.Command {
	case "exec":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context%s) error {\n",
			q.Name, sig)
		fmt.Fprintf(b, "\t_, err := q.db.ExecContext(ctx, %s%s)\n", constName, callArgs)
		b.WriteString("\treturn err\n}\n")

	case "execrows":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context%s) (int64, error) {\n",
			q.Name, sig)
		fmt.Fprintf(b, "\tres, err := q.db.ExecContext(ctx, %s%s)\n", constName, callArgs)
		b.WriteString("\tif err != nil {\n\t\treturn 0, err\n\t}\n")
		b.WriteString("\treturn res.RowsAffected()\n}\n")

	case "one":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context%s) (%s, error) {\n",
			q.Name, sig, q.Ret.Type)
		fmt.Fprintf(b, "\trow := q.db.QueryRowContext(ctx, %s%s)\n", constName, callArgs)
		fmt.Fprintf(b, "\tvar %s %s\n", itemVar, q.Ret.Type)
		fmt.Fprintf(b, "\terr := row.Scan(%s)\n", scanArgs(in.Namer, itemVar, q.Ret))
		fmt.Fprintf(b, "\treturn %s, err\n}\n", itemVar)

	case "many":
		sliceVar := unique(sliceVarName(q.Name), taken)
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context%s) ([]%s, error) {\n",
			q.Name, sig, q.Ret.Type)
		fmt.Fprintf(b, "\trows, err := q.db.QueryContext(ctx, %s%s)\n", constName, callArgs)
		b.WriteString("\tif err != nil {\n\t\treturn nil, err\n\t}\n")
		b.WriteString("\tdefer rows.Close()\n\n")
		fmt.Fprintf(b, "\tvar %s []%s\n", sliceVar, q.Ret.Type)
		b.WriteString("\tfor rows.Next() {\n")
		fmt.Fprintf(b, "\t\tvar %s %s\n", itemVar, q.Ret.Type)
		fmt.Fprintf(b, "\t\tif err := rows.Scan(%s); err != nil {\n", scanArgs(in.Namer, itemVar, q.Ret))
		b.WriteString("\t\t\treturn nil, err\n\t\t}\n")
		fmt.Fprintf(b, "\t\t%s = append(%s, %s)\n", sliceVar, sliceVar, itemVar)
		b.WriteString("\t}\n")
		fmt.Fprintf(b, "\treturn %s, rows.Err()\n}\n", sliceVar)

	case "iter":
		yieldVar := unique("yield", taken)
		zeroVar := unique("zero", taken)
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context%s) iter.Seq2[%s, error] {\n",
			q.Name, sig, q.Ret.Type)
		fmt.Fprintf(b, "\treturn func(%s func(%s, error) bool) {\n", yieldVar, q.Ret.Type)
		fmt.Fprintf(b, "\t\tvar %s %s\n", zeroVar, q.Ret.Type)
		fmt.Fprintf(b, "\t\trows, err := q.db.QueryContext(ctx, %s%s)\n", constName, callArgs)
		fmt.Fprintf(b, "\t\tif err != nil {\n\t\t\t%s(%s, err)\n\t\t\treturn\n\t\t}\n",
			yieldVar, zeroVar)
		b.WriteString("\t\tdefer rows.Close()\n\n")
		b.WriteString("\t\tfor rows.Next() {\n")
		fmt.Fprintf(b, "\t\t\tvar %s %s\n", itemVar, q.Ret.Type)
		fmt.Fprintf(b, "\t\t\tif err := rows.Scan(%s); err != nil {\n",
			scanArgs(in.Namer, itemVar, q.Ret))
		fmt.Fprintf(b, "\t\t\t\t%s(%s, err)\n\t\t\t\treturn\n\t\t\t}\n", yieldVar, zeroVar)
		fmt.Fprintf(b, "\t\t\tif !%s(%s, nil) {\n\t\t\t\treturn\n\t\t\t}\n", yieldVar, itemVar)
		b.WriteString("\t\t}\n")
		fmt.Fprintf(b, "\t\tif err := rows.Err(); err != nil {\n\t\t\t%s(%s, err)\n\t\t}\n",
			yieldVar, zeroVar)
		b.WriteString("\t}\n}\n")
	}
}

// signatureParams renders the parameter list after ctx, grouping consecutive
// parameters of the same type: "email, name string".
func signatureParams(params []Param, names []string, useStruct bool, queryName string) string {
	if len(params) == 0 {
		return ""
	}
	if useStruct {
		return ", arg " + queryName + "Params"
	}

	var parts []string
	for i := 0; i < len(params); {
		j := i
		for j+1 < len(params) && params[j+1].Type == params[i].Type {
			j++
		}
		parts = append(parts,
			strings.Join(names[i:j+1], ", ")+" "+params[i].Type)
		i = j + 1
	}
	return ", " + strings.Join(parts, ", ")
}

// scanArgs renders the Scan argument list for a result shape. Array fields
// scan through their adapter type; embedded structs expand one level.
func scanArgs(n *Namer, varName string, ret Ret) string {
	if ret.Kind == RetScalar {
		if ret.Helper != "" {
			return "(*" + ret.Helper + ")(&" + varName + ")"
		}
		return "&" + varName
	}
	var parts []string
	var walk func(prefix string, fields []Field)
	walk = func(prefix string, fields []Field) {
		for _, f := range fields {
			if f.Embed != nil {
				walk(prefix+"."+f.goName(n), f.Embed)
				continue
			}
			target := "&" + prefix + "." + f.goName(n)
			if f.Helper != "" {
				target = "(*" + f.Helper + ")(" + target + ")"
			}
			parts = append(parts, target)
		}
	}
	walk(varName, ret.Fields)
	return strings.Join(parts, ", ")
}

// itemVarName picks the per-row variable: v for scalars, r for row structs
// and the lowered first letter for models (var u User).
func itemVarName(ret Ret) string {
	switch ret.Kind {
	case RetModel:
		return firstLetter(ret.Type)
	case RetRow:
		return "r"
	default:
		return "v"
	}
}

// sliceVarName picks the accumulator for :many from the query name:
// ListUsers collects into users. Anything unclear becomes items.
func sliceVarName(queryName string) string {
	rest := queryName
	for _, verb := range []string{"List", "Get", "Find", "Fetch", "Search", "Select", "All"} {
		if strings.HasPrefix(rest, verb) && len(rest) > len(verb) {
			rest = rest[len(verb):]
			break
		}
	}
	name := lowerFirst(rest)
	if name == "" || goKeywords[name] || predeclared[name] {
		return "items"
	}
	return name
}

// unique makes name collision-free against taken and reserves it.
func unique(name string, taken map[string]bool) string {
	for taken[name] {
		name += "_"
	}
	taken[name] = true
	return name
}

// backquote renders SQL as a raw string literal with the query on its own
// lines, falling back to a quoted literal when the text contains a backtick.
func backquote(sql string) string {
	if strings.Contains(sql, "`") {
		return strconv.Quote(sql)
	}
	return "`\n" + sql + "\n`"
}

// wrapComment renders text as // comment lines wrapped near 76 columns.
func wrapComment(text string) string {
	var b strings.Builder
	line := "//"
	for _, word := range strings.Fields(text) {
		if len(line)+1+len(word) > 76 && line != "//" {
			b.WriteString(line + "\n")
			line = "//"
		}
		line += " " + word
	}
	if line != "//" {
		b.WriteString(line + "\n")
	}
	return b.String()
}
