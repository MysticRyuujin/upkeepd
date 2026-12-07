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

func (f *fixture) seedMeter(t *testing.T) (assetID, meterID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		types, err := q.ListAssetTypes(ctx, f.household)
		if err != nil {
			return err
		}
		asset, err := q.CreateAsset(ctx, dbgen.CreateAssetParams{
			HouseholdID: f.household, Name: "Truck", AssetTypeID: types[0].ID,
			Attributes: []byte("{}"),
		})
		if err != nil {
			return err
		}
		assetID = asset.ID
		m, err := q.CreateMeter(ctx, dbgen.CreateMeterParams{
			HouseholdID: f.household, AssetID: asset.ID,
			Name: "Odometer", Unit: "km", Cumulative: true,
		})
		meterID = m.ID
		return err
	})
	if err != nil {
		t.Fatalf("seed asset and meter: %v", err)
	}
	return assetID, meterID
}

func (f *fixture) addReading(t *testing.T, meterID uuid.UUID, value float64, observed time.Time) {
	t.Helper()
	ctx := context.Background()
	err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := f.tasks.AddReading(ctx, dbgen.New(tx), f.household, ReadingInput{
			MeterID: meterID, Value: value, ObservedAt: observed, Source: dbgen.CompletionSourceWeb,
		})
		return err
	})
	if err != nil {
		t.Fatalf("AddReading(%v): %v", value, err)
	}
}

func (f *fixture) meterTask(
	t *testing.T, assetID, meterID uuid.UUID, threshold float64, limitDays int,
) dbgen.Task {
	t.Helper()
	task, err := f.tasks.Create(context.Background(), NewTaskInput{
		HouseholdID: f.household,
		AssetID:     &assetID,
		Title:       "Service",
		Schedule: ScheduleInput{
			Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
			MeterConditions:   []MeterConditionInput{{MeterID: meterID, Threshold: threshold}},
			MeterIntervalDays: limitDays,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return task
}

// dueNow counts the live occurrences that are due. With three readings a
// task that is not due can still have a forecast occurrence.
func (f *fixture) dueNow(t *testing.T, taskID uuid.UUID) int {
	t.Helper()
	n := 0
	for _, o := range f.unresolved(t, taskID) {
		if !o.DueAt.Time.After(f.clock.Now()) {
			n++
		}
	}
	return n
}

// With too few readings for a forecast and no time limit, the reading that
// crosses the threshold is the only event that can make the task due.
func TestReadingPastTheThresholdMakesTheTaskDue(t *testing.T) {
	f := newFixture(t)
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 100, f.clock.Now().Add(-24*time.Hour))

	task := f.meterTask(t, assetID, meterID, 500, 0)
	if open := f.unresolved(t, task.ID); len(open) != 0 {
		t.Fatalf("want no occurrence before the threshold, got %d", len(open))
	}

	f.addReading(t, meterID, 700, f.clock.Now())
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence once the threshold is crossed, got %d", len(open))
	}
	if !open[0].DueAt.Time.Equal(f.clock.Now()) {
		t.Errorf("due %s, want now, %s", open[0].DueAt.Time, f.clock.Now())
	}

	// "Due now" is a new instant at each reading. It must not replace an
	// occurrence that is already due.
	f.clock.Advance(48 * time.Hour)
	f.addReading(t, meterID, 800, f.clock.Now())
	again := f.unresolved(t, task.ID)
	if len(again) != 1 || again[0].ID != open[0].ID {
		t.Errorf("a reading on a task that is already due left %d occurrences, want the same one", len(again))
	}
}

func TestReadingThatLeavesTheForecastKeepsASnooze(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 100, f.clock.Now())

	task := f.meterTask(t, assetID, meterID, 5000, 180)
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence from the time limit, got %d", len(open))
	}
	if _, err := f.tasks.Snooze(ctx, f.household, open[0].ID, f.clock.Now().Add(72*time.Hour)); err != nil {
		t.Fatalf("Snooze: %v", err)
	}

	// The time limit counts from when the schedule was made, not from today.
	f.clock.Advance(5 * 24 * time.Hour)
	f.addReading(t, meterID, 150, f.clock.Now())

	after := f.unresolved(t, task.ID)
	if len(after) != 1 {
		t.Fatalf("want 1 occurrence after the reading, got %d", len(after))
	}
	if after[0].ID != open[0].ID {
		t.Error("the occurrence was replaced though its date did not move")
	}
	if after[0].State != dbgen.OccurrenceStateSnoozed {
		t.Errorf("state = %s, want it still snoozed", after[0].State)
	}
	if !after[0].DueAt.Time.Equal(open[0].DueAt.Time) {
		t.Errorf("due moved from %s to %s", open[0].DueAt.Time, after[0].DueAt.Time)
	}
}

