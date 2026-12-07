package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestCheckIsolationAcceptsTheProductionRole guards the assumption the whole
// tenancy design rests on: the role Upkeepd connects as is subject to
// row-level security. A superuser, a BYPASSRLS role, or a table owner without
// FORCE would all read every household's data while looking healthy.
func TestCheckIsolationAcceptsTheProductionRole(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool, discardLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := pool.CheckIsolation(ctx); err != nil {
		t.Fatalf("CheckIsolation: %v\n\nThe test database is connected as a role "+
			"that bypasses row-level security. Run tests through "+
			"scripts/integration-test.sh, which creates the non-superuser role "+
			"the compose stack uses.", err)
	}
}

func TestCheckIsolationRejectsUnforcedPolicy(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool, discardLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// A restore from a dump can lose FORCE while keeping the policy, which
	// leaves the owner reading every row with the policy still listed.
	if _, err := pool.pool.Exec(ctx, "ALTER TABLE tasks NO FORCE ROW LEVEL SECURITY"); err != nil {
		t.Fatalf("weaken policy: %v", err)
	}
	t.Cleanup(func() {
		pool.pool.Exec(ctx, "ALTER TABLE tasks FORCE ROW LEVEL SECURITY")
	})

	err := pool.CheckIsolation(ctx)
	if !errors.Is(err, ErrSuperuserConnection) {
		t.Errorf("CheckIsolation = %v, want it to reject an unforced policy", err)
	}
}

func TestCheckIsolationRejectsUnprotectedTenantTable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool, discardLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Inside a transaction that rolls back, so packages testing in parallel
	// against the same database never see the table unprotected.
	tx, err := pool.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, stmt := range []string{
		"DROP POLICY watch_lookup ON watch_channels",
		"DROP POLICY watch_write ON watch_channels",
		"ALTER TABLE watch_channels NO FORCE ROW LEVEL SECURITY",
		"ALTER TABLE watch_channels DISABLE ROW LEVEL SECURITY",
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	err = checkIsolation(ctx, tx)
	if !errors.Is(err, ErrTenantTableUnprotected) {
		t.Errorf("checkIsolation = %v, want it to reject an unprotected tenant table", err)
	}
}

// TestTenantTablesMatchSchema keeps the isolation check in step with the
// schema: a new table with a policy must join the list, and a listed table
// must keep a policy.
func TestTenantTablesMatchSchema(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool, discardLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	rows, err := pool.pool.Query(ctx, `
		SELECT DISTINCT c.relname
		FROM pg_policy pol
		JOIN pg_class c ON c.oid = pol.polrelid
		WHERE c.relnamespace = 'public'::regnamespace
		ORDER BY c.relname
	`)
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	withPolicy, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}

	listed := slices.Clone(tenantTables)
	slices.Sort(listed)
	if !slices.Equal(listed, withPolicy) {
		t.Errorf("tenantTables = %v\ntables with a policy = %v", listed, withPolicy)
	}
}

// TestRowLevelSecurityBlocksCrossHouseholdAccess exercises the policies
// themselves rather than the health check, so a future migration that drops a
// policy fails here.
func TestRowLevelSecurityBlocksCrossHouseholdAccess(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool, discardLogger()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const houseA = "11111111-1111-1111-1111-111111111111"
	const houseB = "22222222-2222-2222-2222-222222222222"

	err := pool.InHouseholds(ctx, []uuid.UUID{uuid.MustParse(houseA), uuid.MustParse(houseB)}, func(tx pgx.Tx) error {
		for _, id := range []string{houseA, houseB} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO households (id, name) VALUES ($1, $2)
				 ON CONFLICT (id) DO NOTHING`, id, "House "+id[:1]); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO task_categories (household_id, name) VALUES ($1, 'Auto'), ($2, 'Pets')
			 ON CONFLICT DO NOTHING`, houseA, houseB)
		return err
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	var visible int
	if err := pool.InHousehold(ctx, uuid.MustParse(houseA), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM task_categories").Scan(&visible)
	}); err != nil {
		t.Fatalf("count: %v", err)
	}
	if visible != 1 {
		t.Errorf("scoped to one household, saw %d categories, want 1", visible)
	}

	// An UPDATE naming the other household explicitly must still touch nothing.
	if err := pool.InHousehold(ctx, uuid.MustParse(houseA), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			"UPDATE task_categories SET name = 'hijacked' WHERE household_id = $1", houseB)
		if err != nil {
			return err
		}
		if n := tag.RowsAffected(); n != 0 {
			t.Errorf("cross-household update touched %d rows, want 0", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	// With no context at all, nothing is visible.
	var unscoped int
	if err := pool.pool.QueryRow(ctx, "SELECT count(*) FROM task_categories").Scan(&unscoped); err != nil {
		t.Fatalf("unscoped count: %v", err)
	}
	if unscoped != 0 {
		t.Errorf("with no household context, saw %d categories, want 0", unscoped)
	}
}
