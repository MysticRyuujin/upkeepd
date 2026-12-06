package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLockID guards schema changes across instances. Postgres advisory
// locks are keyed by an arbitrary int64; this one is a fixed random value so
// two Upkeepd replicas starting together cannot both run goose and race on
// the same DDL. Never change it: an older replica mid-upgrade would take a
// different lock and the mutual exclusion would be lost.
const migrationLockID int64 = 6_213_479_180_552_361_144

// migrationLockTimeout bounds the wait for a peer's migration. A rolling
// upgrade should finish well inside it, and failing is better than a replica
// that hangs on startup with no explanation.
const migrationLockTimeout = 5 * time.Minute

// ErrSchemaOutOfDate reports a database older than the binary expects. It is
// returned when automatic migration is disabled, so readiness can fail loudly
// rather than let the app serve queries against a schema it does not match.
var ErrSchemaOutOfDate = errors.New("database schema is out of date")

func gooseProvider(db *sql.DB) (*goose.Provider, error) {
	// goose reads from the root of the filesystem it is given, so strip the
	// embed prefix rather than shipping migrations named "migrations/...".
	root, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	return goose.NewProvider(goose.DialectPostgres, db, root)
}

// Migrate applies pending migrations while holding a Postgres advisory lock.
func Migrate(ctx context.Context, pool *Pool, log *slog.Logger) error {
	db := stdlib.OpenDBFromPool(pool.pool)
	defer db.Close()

	// The lock must live on one session for its whole duration, so take a
	// dedicated connection rather than letting the pool hand out another.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Close()

	lockCtx, cancel := context.WithTimeout(ctx, migrationLockTimeout)
	defer cancel()

	if _, err := conn.ExecContext(lockCtx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		// Use the parent context: the lock must be released even when the
		// timeout above is what ended the migration.
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", migrationLockID); err != nil {
			log.Error("release migration lock", "error", err)
		}
	}()

	provider, err := gooseProvider(db)
	if err != nil {
		return fmt.Errorf("open migration provider: %w", err)
	}

	results, err := provider.Up(ctx)
	if err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	for _, r := range results {
		log.Info("applied migration", "version", r.Source.Version, "name", r.Source.Path, "duration", r.Duration)
	}
	if len(results) == 0 {
		log.Debug("schema already current")
	}
	return nil
}

// CheckSchema reports whether the database matches the migrations compiled
// into this binary. Readiness uses it so an instance started with automatic
// migration disabled refuses traffic instead of failing query by query.
func CheckSchema(ctx context.Context, pool *Pool) error {
	db := stdlib.OpenDBFromPool(pool.pool)
	defer db.Close()

	provider, err := gooseProvider(db)
	if err != nil {
		return fmt.Errorf("open migration provider: %w", err)
	}

	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	sources := provider.ListSources()
	if len(sources) == 0 {
		return nil
	}

	want := sources[len(sources)-1].Version
	if current != want {
		return fmt.Errorf("%w: database is at version %d, binary expects %d",
			ErrSchemaOutOfDate, current, want)
	}
	return nil
}
