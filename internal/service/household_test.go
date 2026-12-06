package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func testDB(t *testing.T) *store.Pool {
	t.Helper()
	return store.OpenTestPool(t)
}

func makeUser(t *testing.T, db *store.Pool, email string) dbgen.User {
	t.Helper()
	var u dbgen.User
	err := db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		var err error
		u, err = dbgen.New(tx).CreateUser(context.Background(), dbgen.CreateUserParams{
			Email:       email,
			DisplayName: "Test " + email,
		})
		return err
	})
	if err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}
	return u
}

func TestCreateHouseholdBootstrapsUnderRLS(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")

	// The interesting part: the household row must be inserted while scoped to
	// an id that does not exist yet, or the WITH CHECK policy rejects it.
	hh, err := h.Create(ctx, NewHouseholdInput{
		Name:     "Test House",
		Timezone: "America/Chicago",
		OwnerID:  owner.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if hh.Name != "Test House" {
		t.Errorf("name = %q, want Test House", hh.Name)
	}

	// The seeded task categories and asset types must be there, and there must
	// be exactly the defaults, not duplicates from a retried insert.
	var (
		catCount  int
		typeCount int
		firstType string
	)
	err = db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		cats, err := q.ListTaskCategories(ctx, hh.ID)
		if err != nil {
			return err
		}
		catCount = len(cats)
		types, err := q.ListAssetTypes(ctx, hh.ID)
		if err != nil {
			return err
		}
		typeCount = len(types)
		if len(types) > 0 {
			firstType = types[0].Name
		}
		return nil
	})
	if err != nil {
		t.Fatalf("list seeded rows: %v", err)
	}
	if catCount != len(DefaultTaskCategories) {
		t.Errorf("seeded %d task categories, want %d", catCount, len(DefaultTaskCategories))
	}
	if typeCount != len(DefaultAssetTypes) {
		t.Errorf("seeded %d asset types, want %d", typeCount, len(DefaultAssetTypes))
	}
	// General is what the create form preselects, so it has to come first.
	if firstType != "General" {
		t.Errorf("first asset type = %q, want General", firstType)
	}

	role, err := h.Authorize(ctx, owner.ID, hh.ID)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if role != dbgen.MemberRoleOwner {
		t.Errorf("role = %s, want owner", role)
	}
}

func TestCreateHouseholdRejectsUnknownTimezone(t *testing.T) {
	db := testDB(t)
	owner := makeUser(t, db, uuid.NewString()+"@example.com")

	_, err := NewHouseholds(db).Create(context.Background(), NewHouseholdInput{
		Name:     "Bad Zone",
		Timezone: "Mars/Olympus_Mons",
		OwnerID:  owner.ID,
	})
	if !errors.Is(err, ErrInvalidZone) {
		t.Errorf("err = %v, want ErrInvalidZone", err)
	}
}

func TestNonMemberIsNotAuthorized(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	stranger := makeUser(t, db, uuid.NewString()+"@example.com")

	hh, err := h.Create(ctx, NewHouseholdInput{
		Name: "Private", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := h.Authorize(ctx, stranger.ID, hh.ID); !errors.Is(err, ErrNotMember) {
		t.Errorf("err = %v, want ErrNotMember", err)
	}
}

func TestCannotRemoveLastOwner(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := h.Create(ctx, NewHouseholdInput{
		Name: "Solo", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Removing the only owner would orphan the household: nobody left who can
	// invite, change roles, or delete it.
	if err := h.RemoveMember(ctx, hh.ID, owner.ID, dbgen.MemberRoleOwner, nil); !errors.Is(err, ErrLastOwner) {
		t.Errorf("err = %v, want ErrLastOwner", err)
	}

	// With a second owner it is allowed.
	second := makeUser(t, db, uuid.NewString()+"@example.com")
	err = db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: hh.ID, UserID: second.ID, Role: dbgen.MemberRoleOwner,
		})
		return err
	})
	if err != nil {
		t.Fatalf("add second owner: %v", err)
	}
	if err := h.RemoveMember(ctx, hh.ID, owner.ID, dbgen.MemberRoleOwner, nil); err != nil {
		t.Errorf("RemoveMember with a second owner: %v", err)
	}
}

