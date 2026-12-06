package store

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
)

// testPool connects to the database named by TEST_DATABASE_URL. Tests that
// need Postgres skip without it, so `go test ./...` stays useful on a machine
// with no database while CI runs the full set.
func testPool(t *testing.T) *Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	pool, err := Open(context.Background(), url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMigrateIsIdempotent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	log := discardLogger()

	if err := Migrate(ctx, pool, log); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := CheckSchema(ctx, pool); err != nil {
		t.Fatalf("CheckSchema after migrate: %v", err)
	}

	// Restarting a healthy instance must not error or reapply anything.
	if err := Migrate(ctx, pool, log); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if err := CheckSchema(ctx, pool); err != nil {
		t.Fatalf("CheckSchema after second migrate: %v", err)
	}
}

func TestMigrateUnderConcurrency(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// Two replicas starting together must not race on DDL. The advisory lock
	// serializes them; without it this reliably fails on duplicate types.
	//
	// Each replica gets its own pool, as real ones do. With one shared pool
	// the waiters hold every connection, and on a small runner the lock holder
	// has none left to migrate with.
	const replicas = 4
	errs := make(chan error, replicas)
	for range replicas {
		replica := testPool(t)
		go func() { errs <- Migrate(ctx, replica, discardLogger()) }()
	}
	for i := range replicas {
		if err := <-errs; err != nil {
			t.Errorf("replica %d: %v", i, err)
		}
	}

	if err := CheckSchema(ctx, pool); err != nil {
		t.Errorf("CheckSchema: %v", err)
	}
}
