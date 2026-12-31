package compile

import (
	"errors"
	"strings"
	"testing"

	"github.com/goloop/pgc/internal/pgwire"
)

// featuresDB serves a catalog exercising domains, arrays, schemas and
// joins:
//
//	public.users : id int8 NOT NULL, email email_dom (domain over text)
//	               NOT NULL, tags _int4 (integer[]) NULL
//	public.orders: id int8 NOT NULL, user_id int8 NOT NULL
//	audit.users  : id int8 NOT NULL
type featuresDB struct {
	statements map[string]*pgwire.Statement
}

func (f *featuresDB) Describe(query string) (*pgwire.Statement, error) {
	st, ok := f.statements[query]
	if !ok {
		return nil, &pgwire.ServerError{
			Severity: "ERROR", Code: "42601", Message: "no such fixture",
		}
	}
	return st, nil
}

func (f *featuresDB) Query(sql string) ([][]pgwire.Value, error) {
	v := func(s string) pgwire.Value { return pgwire.Value{S: s, Valid: true} }
	switch {
	case strings.Contains(sql, "pg_enum"):
		return nil, nil
	case strings.Contains(sql, "pg_type"):
		return [][]pgwire.Value{
			{v("20"), v("int8"), v("b"), v("N"), v("0"), v("0")},
			{v("23"), v("int4"), v("b"), v("N"), v("0"), v("0")},
			{v("25"), v("text"), v("b"), v("S"), v("0"), v("0")},
			{v("400"), v("email_dom"), v("d"), v("S"), v("0"), v("25")},
			{v("1007"), v("_int4"), v("b"), v("A"), v("23"), v("0")},
		}, nil
	case strings.Contains(sql, "pg_attribute"):
		return [][]pgwire.Value{
			{v("100"), v("1"), v("id"), v("20"), v("t")},
			{v("100"), v("2"), v("email"), v("400"), v("t")},
			{v("100"), v("3"), v("tags"), v("1007"), v("f")},
			{v("200"), v("1"), v("id"), v("20"), v("t")},
			{v("200"), v("2"), v("user_id"), v("20"), v("t")},
			{v("210"), v("1"), v("id"), v("20"), v("t")},
		}, nil
	case strings.Contains(sql, "pg_class"):
		return [][]pgwire.Value{
			{v("100"), v("users"), v("public")},
			{v("200"), v("orders"), v("public")},
			{v("210"), v("users"), v("audit")},
		}, nil
	}
	return nil, nil
}

func col(table uint32, attnum int16, name string, typ uint32) pgwire.Column {
	return pgwire.Column{Name: name, TypeOID: typ, TableOID: table, Attnum: attnum}
}

func usersFull(t uint32) []pgwire.Column {
	return []pgwire.Column{
		col(t, 1, "id", 20), col(t, 2, "email", 400), col(t, 3, "tags", 1007),
	}
}

func TestDomainArrayAndCustomType(t *testing.T) {
	sql := "SELECT id, email, tags FROM users WHERE id = ANY($1)"
	custom := "SELECT id FROM users WHERE email = $1"
	dir := writeQueries(t, `-- name: FindUsers :many
`+sql+`;

-- name: FindByEmail :many
-- override: $1 example.com/app/ident.Email
`+custom+`;
`)

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {
			ParamOIDs: []uint32{1007},
			Columns:   usersFull(100),
		},
		custom: {
			ParamOIDs: []uint32{25},
			Columns:   []pgwire.Column{col(100, 1, "id", 20)},
		},
	}}
	res, err := Run(db, testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}

	byName := map[string]string{}
	for _, f := range res.Files {
		byName[f.Name] = string(f.Data)
	}

	models := byName["models.go"]
	for _, want := range []string{
		"Email string",  // domain resolved to its base
		"Tags  []int32", // nullable array stays a plain slice
	} {
		if !strings.Contains(models, want) {
			t.Errorf("models.go missing %q:\n%s", want, models)
		}
	}

	users := byName["users.sql.go"]
	for _, want := range []string{
		"func (q *Queries) FindUsers(ctx context.Context, id []int32) ([]User, error) {",
		"q.db.QueryContext(ctx, findUsers, int32Array(id))",
		"(*int32Array)(&u.Tags)",
		"func (q *Queries) FindByEmail(ctx context.Context, email ident.Email) ([]int64, error) {",
		"\"example.com/app/ident\"",
	} {
		if !strings.Contains(users, want) {
			t.Errorf("users.sql.go missing %q:\n%s", want, users)
		}
	}

	arrays, ok := byName["pgarray.go"]
	if !ok {
		t.Fatal("pgarray.go was not emitted")
	}
	for _, want := range []string{
		"type int32Array []int32",
		"func (a *int32Array) Scan(src any) error {",
		"func (a int32Array) Value() (driver.Value, error) {",
		"func pgArrayElems(src any, who string) ([]string, error) {",
	} {
		if !strings.Contains(arrays, want) {
			t.Errorf("pgarray.go missing %q:\n%s", want, arrays)
		}
	}
}

