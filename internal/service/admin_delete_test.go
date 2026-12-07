package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store"
)

// Deleting the sole owner of a household must be refused.
//
// The guard reads household_members, which carries a policy admitting only the
// caller's own rows or a scoped household. Run Unscoped it saw nothing,
// counted zero sole ownerships, and deleted the account anyway; the membership
// cascaded away and left a household with no members at all, invisible to
// everyone including an instance administrator.
func TestDeleteAccountRefusesSoleOwnerUnderRLS(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	admin := makeUser(t, db, uuid.NewString()+"@example.com")
	makeAdmin(t, db, admin.ID)

	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name:     "Sole Owner House",
		Timezone: "UTC",
		OwnerID:  owner.ID,
	})
	if err != nil {
		t.Fatalf("Create household: %v", err)
	}

	err = NewAdmin(db, nil).DeleteAccount(ctx, admin.ID, owner.ID, nil)
	if !errors.Is(err, ErrLastOwner) {
		t.Fatalf("DeleteAccount error = %v, want ErrLastOwner", err)
	}

	// The account survives, and so does the membership that makes the
	// household administrable.
	var members int
	if err := db.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			"SELECT count(*) FROM household_members WHERE household_id = $1", hh.ID,
		).Scan(&members)
	}); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if members != 1 {
		t.Errorf("household has %d members, want 1", members)
	}
}

func makeAdmin(t *testing.T, db *store.Pool, id uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE users SET is_admin = true WHERE id = $1", id)
		return err
	}); err != nil {
		t.Fatalf("promote %s: %v", id, err)
	}
}

// The account UPKEEPD_ADMIN_EMAIL names is the deployment's, not the app's.
// Another administrator can neither demote, disable, nor delete it, and the
// account list says so, so the screen can stop offering those buttons.
func TestConfiguredAdminCannotBeRetiredInTheApp(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	configured := makeUser(t, db, uuid.NewString()+"@example.com")
	makeAdmin(t, db, configured.ID)
	other := makeUser(t, db, uuid.NewString()+"@example.com")
	makeAdmin(t, db, other.ID)

	admin, err := NewAdmin(db, nil).WithConfiguredAdmin(configured.Email)
	if err != nil {
		t.Fatalf("WithConfiguredAdmin: %v", err)
	}

	if err := admin.UpdateAccount(ctx, other.ID, configured.ID, new(false), nil); !errors.Is(err, ErrConfiguredAdmin) {
		t.Errorf("demote error = %v, want ErrConfiguredAdmin", err)
	}
	if err := admin.UpdateAccount(ctx, other.ID, configured.ID, nil, new(true)); !errors.Is(err, ErrConfiguredAdmin) {
		t.Errorf("disable error = %v, want ErrConfiguredAdmin", err)
	}
	if err := admin.DeleteAccount(ctx, other.ID, configured.ID, nil); !errors.Is(err, ErrConfiguredAdmin) {
		t.Errorf("DeleteAccount error = %v, want ErrConfiguredAdmin", err)
	}

	// The other administrator is still an ordinary account.
	if err := admin.UpdateAccount(ctx, configured.ID, other.ID, new(false), nil); err != nil {
		t.Errorf("demoting the other administrator: %v", err)
	}

	accounts, err := admin.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	for _, a := range accounts {
		if want := a.ID == configured.ID; a.ConfiguredAdmin != want {
			t.Errorf("%s configured_admin = %v, want %v", a.Email, a.ConfiguredAdmin, want)
		}
	}
}