func TestReadingThatMovesTheForecastLeavesOneLiveOccurrence(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	now := f.clock.Now()
	f.addReading(t, meterID, 1000, now.Add(-20*24*time.Hour))

	task := f.meterTask(t, assetID, meterID, 5000, 180)
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence from the time limit, got %d", len(open))
	}
	// Snoozed, so retiring it also has to clear the snooze the row carries.
	if _, err := f.tasks.Snooze(ctx, f.household, open[0].ID, now.Add(72*time.Hour)); err != nil {
		t.Fatalf("Snooze: %v", err)
	}

	// 100 km a day, 3000 km short of the threshold: thirty days, not 180.
	f.addReading(t, meterID, 2000, now.Add(-10*24*time.Hour))
	f.addReading(t, meterID, 3000, now)

	live := f.unresolved(t, task.ID)
	if len(live) != 1 {
		t.Fatalf("want exactly 1 live occurrence after the forecast moved, got %d", len(live))
	}
	if live[0].ID == open[0].ID {
		t.Fatal("the occurrence did not move with the forecast")
	}
	want := now.AddDate(0, 0, 30).Format(time.DateOnly)
	if got := live[0].DueAt.Time.UTC().Format(time.DateOnly); got != want {
		t.Errorf("due %s, want the forecast %s", got, want)
	}

	var old dbgen.TaskOccurrence
	for _, o := range f.occurrences(t, task.ID) {
		if o.ID == open[0].ID {
			old = o
		}
	}
	if old.State != dbgen.OccurrenceStateSuperseded {
		t.Errorf("old occurrence state = %s, want superseded", old.State)
	}
	var tombstones int
	err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM occurrence_tombstones WHERE occurrence_id = $1`, old.ID,
		).Scan(&tombstones)
	})
	if err != nil {
		t.Fatalf("count tombstones: %v", err)
	}
	if tombstones != 1 {
		t.Errorf("old occurrence has %d tombstones, want 1", tombstones)
	}
}

// No meter reading is recorded at the value entered with the completion, so
// the baseline can only come from the completion itself.
func TestCompletionMeterValueSetsTheBaseline(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 4000, f.clock.Now())

	task := f.meterTask(t, assetID, meterID, 1000, 0)
	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 5000, f.clock.Now())
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want the task due, got %d occurrences", len(open))
	}

	serviced := 5200.0
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: open[0].ID,
		Source: dbgen.CompletionSourceWeb, MeterValue: &serviced,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// 900 past the service, though 1100 past the last recorded reading.
	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 6100, f.clock.Now())
	if f.dueNow(t, task.ID) != 0 {
		t.Fatalf("due %d km after a service at %v, before the 1000 km threshold", 900, serviced)
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 6200, f.clock.Now())
	if due := f.dueNow(t, task.ID); due != 1 {
		t.Errorf("want the task due 1000 km after the service, got %d due occurrences", due)
	}
}

// The value entered with a completion names no meter. A task later moved to
// another meter must measure from that meter's own reading.
func TestCompletionMeterValueIsNotABaselineForAnotherMeter(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, odometer := f.seedMeter(t)
	var hours uuid.UUID
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		m, err := dbgen.New(tx).CreateMeter(ctx, dbgen.CreateMeterParams{
			HouseholdID: f.household, AssetID: assetID,
			Name: "Engine hours", Unit: "h", Cumulative: true,
		})
		hours = m.ID
		return err
	}); err != nil {
		t.Fatalf("create second meter: %v", err)
	}
	f.addReading(t, odometer, 9000, f.clock.Now())
	f.addReading(t, hours, 500, f.clock.Now())

	task := f.meterTask(t, assetID, odometer, 1000, 0)
	f.clock.Advance(time.Hour)
	f.addReading(t, odometer, 10000, f.clock.Now())
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want the task due, got %d occurrences", len(open))
	}
	f.clock.Advance(time.Hour)
	serviced := 10000.0
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: open[0].ID,
		Source: dbgen.CompletionSourceWeb, MeterValue: &serviced,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	if err := f.tasks.Reschedule(ctx, f.household, task.ID, ScheduleInput{
		Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
		MeterConditions: []MeterConditionInput{{MeterID: hours, Threshold: 1000}},
	}); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("due at 500 h with nothing used since the service, got %d occurrences", len(live))
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, hours, 1600, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Errorf("want the task due 1100 h after the service, got %d occurrences", len(live))
	}
}

// A task made on a meter that already reads more than the threshold is not
// due. The threshold counts from the reading when the task was made.
func TestNewMeterTaskMeasuresFromTheCurrentReading(t *testing.T) {
	f := newFixture(t)
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 50000, f.clock.Now())

	task := f.meterTask(t, assetID, meterID, 5000, 0)
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("a new task on a meter at 50000 has %d occurrences, want none", len(live))
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 54000, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("due 4000 km after the task was made, before the 5000 km threshold")
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 55000, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Errorf("want the task due 5000 km after it was made, got %d occurrences", len(live))
	}
}

// A task made before its meter has a reading counts from the first reading.
func TestFirstReadingIsTheBaselineOfATaskMadeBeforeIt(t *testing.T) {
	f := newFixture(t)
	assetID, meterID := f.seedMeter(t)
	task := f.meterTask(t, assetID, meterID, 5000, 0)

	f.addReading(t, meterID, 50000, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("the first reading made the task due, got %d occurrences", len(live))
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 55000, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Errorf("want the task due 5000 km after the first reading, got %d occurrences", len(live))
	}
}

func (f *fixture) setBaseline(t *testing.T, taskID uuid.UUID, baseline *float64) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE meter_conditions c SET baseline = $2
			FROM tasks t
			WHERE t.id = $1 AND c.schedule_revision_id = t.current_revision_id`, taskID, baseline)
		return err
	}); err != nil {
		t.Fatalf("set the baseline: %v", err)
	}
}