func TestSchemaCollisionAndRename(t *testing.T) {
	pub := "SELECT id, email, tags FROM users"
	aud := "SELECT id FROM audit.users FOR UPDATE"
	src := `-- name: PublicUsers :many
` + pub + `;

-- name: AuditUsers :many
-- embed: audit.users
` + aud + `;
`
	statements := map[string]*pgwire.Statement{
		pub: {Columns: usersFull(100)},
		aud: {Columns: []pgwire.Column{col(210, 1, "id", 20)}},
	}

	// Without a rename both tables become "Users": a collision.
	dir := writeQueries(t, src)
	cfg := testConfig(dir)
	cfg.Rename = nil
	if _, err := Run(&featuresDB{statements: statements}, cfg); err == nil ||
		!strings.Contains(err.Error(), "collides") {
		t.Fatalf("want collision error, got %v", err)
	}

	// A schema-qualified rename resolves it.
	cfg.Rename = map[string]string{"audit.users": "AuditUser"}
	res, err := Run(&featuresDB{statements: statements}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var models string
	for _, f := range res.Files {
		if f.Name == "models.go" {
			models = string(f.Data)
		}
	}
	if !strings.Contains(models, "// AuditUser mirrors one row of the audit.users table.") {
		t.Errorf("schema-qualified model doc missing:\n%s", models)
	}
}

func TestEmbed(t *testing.T) {
	sql := "SELECT o.id, o.user_id, u.id, u.email, u.tags " +
		"FROM orders o JOIN users u ON u.id = o.user_id"
	dir := writeQueries(t, `-- name: OrdersWithUser :many
-- embed: public.users as Buyer
`+sql+`;
`)

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: append(
			[]pgwire.Column{col(200, 1, "id", 20), col(200, 2, "user_id", 20)},
			usersFull(100)...)},
	}}
	res, err := Run(db, testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	var users string
	for _, f := range res.Files {
		if f.Name == "users.sql.go" {
			users = string(f.Data)
		}
	}
	for _, want := range []string{
		"type OrdersWithUserRow struct {",
		"Buyer  User",
		"rows.Scan(&r.ID, &r.UserID, &r.Buyer.ID, &r.Buyer.Email, (*int32Array)(&r.Buyer.Tags))",
	} {
		if !strings.Contains(users, want) {
			t.Errorf("missing %q:\n%s", want, users)
		}
	}
}