func TestRoleAtLeast(t *testing.T) {
	for name, tc := range map[string]struct {
		have, need dbgen.MemberRole
		want       bool
	}{
		"owner meets admin":   {dbgen.MemberRoleOwner, dbgen.MemberRoleAdmin, true},
		"admin meets member":  {dbgen.MemberRoleAdmin, dbgen.MemberRoleMember, true},
		"member misses admin": {dbgen.MemberRoleMember, dbgen.MemberRoleAdmin, false},
		"admin misses owner":  {dbgen.MemberRoleAdmin, dbgen.MemberRoleOwner, false},
		"member meets member": {dbgen.MemberRoleMember, dbgen.MemberRoleMember, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := RoleAtLeast(tc.have, tc.need); got != tc.want {
				t.Errorf("RoleAtLeast(%s, %s) = %v, want %v", tc.have, tc.need, got, tc.want)
			}
		})
	}
}

// TestHouseholdsAreInvisibleToEachOther is the tenancy guarantee stated end to
// end: two households created through the real service, neither able to see
// the other's data.
func TestHouseholdsAreInvisibleToEachOther(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	ownerA := makeUser(t, db, uuid.NewString()+"@example.com")
	ownerB := makeUser(t, db, uuid.NewString()+"@example.com")

	a, err := h.Create(ctx, NewHouseholdInput{Name: "A", Timezone: "UTC", OwnerID: ownerA.ID})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	b, err := h.Create(ctx, NewHouseholdInput{Name: "B", Timezone: "UTC", OwnerID: ownerB.ID})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}

	// Scoped to A, B's household row must not be readable even by id.
	err = db.InHousehold(ctx, []string{a.ID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).GetHousehold(ctx, b.ID)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("reading household B while scoped to A returned %v, want no rows", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scoped read: %v", err)
	}
}

func TestDeleteHouseholdRequiresExactName(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := h.Create(ctx, NewHouseholdInput{
		Name: "Maple Street", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := h.Delete(ctx, hh.ID, "", nil); !errors.Is(
		err, ErrHouseholdDeleteNeedsConfirmation,
	) {
		t.Errorf("no name: err = %v, want ErrHouseholdDeleteNeedsConfirmation", err)
	}
	if _, err := h.Delete(ctx, hh.ID, "maple street", nil); !errors.Is(
		err, ErrHouseholdDeleteNeedsConfirmation,
	) {
		t.Errorf("wrong case: err = %v, want ErrHouseholdDeleteNeedsConfirmation", err)
	}

	// Still there after both refusals.
	if _, err := h.Get(ctx, hh.ID); err != nil {
		t.Fatalf("household gone after a refused delete: %v", err)
	}

	if _, err := h.Delete(ctx, hh.ID, "Maple Street", nil); err != nil {
		t.Fatalf("Delete with the exact name: %v", err)
	}
	if _, err := h.Get(ctx, hh.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: err = %v, want ErrNotFound", err)
	}

	// The membership went with it, so the owner no longer sees it anywhere.
	memberships, err := h.MembershipsFor(ctx, owner.ID)
	if err != nil {
		t.Fatalf("MembershipsFor: %v", err)
	}
	for _, m := range memberships {
		if m.HouseholdID == hh.ID {
			t.Errorf("membership survived the household delete")
		}
	}
}

func TestDeleteHouseholdRefusedWhileOthersAreMembers(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	other := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := h.Create(ctx, NewHouseholdInput{
		Name: "Shared", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: hh.ID, UserID: other.ID, Role: dbgen.MemberRoleMember,
		})
		return err
	}); err != nil {
		t.Fatalf("AddMember: %v", err)
	}

	// The right name is not enough while somebody else would lose their data.
	impact, err := h.Delete(ctx, hh.ID, "Shared", nil)
	if !errors.Is(err, ErrHouseholdNotEmpty) {
		t.Fatalf("err = %v, want ErrHouseholdNotEmpty", err)
	}
	if impact.Members != 2 {
		t.Errorf("impact.Members = %d, want 2", impact.Members)
	}
	if _, err := h.Get(ctx, hh.ID); err != nil {
		t.Fatalf("household gone after a refused delete: %v", err)
	}

	// Once it is the owner's alone, the same call goes through.
	if err := h.RemoveMember(ctx, hh.ID, other.ID, dbgen.MemberRoleOwner, nil); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if _, err := h.Delete(ctx, hh.ID, "Shared", nil); err != nil {
		t.Fatalf("Delete after the others left: %v", err)
	}
}

