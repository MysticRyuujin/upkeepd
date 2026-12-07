package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func (f *fixture) seedMeter(t *testing.T) (assetID, meterID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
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
	err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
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

	// 100 km a day, 2000 km short of the threshold: twenty days, not 180.
	f.addReading(t, meterID, 2000, now.Add(-10*24*time.Hour))
	f.addReading(t, meterID, 3000, now)

	live := f.unresolved(t, task.ID)
	if len(live) != 1 {
		t.Fatalf("want exactly 1 live occurrence after the forecast moved, got %d", len(live))
	}
	if live[0].ID == open[0].ID {
		t.Fatal("the occurrence did not move with the forecast")
	}
	want := now.AddDate(0, 0, 20).Format(time.DateOnly)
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
	err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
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
	f.addReading(t, meterID, 5000, f.clock.Now())

	task := f.meterTask(t, assetID, meterID, 1000, 0)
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
	if live := f.unresolved(t, task.ID); len(live) != 0 {
		t.Fatalf("due %d km after a service at %v, before the 1000 km threshold", 900, serviced)
	}

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 6200, f.clock.Now())
	if live := f.unresolved(t, task.ID); len(live) != 1 {
		t.Errorf("want the task due 1000 km after the service, got %d occurrences", len(live))
	}
}

// The value entered with a completion names no meter. A task later moved to
// another meter must measure from that meter's own reading.
func TestCompletionMeterValueIsNotABaselineForAnotherMeter(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, odometer := f.seedMeter(t)
	var hours uuid.UUID
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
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