// A table of the same name in another schema, loaded for another query, does
// not make a bare name ambiguous: the query itself says which one it returns.
func TestEmbedBareNameInTwoSchemas(t *testing.T) {
	join := "SELECT o.id, o.user_id, u.id, u.email, u.tags " +
		"FROM orders o JOIN users u ON u.id = o.user_id"
	other := "SELECT id FROM audit.users"
	statements := map[string]*pgwire.Statement{
		join: {Columns: append(
			[]pgwire.Column{col(200, 1, "id", 20), col(200, 2, "user_id", 20)},
			usersFull(100)...)},
		other: {Columns: []pgwire.Column{col(210, 1, "id", 20)}},
	}
	run := func(query string) (string, error) {
		cfg := testConfig(writeQueries(t, "-- name: AuditIDs :many\n"+other+
			";\n\n-- name: OrdersWithUser :many\n-- embed: users as Buyer\n"+query+";\n"))
		cfg.Rename = map[string]string{"audit.users": "AuditUser"}
		res, err := Run(&featuresDB{statements: statements}, cfg)
		if err != nil {
			return "", err
		}
		for _, f := range res.Files {
			if f.Name == "users.sql.go" {
				return string(f.Data), nil
			}
		}
		return "", errors.New("no users.sql.go")
	}
	users, err := run(join)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(users, "Buyer  User") {
		t.Errorf("the public table was not embedded:\n%s", users)
	}

	// Both tables in one result: only the author can say which is meant.
	both := "SELECT u.id, u.email, u.tags, a.id AS audit_id FROM users u, audit.users a"
	statements[both] = &pgwire.Statement{Columns: append(usersFull(100), col(210, 1, "audit_id", 20))}
	if _, err := run(both); err == nil || !strings.Contains(err.Error(), "is ambiguous") {
		t.Fatalf("err = %v", err)
	}
}

// After ALTER TABLE ADD COLUMN the attnum order differs from what a human
// writes: a full-set SELECT in any order must still reuse the model, with
// Scan following the SELECT order.
func TestPermutedModelReuse(t *testing.T) {
	sql := "SELECT tags, id, email FROM users"
	dir := writeQueries(t, "-- name: Everything :many\n"+sql+";\n")

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{
			col(100, 3, "tags", 1007), col(100, 1, "id", 20), col(100, 2, "email", 400),
		}},
	}}
	res, err := Run(db, testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	var users string
	for _, f := range res.Files {
		if f.Name == "users.sql.go" {
			users = string(f.Data)
		}
	}
	for _, want := range []string{
		"func (q *Queries) Everything(ctx context.Context) ([]User, error) {",
		// Scan order follows the SELECT, not the struct.
		"rows.Scan((*int32Array)(&u.Tags), &u.ID, &u.Email)",
	} {
		if !strings.Contains(users, want) {
			t.Errorf("missing %q:\n%s", want, users)
		}
	}
}

// An embedded run matches as a set too, in any order.
func TestPermutedEmbed(t *testing.T) {
	sql := "SELECT o.id, o.user_id, u.email, u.id, u.tags " +
		"FROM orders o JOIN users u ON u.id = o.user_id"
	dir := writeQueries(t, "-- name: WithBuyer :many\n-- embed: public.users as Buyer\n"+sql+";\n")

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{
			col(200, 1, "id", 20), col(200, 2, "user_id", 20),
			col(100, 2, "email", 400), col(100, 1, "id", 20), col(100, 3, "tags", 1007),
		}},
	}}
	res, err := Run(db, testConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	var users string
	for _, f := range res.Files {
		if f.Name == "users.sql.go" {
			users = string(f.Data)
		}
	}
	want := "rows.Scan(&r.ID, &r.UserID, &r.Buyer.Email, &r.Buyer.ID, (*int32Array)(&r.Buyer.Tags))"
	if !strings.Contains(users, want) {
		t.Errorf("missing %q:\n%s", want, users)
	}
}

// A repeated physical column is not a permutation: it must fall through to
// the duplicate-field error, not silently match.
func TestRepeatedColumnIsNotAPermutation(t *testing.T) {
	sql := "SELECT id, id, email FROM users"
	dir := writeQueries(t, "-- name: Doubled :many\n"+sql+";\n")

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{
			col(100, 1, "id", 20), col(100, 1, "id", 20), col(100, 2, "email", 400),
		}},
	}}
	if _, err := Run(db, testConfig(dir)); err == nil ||
		!strings.Contains(err.Error(), "duplicate result field") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmbedNoRun(t *testing.T) {
	sql := "SELECT o.id, u.email FROM orders o JOIN users u ON true"
	dir := writeQueries(t, "-- name: Partial :many\n-- embed: public.users\n"+sql+";\n")

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{
			col(200, 1, "id", 20), col(100, 2, "email", 400),
		}},
	}}
	if _, err := Run(db, testConfig(dir)); err == nil ||
		!strings.Contains(err.Error(), "full column set") {
		t.Fatalf("want embed-run error, got %v", err)
	}
}