// A task from before baselines were stored has none. It keeps the count from
// zero until a completion, a skip, or a schedule edit.
func TestMeterTaskWithNoStoredBaselineCountsFromZero(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 50000, f.clock.Now())
	task := f.meterTask(t, assetID, meterID, 5000, 0)
	f.setBaseline(t, task.ID, nil)

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 50100, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Fatalf("a task with no stored baseline has %d occurrences, want it due as before", len(live))
	}

	if err := f.tasks.Reschedule(ctx, f.household, task.ID, ScheduleInput{
		Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
		MeterConditions: []MeterConditionInput{{MeterID: meterID, Threshold: 5000}},
	}); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Errorf("a schedule edit left %d occurrences, want the count to start at the reading", len(live))
	}
}

// A schedule edit does not start the cycle again.
func TestScheduleEditKeepsTheMeterBaseline(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 1000, f.clock.Now())
	task := f.meterTask(t, assetID, meterID, 5000, 0)

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 4000, f.clock.Now())
	if err := f.tasks.Reschedule(ctx, f.household, task.ID, ScheduleInput{
		Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
		MeterConditions: []MeterConditionInput{{MeterID: meterID, Threshold: 4500}},
	}); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 5500, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Errorf("want the task due 4500 km after it was made, got %d occurrences", len(live))
	}
}

