package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// driftedTask is a weekly task whose occurrences are all an hour late for
// their wall-clock time, as after a change of the zone's rules.
func (f *fixture) driftedTask(t *testing.T) dbgen.Task {
	t.Helper()
	ctx := context.Background()
	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 8 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU", WindowDays: 2,
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE task_occurrences
			SET due_at = due_at + interval '1 hour', window_end_at = window_end_at + interval '1 hour'
			WHERE task_id = $1`, task.ID)
		return err
	}); err != nil {
		t.Fatalf("shift the occurrences: %v", err)
	}
	return task
}

func (f *fixture) setTzdbVersion(t *testing.T, taskID uuid.UUID, version string) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE schedule_revisions SET tzdb_version = $2 WHERE task_id = $1`, taskID, version)
		return err
	}); err != nil {
		t.Fatalf("set the tzdb version: %v", err)
	}
}

func (f *fixture) tzdbVersionOf(t *testing.T, taskID uuid.UUID) string {
	t.Helper()
	ctx := context.Background()
	var version string
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT tzdb_version FROM schedule_revisions WHERE task_id = $1`, taskID).Scan(&version)
	}); err != nil {
		t.Fatalf("read the tzdb version: %v", err)
	}
	return version
}

func driftedCount(occs []dbgen.TaskOccurrence) int {
	n := 0
	for _, o := range occs {
		if !localStamp(o.DueAt.Time, o.DueTimezone).Time.Equal(o.DueLocal.Time) {
			n++
		}
	}
	return n
}

func TestZoneDriftMovesFutureOccurrencesBackToTheirWallClock(t *testing.T) {
	f := newFixture(t)
	other := newFixture(t)
	ctx := context.Background()

	stale := f.driftedTask(t)
	f.setTzdbVersion(t, stale.ID, "1999a")
	current := f.driftedTask(t)
	elsewhere := other.driftedTask(t)
	other.setTzdbVersion(t, elsewhere.ID, "1999a")

	// The first occurrence is now in the past. It was due when it was due.
	f.clock.Advance(48 * time.Hour)
	before := f.occurrences(t, stale.ID)

	if err := f.tasks.CorrectZoneDrift(ctx, discardLog(), f.household); err != nil {
		t.Fatalf("CorrectZoneDrift: %v", err)
	}

	after := f.occurrences(t, stale.ID)
	for i, o := range after {
		was := before[i]
		if !o.DueAt.Time.After(f.clock.Now()) {
			if !o.DueAt.Time.Equal(was.DueAt.Time) {
				t.Errorf("a past occurrence moved from %s to %s", was.DueAt.Time, o.DueAt.Time)
			}
			continue
		}
		if want := was.DueAt.Time.Add(-time.Hour); !o.DueAt.Time.Equal(want) {
			t.Errorf("due %s, want %s: 08:00 local", o.DueAt.Time, want)
		}
		if want := was.WindowEndAt.Time.Add(-time.Hour); !o.WindowEndAt.Time.Equal(want) {
			t.Errorf("window ends %s, want %s", o.WindowEndAt.Time, want)
		}
		if !o.DueLocal.Time.Equal(was.DueLocal.Time) {
			t.Errorf("due_local changed from %s to %s", was.DueLocal.Time, o.DueLocal.Time)
		}
	}
	if n := driftedCount(after); n != 1 {
		t.Errorf("%d occurrences disagree with their wall clock, want only the past one", n)
	}
	if got := f.tzdbVersionOf(t, stale.ID); got != tzdbVersion() {
		t.Errorf("tzdb_version = %q, want the running release %q", got, tzdbVersion())
	}

	// A revision on the running release is not scanned.
	if occs := f.occurrences(t, current.ID); driftedCount(occs) != len(occs) {
		t.Errorf("a revision on the running release was corrected")
	}
	// Another household is not touched.
	if occs := other.occurrences(t, elsewhere.ID); driftedCount(occs) != len(occs) {
		t.Errorf("another household was corrected")
	}
	if got := other.tzdbVersionOf(t, elsewhere.ID); got != "1999a" {
		t.Errorf("tzdb_version of another household = %q, want it unchanged", got)
	}

	if err := f.tasks.CorrectZoneDrift(ctx, discardLog(), f.household); err != nil {
		t.Fatalf("second CorrectZoneDrift: %v", err)
	}
	for i, o := range f.occurrences(t, stale.ID) {
		if !o.UpdatedAt.Time.Equal(after[i].UpdatedAt.Time) || !o.DueAt.Time.Equal(after[i].DueAt.Time) {
			t.Errorf("a second run changed occurrence %s", o.ID)
		}
	}
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

func liveOn(occs []dbgen.TaskOccurrence, local time.Time) int {
	n := 0
	for _, o := range occs {
		if o.DueLocal.Time.Equal(local) && !domain.OccurrenceState(o.State).IsResolved() {
			n++
		}
	}
	return n
}

// A projection under the new rules can fill a date before the correction
// runs. The occurrence from the old rules is then the extra one.
func TestZoneDriftRetiresAnOccurrenceWhoseDateIsAlreadyFilled(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	task := f.driftedTask(t)
	f.setTzdbVersion(t, task.ID, "1999a")
	old := f.occurrences(t, task.ID)[1]
	f.exec(t, `
		INSERT INTO task_occurrences (household_id, task_id, schedule_revision_id,
			due_at, due_local, due_timezone, all_day, window_end_at, state)
		SELECT household_id, task_id, schedule_revision_id,
			due_at - interval '1 hour', due_local, due_timezone, all_day,
			window_end_at - interval '1 hour', 'planned'
		FROM task_occurrences WHERE id = $1`, old.ID)

	if err := f.tasks.CorrectZoneDrift(ctx, discardLog(), f.household); err != nil {
		t.Fatalf("CorrectZoneDrift: %v", err)
	}

	occs := f.occurrences(t, task.ID)
	if n := liveOn(occs, old.DueLocal.Time); n != 1 {
		t.Errorf("%d live occurrences on %s, want 1", n, old.DueLocal.Time)
	}
	if got := f.occurrence(t, task.ID, old.ID); got.State != dbgen.OccurrenceStateSuperseded {
		t.Errorf("the occurrence from the old rules is %s, want superseded", got.State)
	}
	if n := driftedCount(f.unresolved(t, task.ID)); n != 0 {
		t.Errorf("%d live occurrences still disagree with their wall clock", n)
	}
}

func TestDateClosedUnderOldZoneRulesIsNotProjectedAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	task := f.driftedTask(t)
	early := f.occurrences(t, task.ID)[1]

	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: early.ID, Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := f.tasks.Reproject(ctx, f.household, task.ID); err != nil {
		t.Fatalf("Reproject: %v", err)
	}

	if n := liveOn(f.occurrences(t, task.ID), early.DueLocal.Time); n != 0 {
		t.Errorf("%d live occurrences on the completed date %s, want 0", n, early.DueLocal.Time)
	}
}

func TestZoneCorrectionLeavesAnOccurrenceMovedSinceItWasRead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	task := f.driftedTask(t)
	occ := f.occurrences(t, task.ID)[1]

	var changed int64
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		var err error
		changed, err = dbgen.New(tx).SetOccurrenceInstant(ctx, dbgen.SetOccurrenceInstantParams{
			HouseholdID: f.household,
			ID:          occ.ID,
			DueAt:       pgtype.Timestamptz{Time: occ.DueAt.Time.Add(-time.Hour), Valid: true},
			WindowEndAt: occ.WindowEndAt,
			Was:         pgtype.Timestamptz{Time: occ.DueAt.Time.Add(24 * time.Hour), Valid: true},
		})
		return err
	}); err != nil {
		t.Fatalf("SetOccurrenceInstant: %v", err)
	}
	if changed != 0 {
		t.Errorf("changed %d rows, want 0 for a stale read", changed)
	}
	if got := f.occurrence(t, task.ID, occ.ID); !got.DueAt.Time.Equal(occ.DueAt.Time) {
		t.Errorf("due_at moved to %s on a stale read", got.DueAt.Time)
	}
}
