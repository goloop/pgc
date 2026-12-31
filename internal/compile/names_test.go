package compile

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/goloop/pgc/internal/config"
	"github.com/goloop/pgc/internal/gen"
	"github.com/goloop/pgc/internal/pgwire"
)

// customTypes resolves an import path with a dot to a package that declares
// one type, Raw, and everything else to the standard library.
type customTypes struct{ std types.Importer }

func (c customTypes) Import(path string) (*types.Package, error) {
	if !strings.Contains(path, ".") {
		return c.std.Import(path)
	}
	pkg := types.NewPackage(path, path[strings.LastIndexByte(path, '/')+1:])
	name := types.NewTypeName(token.NoPos, pkg, "Raw", nil)
	types.NewNamed(name, types.Typ[types.String], nil)
	pkg.Scope().Insert(name)
	pkg.MarkComplete()
	return pkg, nil
}

func typeCheck(t *testing.T, fset *token.FileSet, imports types.Importer, files []gen.OutFile) {
	t.Helper()
	var parsed []*ast.File
	for _, f := range files {
		p, err := parser.ParseFile(fset, f.Name, f.Data, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, p)
	}
	conf := types.Config{Importer: imports}
	if _, err := conf.Check("db", fset, parsed, nil); err != nil {
		t.Fatalf("the generated package does not compile: %v", err)
	}
}

const (
	oneID     = "SELECT id FROM users WHERE id = $1"
	manyUsers = "SELECT id, email FROM users ORDER BY id"
)

func namesDB() *fakeDB {
	return &fakeDB{statements: map[string]*pgwire.Statement{
		oneID:     {ParamOIDs: []uint32{20}, Columns: []pgwire.Column{usersCol(1, "id", 20)}},
		manyUsers: {Columns: []pgwire.Column{usersCol(1, "id", 20), usersCol(2, "email", 25)}},
	}}
}

// A query name or the package of a custom type must not clash with what the
// generated code itself uses.
func TestGeneratedNamesCompile(t *testing.T) {
	fset := token.NewFileSet()
	imports := customTypes{importer.ForCompiler(fset, "source", nil)}
	sources := map[string]string{}
	for _, name := range []string{
		"Get", "Type", "Select", "Append", "String", "Error", "Context",
		"Int64", "Nil", "Row", "Rows", "Err", "Ctx", "Q", "Arg",
	} {
		sources[name+" one"] = "-- name: " + name + " :one\n" + oneID
		sources[name+" many"] = "-- name: " + name + " :many\n" + manyUsers
	}
	for _, name := range []string{"Iter", "Zero", "Yield"} {
		sources[name+" iter"] = "-- name: " + name + " :iter\n" + manyUsers
	}
	for _, pkg := range []string{
		"mytime", "nullsql", "time", "json", "sql", "context", "iter", "get",
	} {
		override := "\n-- override: id example.com/x/" + pkg + ".Raw\n" + oneID
		sources["type "+pkg] = "-- name: Get :one" + override
		sources["type iter "+pkg] = "-- name: Get :iter" + override
	}
	for name, src := range sources {
		t.Run(name, func(t *testing.T) {
			res, err := Run(namesDB(), testConfig(writeQueries(t, src)))
			if err != nil {
				t.Fatal(err)
			}
			typeCheck(t, fset, imports, res.Files)
		})
	}
}

func TestNonASCIIDoc(t *testing.T) {
	src := "-- name: Get :one\n-- Повертає користувача.\n" + oneID
	res, err := Run(namesDB(), testConfig(writeQueries(t, src)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Files {
		if strings.Contains(string(f.Data), "// Get повертає користувача.\n") {
			return
		}
	}
	t.Fatal("the comment is missing")
}

func TestPackageName(t *testing.T) {
	dir := writeQueries(t, "-- name: Get :one\n"+oneID)
	for _, name := range []string{"my-db", "type", "_", "."} {
		cfg := testConfig(dir)
		cfg.Package = name
		if _, err := Run(namesDB(), cfg); err == nil || !strings.Contains(err.Error(), "package name") {
			t.Errorf("package %q: %v", name, err)
		}
	}
}

func TestEnumNames(t *testing.T) {
	files, err := gen.Render(gen.Input{Package: "db", Enums: []gen.Enum{
		{Name: "Empty", DBName: "empty"},
		{Name: "Стан", DBName: "стан", Values: []gen.EnumValue{{Name: "СтанНовий", Value: "новий"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	typeCheck(t, fset, importer.ForCompiler(fset, "source", nil), files)
}

// A LEFT JOIN of a subquery next to one of a table leaves every NOT NULL
// column a candidate, because the first one names no table.
func TestOuterJoinOfSubquery(t *testing.T) {
	sql := "SELECT a.id, b.email FROM users a LEFT JOIN (SELECT 1) s ON true LEFT JOIN users b ON true"
	cfg := config.Config{}
	_, cat, err := Describe(&fakeDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{usersCol(1, "id", 20)}},
	}}, []qfQuery{{Name: "Get", SQL: sql}})
	if err != nil {
		t.Fatal(err)
	}
	c := &compiler{cfg: cfg, cat: cat}
	if got := c.outerTables(sql); got != nil {
		t.Fatalf("narrowed to %v", got)
	}
}