// A skip records no completion. The count starts again at the reading at the
// skip, or the task is due again at once.
func TestSkipMovesTheMeterBaseline(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 1000, f.clock.Now())
	task := f.meterTask(t, assetID, meterID, 500, 0)

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 1600, f.clock.Now())
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want the task due, got %d occurrences", len(open))
	}
	if _, err := f.tasks.Skip(ctx, f.household, open[0].ID, ""); err != nil {
		t.Fatalf("Skip: %v", err)
	}
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("the task is due again at once after the skip, with %d occurrences", len(live))
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 2000, f.clock.Now())
	if f.dueNow(t, task.ID) != 0 {
		t.Fatalf("due 400 km after the skip, before the 500 km threshold")
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 2100, f.clock.Now())
	if due := f.dueNow(t, task.ID); due != 1 {
		t.Errorf("want the task due 500 km after the skip, got %d due occurrences", due)
	}
}

// The stored baseline is the start of the first cycle only. After a
// completion the count starts at the completion.
func TestCompletionReplacesTheStoredBaseline(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 1000, f.clock.Now())
	task := f.meterTask(t, assetID, meterID, 500, 0)

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 1600, f.clock.Now())
	serviced := 1900.0
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: f.unresolved(t, task.ID)[0].ID,
		Source: dbgen.CompletionSourceWeb, MeterValue: &serviced,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 2300, f.clock.Now())
	if f.dueNow(t, task.ID) != 0 {
		t.Fatalf("due 400 km after the service at %v, so the old baseline was kept", serviced)
	}
}

func (f *fixture) moveOccurrence(t *testing.T, occ dbgen.TaskOccurrence, to time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).RescheduleOccurrence(ctx, dbgen.RescheduleOccurrenceParams{
			HouseholdID: f.household, ID: occ.ID,
			DueAt:       pgtype.Timestamptz{Time: to, Valid: true},
			DueLocal:    localStamp(to, occ.DueTimezone),
			WindowEndAt: occ.WindowEndAt,
		})
		return err
	}); err != nil {
		t.Fatalf("move the occurrence: %v", err)
	}
}

// The user moved the occurrence in a calendar. A reading that changes the
// forecast leaves it there. A reading that reaches the threshold does not.
func TestReadingKeepsAMovedMeterOccurrenceUntilDueNow(t *testing.T) {
	f := newFixture(t)
	assetID, meterID := f.seedMeter(t)
	now := f.clock.Now()
	f.addReading(t, meterID, 1000, now.Add(-20*24*time.Hour))

	task := f.meterTask(t, assetID, meterID, 5000, 180)
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence from the time limit, got %d", len(open))
	}
	chosen := now.Add(45 * 24 * time.Hour)
	f.moveOccurrence(t, open[0], chosen)

	// The forecast moves to thirty days from now.
	f.addReading(t, meterID, 2000, now.Add(-10*24*time.Hour))
	f.addReading(t, meterID, 3000, now)
	live := f.unresolved(t, task.ID)
	if len(live) != 1 || live[0].ID != open[0].ID {
		t.Fatalf("a reading replaced the occurrence the user moved: %d live", len(live))
	}
	if !live[0].DueAt.Time.Equal(chosen) {
		t.Errorf("due %s, want the date the user chose, %s", live[0].DueAt.Time, chosen)
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 6500, f.clock.Now())
	live = f.unresolved(t, task.ID)
	if len(live) != 1 {
		t.Fatalf("want 1 occurrence once the threshold is reached, got %d", len(live))
	}
	if !live[0].DueAt.Time.Equal(f.clock.Now()) {
		t.Errorf("due %s, want now: the threshold is reached", live[0].DueAt.Time)
	}
}

