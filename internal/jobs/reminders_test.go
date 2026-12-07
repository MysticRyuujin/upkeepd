package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// seedOccurrence creates a household with one task already due, and returns
// the household and occurrence ids.
func seedOccurrence(t *testing.T, db *store.Pool, due time.Time) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()

	householdID := uuid.New()
	var occurrenceID uuid.UUID

	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID: householdID, Name: "Reminders", Timezone: "UTC",
			Locale: "en-US", UnitSystem: "metric",
		}); err != nil {
			return err
		}
		task, err := q.CreateTask(ctx, dbgen.CreateTaskParams{
			HouseholdID: householdID, Title: "Bins out",
		})
		if err != nil {
			return err
		}
		rev, err := q.CreateScheduleRevision(ctx, dbgen.CreateScheduleRevisionParams{
			HouseholdID: householdID, TaskID: task.ID,
			Kind: dbgen.ScheduleKindFixed, Timezone: "UTC", TzdbVersion: "test",
			LocalTime: pgtypeTime(7 * time.Hour),
			Rrule:     strp("FREQ=WEEKLY;BYDAY=TU"),
			// The enum zero value is the empty string, which Postgres rejects.
			// sqlc always sends the field, so the column default never applies.
			Shift: dbgen.DayShiftNone,
		})
		if err != nil {
			return err
		}
		occ, err := q.UpsertOccurrence(ctx, dbgen.UpsertOccurrenceParams{
			HouseholdID: householdID, TaskID: task.ID, ScheduleRevisionID: rev.ID,
			DueAt:       pgtypeTS(due),
			DueLocal:    pgtypeTSNoZone(due),
			DueTimezone: "UTC",
			State:       dbgen.OccurrenceStatePlanned,
		})
		occurrenceID = occ.ID
		return err
	})
	if err != nil {
		t.Fatalf("seed occurrence: %v", err)
	}
	return householdID, occurrenceID
}

func stateOf(t *testing.T, db *store.Pool, householdID, occurrenceID uuid.UUID) dbgen.OccurrenceState {
	t.Helper()
	var state dbgen.OccurrenceState
	err := db.InHousehold(context.Background(), []string{householdID.String()}, func(tx pgx.Tx) error {
		occ, err := dbgen.New(tx).GetOccurrence(context.Background(), dbgen.GetOccurrenceParams{
			HouseholdID: householdID, ID: occurrenceID,
		})
		state = occ.State
		return err
	})
	if err != nil {
		t.Fatalf("read occurrence: %v", err)
	}
	return state
}

// TestTickPromotesDueOccurrences covers the gap that nothing else closed:
// occurrences are created planned, and without a promoter they would stay
// planned forever and never become actionable.
func TestTickPromotesDueOccurrences(t *testing.T) {
	db := store.OpenTestPool(t)
	q := NewQueue(db)
	r := NewReminders(db, q, domain.SystemClock(), discard())

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStatePlanned {
		t.Fatalf("seeded state = %s, want planned", got)
	}
	if err := r.handleTick(context.Background(), Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("state after tick = %s, want open", got)
	}
}