func TestDeleteHouseholdLeavesOtherHouseholdsAlone(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	h := NewHouseholds(db)

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	doomed, err := h.Create(ctx, NewHouseholdInput{
		Name: "Doomed", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create doomed: %v", err)
	}
	keeper, err := h.Create(ctx, NewHouseholdInput{
		Name: "Keeper", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("Create keeper: %v", err)
	}

	if _, err := h.Delete(ctx, doomed.ID, "Doomed", nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	got, err := h.Get(ctx, keeper.ID)
	if err != nil {
		t.Fatalf("the other household went with it: %v", err)
	}
	if got.Name != "Keeper" {
		t.Errorf("name = %q, want Keeper", got.Name)
	}

	// Its seeded rows are still there: the cascade stayed inside one tenant.
	var categories int64
	if err := db.InHousehold(ctx, []string{keeper.ID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListTaskCategories(ctx, keeper.ID)
		categories = int64(len(rows))
		return err
	}); err != nil {
		t.Fatalf("ListTaskCategories: %v", err)
	}
	if categories != int64(len(DefaultTaskCategories)) {
		t.Errorf("categories = %d, want %d", categories, len(DefaultTaskCategories))
	}
}

// Membership is one row, and it is not the only thing a member holds. A feed
// URL they made, a feed scoped to them, a chore assigned to them, and every
// completion link they have seen all outlive that row unless the removal takes
// them too.
func TestRemovingAMemberTakesWhatTheyHeld(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleMember)
	feeds := NewFeeds(f.db, NewLinks(f.db, f.tasks, f.clock, make([]byte, 32)), f.clock, "https://upkeepd.test")

	feed := func(name string, scope dbgen.FeedScope, about *uuid.UUID, by uuid.UUID) uuid.UUID {
		t.Helper()
		created, _, err := feeds.Create(ctx, NewFeedInput{
			HouseholdID: f.household, Name: name, Scope: scope, UserID: about,
			Visibility: dbgen.FeedVisibilityPrivate, CreatedBy: by,
		})
		if err != nil {
			t.Fatalf("create feed %s: %v", name, err)
		}
		return created.ID
	}
	feed("made by the member", dbgen.FeedScopeHousehold, nil, member)
	feed("about the member", dbgen.FeedScopeUser, &member, f.user)
	kept := feed("the owner's", dbgen.FeedScopeHousehold, nil, f.user)

	schedule := ScheduleInput{
		Kind: domain.KindOneTime, Timezone: "UTC", AllDay: true,
		DueOn: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
	}
	theirs, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, Title: "Theirs", AssignedTo: &member, Schedule: schedule,
	})
	if err != nil {
		t.Fatalf("create assigned task: %v", err)
	}
	owners, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, Title: "The owner's", AssignedTo: &f.user, Schedule: schedule,
	})
	if err != nil {
		t.Fatalf("create the owner's task: %v", err)
	}

	if err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner, nil); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	left, err := feeds.List(ctx, f.household)
	if err != nil {
		t.Fatalf("list feeds: %v", err)
	}
	if len(left) != 1 || left[0].ID != kept {
		t.Errorf("feeds left = %d, want only the owner's", len(left))
	}

	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		for id, want := range map[uuid.UUID]*uuid.UUID{theirs.ID: nil, owners.ID: &f.user} {
			task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: f.household, ID: id})
			if err != nil {
				return err
			}
			if (task.AssignedTo == nil) != (want == nil) {
				t.Errorf("task %q assigned_to = %v, want %v", task.Title, task.AssignedTo, want)
			}
		}
		household, err := q.GetHousehold(ctx, f.household)
		if err != nil {
			return err
		}
		if household.LinkEpoch != 1 {
			t.Errorf("link epoch = %d after a removal, want 1", household.LinkEpoch)
		}
		return nil
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
}

func TestTaskAssigneeMustBeAMember(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	stranger := makeUser(t, f.db, uuid.NewString()+"@example.com")

	_, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, Title: "Not theirs", AssignedTo: &stranger.ID,
		Schedule: ScheduleInput{
			Kind: domain.KindOneTime, Timezone: "UTC", AllDay: true,
			DueOn: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
		},
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("create assigned to a stranger = %v, want ErrInvalidInput", err)
	}
}