// A due-now forecast on a weekend shifts to Monday at the clock time of the
// reading. A later reading that weekend must keep that occurrence.
func TestShiftedDueNowOccurrenceIsKeptOverTheWeekend(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 100, f.clock.Now())

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, AssetID: &assetID, Title: "Service",
		Schedule: ScheduleInput{
			Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
			Shift:           domain.ShiftNextBusiness,
			MeterConditions: []MeterConditionInput{{MeterID: meterID, Threshold: 500}},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The fixture starts on a Tuesday. Four days on is a Saturday.
	f.clock.Advance(4 * 24 * time.Hour)
	f.addReading(t, meterID, 700, f.clock.Now())
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence once the threshold is crossed, got %d", len(open))
	}
	if day := open[0].DueAt.Time.UTC().Weekday(); day != time.Monday {
		t.Fatalf("due on a %s, want the shift to Monday", day)
	}

	f.clock.Advance(3 * time.Hour)
	f.addReading(t, meterID, 800, f.clock.Now())
	again := f.unresolved(t, task.ID)
	if len(again) != 1 || again[0].ID != open[0].ID {
		t.Errorf("a second reading on the weekend left %d occurrences, want the same one", len(again))
	}
}

func TestFirstReadingIsTheBaselineOfAnArchivedTask(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	task := f.meterTask(t, assetID, meterID, 5000, 0)
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE tasks SET archived_at = now() WHERE id = $1`, task.ID)
		return err
	}); err != nil {
		t.Fatalf("archive: %v", err)
	}

	f.addReading(t, meterID, 50000, f.clock.Now())

	var baseline *float64
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT c.baseline::float8 FROM meter_conditions c
			JOIN tasks t ON c.schedule_revision_id = t.current_revision_id
			WHERE t.id = $1`, task.ID).Scan(&baseline)
	}); err != nil {
		t.Fatalf("read the baseline: %v", err)
	}
	if baseline == nil || *baseline != 50000 {
		t.Errorf("baseline = %v, want 50000", baseline)
	}
}

func TestUsageRateAfterAMeterReset(t *testing.T) {
	day := 24 * time.Hour
	cases := []struct {
		name     string
		readings []float64
		// observed lists each reading's age in days. Equal ages share an
		// observed_at, and the later entry is ordered after the earlier one.
		observed []int
		want     float64
	}{
		{name: "no reset", readings: []float64{100, 200, 300}, observed: []int{3, 2, 1}, want: 100},
		{name: "reset", readings: []float64{1000, 1100, 10, 20, 30}, observed: []int{5, 4, 3, 2, 1}, want: 10},
		{name: "reset at the time of the reading before it", readings: []float64{1000, 1100, 10, 20, 30},
			observed: []int{4, 3, 3, 2, 1}, want: 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			_, meterID := f.seedMeter(t)
			now := f.clock.Now()
			for i, v := range tc.readings {
				err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
					_, err := f.tasks.AddReading(ctx, dbgen.New(tx), f.household, ReadingInput{
						MeterID: meterID, Value: v, ObservedAt: now.Add(-time.Duration(tc.observed[i]) * day),
						Source: dbgen.CompletionSourceWeb, ConfirmReset: true,
					})
					return err
				})
				if err != nil {
					t.Fatalf("AddReading(%v): %v", v, err)
				}
			}

			var states map[string]domain.MeterState
			if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
				var err error
				states, err = MeterStates(ctx, dbgen.New(tx), f.household, []uuid.UUID{meterID}, nil, now)
				return err
			}); err != nil {
				t.Fatalf("MeterStates: %v", err)
			}
			if got := states[meterID.String()].RatePerDay; got != tc.want {
				t.Errorf("rate = %v per day, want %v", got, tc.want)
			}
		})
	}
}