// A schedule stored before a rule was refused still sits in the table. The
// tick must step over it: the household's other tasks are still topped up and
// what is due is still promoted.
func TestTickSurvivesAStoredRuleThatCannotProject(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard())
	r.Projector = service.NewTasks(db, domain.SystemClock())

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	var goodTask uuid.UUID
	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		occ, err := q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{HouseholdID: householdID, ID: occurrenceID})
		if err != nil {
			return err
		}
		goodTask = occ.TaskID
		if err := q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID: householdID, ID: occ.TaskID, CurrentRevisionID: &occ.ScheduleRevisionID,
		}); err != nil {
			return err
		}

		bad, err := q.CreateTask(ctx, dbgen.CreateTaskParams{HouseholdID: householdID, Title: "Too many positions"})
		if err != nil {
			return err
		}
		rev, err := q.CreateScheduleRevision(ctx, dbgen.CreateScheduleRevisionParams{
			HouseholdID: householdID, TaskID: bad.ID,
			Kind: dbgen.ScheduleKindFixed, Timezone: "UTC", TzdbVersion: "test",
			LocalTime: pgtypeTime(7 * time.Hour),
			Rrule:     strp("FREQ=DAILY;BYSETPOS=1,2,3,4,5"),
			Shift:     dbgen.DayShiftNone,
		})
		if err != nil {
			return err
		}
		return q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID: householdID, ID: bad.ID, CurrentRevisionID: &rev.ID,
		})
	})
	if err != nil {
		t.Fatalf("seed tasks: %v", err)
	}

	if err := r.handleTick(ctx, Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}

	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("due occurrence is %s after the tick, want open", got)
	}
	var future int
	err = db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListOccurrencesForTask(ctx, dbgen.ListOccurrencesForTaskParams{
			HouseholdID: householdID, TaskID: goodTask, MaxRows: 500,
		})
		for _, row := range rows {
			if row.DueAt.Time.After(time.Now()) {
				future++
			}
		}
		return err
	})
	if err != nil {
		t.Fatalf("list occurrences: %v", err)
	}
	if future == 0 {
		t.Error("the good task was not topped up")
	}
}

func TestTickLeavesFutureOccurrencesPlanned(t *testing.T) {
	db := store.OpenTestPool(t)
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard())

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(48*time.Hour))

	if err := r.handleTick(context.Background(), Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStatePlanned {
		t.Errorf("a future occurrence became %s, want planned", got)
	}
}

func TestTickWakesExpiredSnoozes(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard())

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).SetOccurrenceState(ctx, dbgen.SetOccurrenceStateParams{
			HouseholdID:  householdID,
			ID:           occurrenceID,
			State:        dbgen.OccurrenceStateSnoozed,
			SnoozedUntil: pgtypeTS(time.Now().Add(-time.Minute)),
		})
		return err
	})
	if err != nil {
		t.Fatalf("snooze: %v", err)
	}

	if err := r.handleTick(ctx, Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	// A lapsed snooze must come back, or the task is silently lost.
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("state after snooze lapsed = %s, want open", got)
	}
}

func TestPruneRuns(t *testing.T) {
	db := store.OpenTestPool(t)
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard())

	if err := r.handlePrune(context.Background(), Job{}); err != nil {
		t.Errorf("handlePrune: %v", err)
	}
}

// TestPruneSweepsExpiredAdminGrants keeps the housekeeping honest.
//
// An expired grant already grants nothing, because the lookup filters on the
// expiry, so this is tidiness rather than a control. It still matters: the
// table is written every time an administrator opens a household, and nothing
// else ever deletes from it.
func TestPruneSweepsExpiredAdminGrants(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	r := NewReminders(db, NewQueue(db), clock, discard())

	householdID, _ := seedOccurrence(t, db, clock.Now())
	userID := pruneUser(t, db)

	grant := func(expires time.Time) {
		t.Helper()
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).UpsertAdminGrant(ctx, dbgen.UpsertAdminGrantParams{
				UserID:      userID,
				HouseholdID: householdID,
				Reason:      "housekeeping test",
				ExpiresAt:   pgtypeTS(expires),
			})
			return err
		}); err != nil {
			t.Fatalf("UpsertAdminGrant: %v", err)
		}
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx,
				`SELECT count(*) FROM admin_household_grants WHERE user_id = $1`, userID).Scan(&n)
		}); err != nil {
			t.Fatalf("count grants: %v", err)
		}
		return n
	}

	// Live: the sweep must leave it alone, or closing a household early would
	// be the only way one ever ended.
	grant(clock.Now().Add(time.Hour))
	if err := r.handlePrune(ctx, Job{}); err != nil {
		t.Fatalf("handlePrune: %v", err)
	}
	if count() != 1 {
		t.Error("the sweep deleted a grant that had not expired")
	}

	// Expired: gone.
	grant(clock.Now().Add(-time.Minute))
	if err := r.handlePrune(ctx, Job{}); err != nil {
		t.Fatalf("handlePrune: %v", err)
	}
	if got := count(); got != 0 {
		t.Errorf("%d expired grants survived the sweep, want 0", got)
	}
}
