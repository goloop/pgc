package migrate

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"
	"time"
)

func TestInvalidInputs(t *testing.T) {
	ctx := context.Background()
	source := fstest.MapFS{}
	if _, err := Apply(ctx, "", nil, Options{}); err == nil {
		t.Fatal("nil source accepted")
	}
	if _, err := Apply(ctx, "", source, Options{LockTimeout: -1 * time.Second}); err == nil {
		t.Fatal("negative timeout accepted")
	}
	if _, err := Status(ctx, "bad://", source); err == nil {
		t.Fatal("invalid URL accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Apply(cancelled, "", source, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	db := session{ctx: cancelled}
	if err := db.Exec("SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := db.Query("SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
