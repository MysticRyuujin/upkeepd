package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// TestASavepointKeepsTheTransactionUsable is the property import depends on.
//
// Postgres aborts the whole transaction at the first statement error, so
// catching that error and carrying on does not work: every later statement
// fails with "current transaction is aborted", and so does the commit. Import
// collects warnings and continues, and a duplicate category name is enough to
// trigger it, so without the savepoint one bad record loses the whole import
// rather than one row.
func TestASavepointKeepsTheTransactionUsable(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Savepoint House", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}

	// Names the household seed did not already make, so the first insert is
	// the one that succeeds and the second is the one that collides.
	first := "Cat " + uuid.NewString()
	second := "Cat " + uuid.NewString()

	create := func(q *dbgen.Queries, name string) error {
		_, err := q.CreateTaskCategory(ctx, dbgen.CreateTaskCategoryParams{
			HouseholdID: hh.ID, Name: name,
		})
		return err
	}

	err = db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		if err := attempt(ctx, tx, func(q *dbgen.Queries) error { return create(q, first) }); err != nil {
			return err
		}

		// The same name again. A unique violation, which is exactly what an
		// export carrying a name the seed already made produces.
		if err := attempt(ctx, tx, func(q *dbgen.Queries) error { return create(q, first) }); err == nil {
			t.Error("a duplicate category name was accepted")
		}

		// The transaction has to still work, or the warning was pointless.
		if err := attempt(ctx, tx, func(q *dbgen.Queries) error { return create(q, second) }); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the transaction did not survive a failed step: %v", err)
	}

	// And the commit stood: both good rows are there.
	var names []string
	if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT name FROM task_categories WHERE household_id = $1 AND name IN ($2, $3)
			 ORDER BY name`, hh.ID, first, second)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			names = append(names, n)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(names) != 2 {
		t.Errorf("categories after the import = %v, want both of the good ones", names)
	}
}

// Without a savepoint the same sequence takes the whole transaction down. This
// is the behaviour the helper exists to avoid, pinned so the reason it exists
// stays visible.
func TestWithoutASavepointOneBadRowLosesEverything(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "No Savepoint House", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}

	err = db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		mk := func(name string) error {
			_, err := q.CreateTaskCategory(ctx, dbgen.CreateTaskCategoryParams{
				HouseholdID: hh.ID, Name: name,
			})
			return err
		}
		name := "Cat " + uuid.NewString()
		if err := mk(name); err != nil {
			return err
		}
		// Swallowed, the way a warning-collecting loop would.
		_ = mk(name)
		// This is the statement that pays for it.
		return mk("Cat " + uuid.NewString())
	})
	if err == nil {
		t.Fatal("the transaction survived an unguarded failure, so the savepoint would be pointless")
	}
	if !errors.Is(err, pgx.ErrTxClosed) && err.Error() == "" {
		t.Fatalf("unexpected error shape: %v", err)
	}
}
