package store

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestInstanceAdminScopeGrantsOnlyRegistry pins the boundary the admin screen
// depends on.
//
// The registry needs membership rows and the household list across every
// tenant, so an administrator can find a household nobody is left in. It must
// not become a way to read what is inside one: seeing that needs a household
// scope, which only an expiring, audited grant produces.
func TestInstanceAdminScopeGrantsOnlyRegistry(t *testing.T) {
	pool := OpenTestPool(t)
	ctx := context.Background()

	householdID := uuid.New()
	userID := uuid.New()

	// Seed one household with a member and one asset, through the ordinary
	// scoped path.
	if err := pool.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Scope test')`,
			userID, userID.String()+"@example.com")
		return err
	}); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO households (id, name, timezone) VALUES ($1, 'Scope test', 'UTC')`,
			householdID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO household_members (household_id, user_id, role) VALUES ($1, $2, 'owner')`,
			householdID, userID); err != nil {
			return err
		}
		var typeID string
		if err := tx.QueryRow(ctx,
			`INSERT INTO asset_types (household_id, name) VALUES ($1, 'General') RETURNING id`,
			householdID).Scan(&typeID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO assets (household_id, asset_type_id, name) VALUES ($1, $2, 'Secret asset')`,
			householdID, typeID)
		return err
	}); err != nil {
		t.Fatalf("seed household: %v", err)
	}

	if err := pool.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		var members int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM household_members WHERE user_id = $1`, userID).Scan(&members); err != nil {
			return err
		}
		if members != 1 {
			t.Errorf("membership count = %d, want 1", members)
		}

		// The household itself is visible, which is the whole point: one with
		// no members left has to be findable from somewhere.
		var households int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM households WHERE id = $1`, householdID).Scan(&households); err != nil {
			return err
		}
		if households != 1 {
			t.Errorf("household count = %d, want 1", households)
		}

		// Everything the household owns keeps its ordinary policy. This is the
		// line the whole design rests on: the registry says a household exists
		// and who is in it, and says nothing about what is in it.
		for _, table := range []string{"assets", "tasks", "task_occurrences", "attachments"} {
			var rows int
			if err := tx.QueryRow(ctx,
				`SELECT count(*) FROM `+table+` WHERE household_id = $1`, householdID).Scan(&rows); err != nil {
				return err
			}
			if rows != 0 {
				t.Errorf("instance admin mode exposed %d %s rows, want 0", rows, table)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("AsInstanceAdmin: %v", err)
	}

	// Writing a household is not admitted either. The registry reads; changing
	// one still needs its scope.
	if err := pool.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE households SET name = 'Renamed by an admin' WHERE id = $1`, householdID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			t.Errorf("instance admin mode renamed a household, want a policy refusal")
		}
		return nil
	}); err != nil {
		t.Fatalf("AsInstanceAdmin update: %v", err)
	}

	// The policy is read-only: no WITH CHECK, so a write must be refused.
	err := pool.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO household_members (household_id, user_id, role) VALUES ($1, $2, 'member')`,
			householdID, uuid.New())
		return err
	})
	if err == nil {
		t.Error("instance admin mode allowed a membership write, want a policy refusal")
	}
}

// TestAHouseholdCannotForgeAnAdminAuditEntry pins the one column the
// instance-wide audit view trusts.
//
// That view keys on by_instance_admin, so a household scope that could set it
// would be able to put a row of its own choosing in front of every
// administrator. Nothing but the administration service writes audit entries
// today, and this is what keeps that true when something else does.
func TestAHouseholdCannotForgeAnAdminAuditEntry(t *testing.T) {
	pool := OpenTestPool(t)
	ctx := context.Background()

	householdID := uuid.New()
	if err := pool.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO households (id, name, timezone) VALUES ($1, 'Forge test', 'UTC')`,
			householdID)
		return err
	}); err != nil {
		t.Fatalf("seed household: %v", err)
	}

	// An ordinary entry from inside the household is fine.
	if err := pool.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO audit_log (household_id, action, subject) VALUES ($1, 'task.completed', 'task')`,
			householdID)
		return err
	}); err != nil {
		t.Fatalf("an ordinary audit entry was refused: %v", err)
	}

	// Claiming to be administration is not.
	err := pool.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO audit_log (household_id, action, subject, by_instance_admin)
			 VALUES ($1, 'admin.household.open', 'household', true)`,
			householdID)
		return err
	})
	if err == nil {
		t.Error("a household scope set by_instance_admin, so it can forge a row into the admin view")
	}

	// Administration acting in the household may, which is how the real
	// entries are written.
	if err := pool.Tx(ctx, Scope{
		InstanceAdmin: true, HouseholdIDs: []uuid.UUID{householdID},
	}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO audit_log (household_id, action, subject, by_instance_admin)
			 VALUES ($1, 'admin.household.open', 'household', true)`,
			householdID)
		return err
	}); err != nil {
		t.Errorf("administration could not write its own audit entry: %v", err)
	}
}

func TestInHouseholdSnapshotIsReadOnlyRepeatableRead(t *testing.T) {
	pool := OpenTestPool(t)
	ctx := context.Background()

	var isolation, readOnly string
	if err := pool.InHouseholdSnapshot(ctx, uuid.New(), func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT current_setting('transaction_isolation'),
			current_setting('transaction_read_only')`).Scan(&isolation, &readOnly)
	}); err != nil {
		t.Fatalf("InHouseholdSnapshot: %v", err)
	}
	if isolation != "repeatable read" || readOnly != "on" {
		t.Errorf("isolation = %q, read only = %q; want \"repeatable read\" and \"on\"", isolation, readOnly)
	}
}