func TestJSONTagsAndQuerier(t *testing.T) {
	sql := "SELECT id, email, bio FROM users WHERE id = $1"
	dir := writeQueries(t, "-- name: GetUser :one\n"+sql+";\n")

	db := &fakeDB{statements: map[string]*pgwire.Statement{
		sql: {
			ParamOIDs: []uint32{20},
			Columns: []pgwire.Column{
				usersCol(1, "id", 20), usersCol(2, "email", 25), usersCol(3, "bio", 25),
			},
		},
	}}
	cfg := testConfig(dir)
	cfg.JSONTags = true
	cfg.Interface = true

	res, err := Run(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]string{}
	for _, f := range res.Files {
		byName[f.Name] = string(f.Data)
	}

	if !strings.Contains(byName["models.go"], "Bio   *string `json:\"bio\"`") {
		t.Errorf("json tag missing:\n%s", byName["models.go"])
	}
	querier, ok := byName["querier.go"]
	if !ok {
		t.Fatal("querier.go was not emitted")
	}
	for _, want := range []string{
		"type Querier interface {",
		"GetUser(ctx context.Context, id int64) (User, error)",
		"var _ Querier = (*Queries)(nil)",
	} {
		if !strings.Contains(querier, want) {
			t.Errorf("querier.go missing %q:\n%s", want, querier)
		}
	}
}

// A querier must not import packages that only row struct fields use: the
// interface mentions the structs by name alone.
func TestQuerierImportsOnlySignatureTypes(t *testing.T) {
	sql := "SELECT id, email FROM users ORDER BY id"
	dir := writeQueries(t, "-- name: Pairs :many\n"+sql+";\n")

	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: []pgwire.Column{
			// tags is _int4: the row struct field needs the array helper,
			// but the querier signature only says PairsRow.
			col(100, 1, "id", 20), col(100, 3, "tags", 1007),
		}},
	}}
	cfg := testConfig(dir)
	cfg.Interface = true
	res, err := Run(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Files {
		if f.Name != "querier.go" {
			continue
		}
		src := string(f.Data)
		if strings.Contains(src, "\"time\"") || strings.Contains(src, "encoding/json") {
			t.Errorf("querier.go pulls field-type imports:\n%s", src)
		}
		if !strings.Contains(src, `import "context"`) {
			t.Errorf("querier.go must still import context:\n%s", src)
		}
	}
}

// An override on a column of an embedded table would be lost inside the shared
// model struct, so it is refused with a way out rather than dropped.
func TestEmbedRefusesATypeChangingOverride(t *testing.T) {
	sql := "SELECT o.id, o.user_id, u.id, u.email, u.tags " +
		"FROM orders o LEFT JOIN users u ON u.id = o.user_id"
	dir := writeQueries(t, `-- name: OrdersWithUser :many
-- embed: public.users as Buyer
-- override: email nullable
`+sql+`;
`)
	db := &featuresDB{statements: map[string]*pgwire.Statement{
		sql: {Columns: append(
			[]pgwire.Column{col(200, 1, "id", 20), col(200, 2, "user_id", 20)},
			usersFull(100)...)},
	}}
	_, err := Run(db, testConfig(dir))
	if err == nil || !strings.Contains(err.Error(), "override") {
		t.Fatalf("err = %v, want the embed refused over the override", err)
	}
	if !strings.Contains(err.Error(), "shared User struct") {
		t.Fatalf("unexpected error: %v", err)
	}
}
