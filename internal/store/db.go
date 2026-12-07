// Package store owns database connectivity, migrations, and generated queries.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool wraps a pgx pool so callers depend on this package rather than on pgx
// directly, which keeps the driver swappable and gives migrations somewhere
// to reach for a database/sql handle.
type Pool struct {
	pool *pgxpool.Pool
}

// Open connects to Postgres and verifies the connection before returning, so
// a bad DATABASE_URL fails at startup instead of on the first request.
func Open(ctx context.Context, databaseURL string) (*Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}

	// Recycle connections so a long-lived instance survives a database
	// failover or a rotated credential without a restart.
	cfg.MaxConnLifetime = time.Hour
	cfg.MaxConnIdleTime = 30 * time.Minute
	cfg.HealthCheckPeriod = time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Pool{pool: pool}, nil
}

func (p *Pool) Close() { p.pool.Close() }

// Ping reports whether the database is reachable. Readiness calls it.
func (p *Pool) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

// ErrSuperuserConnection reports an application connection that bypasses RLS.
var ErrSuperuserConnection = errors.New("application is connected to Postgres as a superuser or table owner")

// ErrTenantTableUnprotected reports a tenant table that row-level security
// does not cover, for example after a restore that dropped its policies.
var ErrTenantTableUnprotected = errors.New("tenant table is not protected by row-level security")

// tenantTables lists every table that holds household data. Each must keep
// row-level security, FORCE, and at least one policy. A table with RLS turned
// off passes the FORCE check, so the list is checked by name.
var tenantTables = []string{
	"task_categories", "asset_types", "assets", "meters", "meter_readings",
	"tasks", "schedule_revisions", "meter_conditions", "task_dependencies",
	"task_occurrences", "completions", "attachments",
	"calendar_accounts", "external_events", "sync_cursors",
	"audit_log", "households", "household_members", "completion_tokens",
	"ics_feeds", "oauth_states", "occurrence_tombstones", "watch_channels",
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// CheckIsolation verifies that row-level security actually applies to this
// connection. Postgres exempts superusers and table owners from RLS, so an
// instance connected as either has no tenant isolation at all while appearing
// to work normally. Startup refuses to serve and readiness fails when this
// returns an error.
func (p *Pool) CheckIsolation(ctx context.Context) error {
	return checkIsolation(ctx, p.pool)
}

func checkIsolation(ctx context.Context, q rowQuerier) error {
	var superuser, bypass bool
	err := q.QueryRow(ctx, `
		SELECT rolsuper, rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user
	`).Scan(&superuser, &bypass)
	if err != nil {
		return fmt.Errorf("read current role: %w", err)
	}
	if superuser || bypass {
		return fmt.Errorf("%w: current_user is exempt from row-level security", ErrSuperuserConnection)
	}

	// Owning a table also bypasses RLS unless FORCE is set. The migrations do
	// set FORCE, so verify that rather than assuming it survived a restore.
	var unforced int
	err = q.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relrowsecurity AND NOT c.relforcerowsecurity
	`).Scan(&unforced)
	if err != nil {
		return fmt.Errorf("read row-level security settings: %w", err)
	}
	if unforced > 0 {
		return fmt.Errorf("%w: %d tables have row-level security without FORCE", ErrSuperuserConnection, unforced)
	}

	rows, err := q.Query(ctx, `
		SELECT t.name
		FROM unnest($1::text[]) AS t(name)
		LEFT JOIN pg_class c
			ON c.relname = t.name AND c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'
		WHERE c.oid IS NULL
			OR NOT c.relrowsecurity
			OR NOT c.relforcerowsecurity
			OR NOT EXISTS (SELECT 1 FROM pg_policy pol WHERE pol.polrelid = c.oid)
		ORDER BY t.name
	`, tenantTables)
	if err != nil {
		return fmt.Errorf("read tenant table policies: %w", err)
	}
	unprotected, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("read tenant table policies: %w", err)
	}
	if len(unprotected) > 0 {
		return fmt.Errorf("%w: %s", ErrTenantTableUnprotected, strings.Join(unprotected, ", "))
	}
	return nil
}

// Raw exposes the underlying pgx pool.
//
// Needed for LISTEN, which binds to a session and so cannot go through the
// helpers that wrap every call in a scoped transaction. Prefer Tx, InHousehold,
// or AsUser everywhere else, so row-level security is always applied.
func (p *Pool) Raw() *pgxpool.Pool { return p.pool }
