package store

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
)

// OpenTestPool connects to TEST_DATABASE_URL and applies migrations.
//
// Tests skip without it, so `go test ./...` stays useful on a machine with no
// database while scripts/integration-test.sh runs the full set. That script
// creates the same non-superuser role the compose stack uses, so row-level
// security is exercised rather than bypassed.
func OpenTestPool(t *testing.T) *Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := Migrate(ctx, pool, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	if err := pool.CheckIsolation(ctx); err != nil {
		t.Fatalf("test database bypasses row-level security, so isolation "+
			"tests would pass vacuously: %v", err)
	}
	return pool
}
