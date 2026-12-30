//go:build integration

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the compiler, its emitted Go code and the driver together. The
// temporary consumer depends on the local module, including uncommitted code.
func TestIntegrationGeneratedDriver(t *testing.T) {
	c, dsn := freshDB(t)
	read := func(name string) []byte {
		t.Helper()
		p, err := os.ReadFile(filepath.Join("testdata", "driver", name))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := c.Exec(string(read("schema.sql"))); err != nil {
		t.Fatal(err)
	}
	columns, err := c.Query(`SELECT attname FROM pg_catalog.pg_attribute
		WHERE attrelid = 'required_sample'::regclass AND attnum > 0 ORDER BY attnum`)
	if err != nil {
		t.Fatal(err)
	}
	var params, nullable []string
	for _, row := range columns {
		arg := "@" + row[0].S
		params = append(params, arg)
		nullable = append(nullable, "-- override: "+arg+" nullable")
	}
	values := strings.Join(params, ", ")
	queries := files(t, map[string]string{"sample.sql": fmt.Sprintf(`
-- name: StoreRequired :one
INSERT INTO required_sample VALUES (%s) RETURNING *;

-- name: StoreOptional :one
%s
INSERT INTO optional_sample VALUES (%s) RETURNING *;

-- name: FillOptional :exec
INSERT INTO optional_sample SELECT * FROM required_sample;

-- name: ListOptional :many
SELECT * FROM optional_sample ORDER BY flag DESC NULLS LAST;

-- name: StreamRequired :iter
SELECT * FROM required_sample;

-- name: ClearOptional :execrows
DELETE FROM optional_sample;

-- name: NullElement :one
SELECT ARRAY[1,NULL]::int[];

-- name: Matrix :one
SELECT ARRAY[[1,2],[3,4]]::int[];

-- name: OffsetArray :one
SELECT '[0:1]={1,2}'::int[];
`, values, strings.Join(nullable, "\n"), values)})
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGC_DATABASE_URL", dsn)
	for _, policy := range []string{"pointer", "sqlnull"} {
		t.Run(policy, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, p []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), p, 0644); err != nil {
					t.Fatal(err)
				}
			}
			write("go.mod", []byte(fmt.Sprintf("module example.com/sample\n\ngo 1.24\n\nrequire github.com/goloop/pgc v1.0.0\nreplace github.com/goloop/pgc => %q\n", filepath.ToSlash(root))))
			write("pgc.json", []byte(fmt.Sprintf(`{"queries":%q,"out":%q,"package":"sample","nullable":%q,"types":{"int4range":"string"}}`, queries, dir, policy)))
			if err := run([]string{"generate", "-c", filepath.Join(dir, "pgc.json")}); err != nil {
				t.Fatal(err)
			}
			write("probe_test.go", read("probe_test.go"))
			cmd := exec.CommandContext(t.Context(), "go", "test", "-race", "-count=1", "-tags=integration", "-v", ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOWORK=off", "PGC_TEST_NULLABLE="+policy)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("generated package failed: %v\n%s", err, out)
			}
			t.Logf("%d fields per policy\n%s", len(columns), out)
		})
	}
}
