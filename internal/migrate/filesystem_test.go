package migrate

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func TestFileSystem(t *testing.T) {
	assets := fstest.MapFS{
		"m/02_b.sql":      {Data: []byte("-- pgc: no-transaction\nSELECT 2; SELECT 3;")},
		"m/01_a.sql":      {Data: []byte("SELECT 1;")},
		"m/README":        {Data: []byte("ROLLBACK;")},
		"m/nested/09.sql": {Data: []byte("COMMIT;")},
		"ignored.sql":     {Data: []byte("END;")},
	}
	source, err := fs.Sub(assets, "m")
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeDB{noTable: true}
	status, err := StatusFS(db, source)
	if err != nil || len(status) != 2 || status[0].State != "pending" || db.has("CREATE TABLE") {
		t.Fatalf("status=%v, err=%v, scripts=%v", status, err, db.scripts)
	}
	r, err := RunFS(db, source, Options{})
	if err != nil || !slices.Equal(r.Applied, []string{"01_a.sql", "02_b.sql"}) {
		t.Fatalf("result=%v, err=%v", r, err)
	}
	if !db.has("'started'") || db.has("ROLLBACK") || db.has("SELECT 2; SELECT 3;") {
		t.Fatal(db.scripts)
	}
	db = &fakeDB{}
	assets["m/03_bad.sql"] = &fstest.MapFile{Data: []byte("COMMIT;")}
	if _, err := RunFS(db, source, Options{}); err == nil || !strings.Contains(err.Error(), "03_bad.sql") || len(db.scripts) != 0 {
		t.Fatalf("validation after starting a run: %v, %v", err, db.scripts)
	}
	if _, err := RunFS(db, nil, Options{}); err == nil {
		t.Fatal("nil source accepted")
	}
}
