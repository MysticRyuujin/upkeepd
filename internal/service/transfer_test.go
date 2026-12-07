package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func numeric(t *testing.T, v float64) pgtype.Numeric {
	t.Helper()
	var n pgtype.Numeric
	if err := n.Scan(formatNumeric(v)); err != nil {
		t.Fatalf("numeric %v: %v", v, err)
	}
	return n
}

func TestExportRoundTripKeepsCorrectionsResetsAndArchive(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	now := f.clock.Now()
	day := 24 * time.Hour

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		AssetID:     &assetID,
		Title:       "Wash the truck",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 9 * time.Hour,
			RRule: "FREQ=WEEKLY;BYDAY=SA",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	err = f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		add := func(value float64, observed time.Time, supersedes *uuid.UUID, resetFrom pgtype.Numeric) (uuid.UUID, error) {
			row, err := q.AddMeterReading(ctx, dbgen.AddMeterReadingParams{
				HouseholdID: f.household, MeterID: meterID, Value: numeric(t, value),
				ObservedAt: pgtype.Timestamptz{Time: observed, Valid: true},
				Source:     dbgen.CompletionSourceWeb, SupersedesID: supersedes, ResetFrom: resetFrom,
			})
			return row.ID, err
		}
		if _, err := add(1000, now.Add(-10*day), nil, pgtype.Numeric{}); err != nil {
			return err
		}
		typo, err := add(9000, now.Add(-5*day), nil, pgtype.Numeric{})
		if err != nil {
			return err
		}
		// Observed before the reading it replaces, so the export lists the
		// correction first.
		if _, err := add(1500, now.Add(-6*day), &typo, pgtype.Numeric{}); err != nil {
			return err
		}
		if _, err := add(50, now.Add(-day), nil, numeric(t, 1500)); err != nil {
			return err
		}

		current, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: f.household, ID: task.ID})
		if err != nil {
			return err
		}
		archived, err := q.UpdateTask(ctx, dbgen.UpdateTaskParams{
			HouseholdID: f.household, ID: task.ID, AssetID: current.AssetID, Title: current.Title,
			ArchivedAt: pgtype.Timestamptz{Time: now, Valid: true},
		})
		if err != nil {
			return err
		}
		return f.tasks.ApplyArchive(ctx, q, f.household, archived, false)
	})
	if err != nil {
		t.Fatalf("seed readings and archive: %v", err)
	}

	transfer := NewTransfer(f.db, f.tasks, nil, f.clock, "")
	doc, err := transfer.Export(ctx, f.household)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}

	check := func(t *testing.T, doc Export, wantLinks bool) {
		t.Helper()
		result, err := transfer.Import(ctx, f.user, doc)
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		if len(result.Warnings) > 0 {
			t.Errorf("import warnings: %v", result.Warnings)
		}
		if result.Readings != 4 {
			t.Errorf("imported %d readings, want 4", result.Readings)
		}

		err = f.db.InHousehold(ctx, result.HouseholdID, func(tx pgx.Tx) error {
			q := dbgen.New(tx)
			meters, err := q.ListMeters(ctx, result.HouseholdID)
			if err != nil {
				return err
			}
			if len(meters) != 1 {
				t.Fatalf("imported %d meters, want 1", len(meters))
			}
			readings, err := q.ListAllMeterReadings(ctx, dbgen.ListAllMeterReadingsParams{
				HouseholdID: result.HouseholdID, MeterID: meters[0].ID,
			})
			if err != nil {
				return err
			}
			byValue := map[float64]dbgen.MeterReading{}
			for _, r := range readings {
				byValue[NumericFloat(r.Value)] = r
			}
			if wantLinks {
				correction, typo := byValue[1500], byValue[9000]
				if correction.SupersedesID == nil || *correction.SupersedesID != typo.ID {
					t.Errorf("the correction supersedes %v, want the reading it replaced, %s",
						correction.SupersedesID, typo.ID)
				}
				if reset := byValue[50]; !reset.ResetFrom.Valid || NumericFloat(reset.ResetFrom) != 1500 {
					t.Errorf("reset_from = %v, want 1500", reset.ResetFrom)
				}
			}

			tasks, err := q.ListTasks(ctx, dbgen.ListTasksParams{
				HouseholdID: result.HouseholdID, IncludeArchived: true,
			})
			if err != nil {
				return err
			}
			if len(tasks) != 1 || !tasks[0].ArchivedAt.Valid {
				t.Fatalf("want 1 archived task, got %+v", tasks)
			}
			live, err := q.CountOpenOccurrences(ctx, dbgen.CountOpenOccurrencesParams{
				HouseholdID: result.HouseholdID, TaskID: tasks[0].ID,
			})
			if err != nil {
				return err
			}
			if live != 0 {
				t.Errorf("the archived task came back with %d live occurrences", live)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("read the imported household: %v", err)
		}
	}

	t.Run("current file", func(t *testing.T) { check(t, doc, true) })

	t.Run("file from before the reading references", func(t *testing.T) {
		for i := range doc.Meters {
			for j := range doc.Meters[i].Readings {
				r := &doc.Meters[i].Readings[j]
				r.Ref, r.SupersedesRef, r.ResetFrom = "", nil, nil
			}
		}
		check(t, doc, false)
	})
}

// An imported task is made before its history arrives, so it first counts
// from the latest reading. With the history in place it counts from the last
// completion, as it did on the source.
func TestImportedMeterTaskCountsFromItsLastCompletion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assetID, meterID := f.seedMeter(t)
	f.addReading(t, meterID, 1000, f.clock.Now())
	task := f.meterTask(t, assetID, meterID, 500, 0)

	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 1600, f.clock.Now())
	serviced := 1600.0
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: f.unresolved(t, task.ID)[0].ID,
		Source: dbgen.CompletionSourceWeb, MeterValue: &serviced,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	f.clock.Advance(24 * time.Hour)
	f.addReading(t, meterID, 2200, f.clock.Now())
	if f.dueNow(t, task.ID) != 1 {
		t.Fatal("want the source task due 600 km after its service")
	}

	transfer := NewTransfer(f.db, f.tasks, nil, f.clock, "")
	doc, err := transfer.Export(ctx, f.household)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	result, err := transfer.Import(ctx, f.user, doc)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(result.Warnings) > 0 {
		t.Fatalf("import warnings: %v", result.Warnings)
	}

	imported := &fixture{db: f.db, tasks: f.tasks, clock: f.clock, household: result.HouseholdID, user: f.user}
	var tasks []dbgen.Task
	if err := f.db.InHousehold(ctx, result.HouseholdID, func(tx pgx.Tx) error {
		var err error
		tasks, err = dbgen.New(tx).ListTasks(ctx, dbgen.ListTasksParams{HouseholdID: result.HouseholdID})
		return err
	}); err != nil || len(tasks) != 1 {
		t.Fatalf("imported tasks = %d, %v; want 1", len(tasks), err)
	}
	if due := imported.dueNow(t, tasks[0].ID); due != 1 {
		t.Errorf("the imported task has %d due occurrences, want 1: it counts from the reading at import", due)
	}
}

func meterImportDoc(values ...float64) Export {
	start := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	readings := make([]ExportMeterReading, len(values))
	for i, v := range values {
		readings[i] = ExportMeterReading{Value: v, ObservedAt: start.Add(time.Duration(i) * 24 * time.Hour)}
	}
	return Export{
		Version:    ExportVersion,
		Household:  ExportHousehold{Name: "Imported", Timezone: "UTC"},
		AssetTypes: []ExportAssetType{{Ref: "type", Name: "Vehicle", Fields: []AssetTypeField{}}},
		Assets:     []ExportAsset{{Ref: "truck", Name: "Truck", AssetTypeRef: "type"}},
		Meters: []ExportMeter{{
			Ref: "odo", AssetRef: "truck", Name: "Odometer", Unit: "km", Cumulative: true,
			Readings: readings,
		}},
	}
}

func TestCleanImportEncodesEmptyWarnings(t *testing.T) {
	f := newFixture(t)
	result, err := NewTransfer(f.db, f.tasks, nil, f.clock, "").
		Import(context.Background(), f.user, meterImportDoc(10, 20))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(body), `"warnings":[]`) {
		t.Errorf("a clean import encodes %s, want \"warnings\":[]", body)
	}
}

func TestImportWarnsAboutEachSkippedReading(t *testing.T) {
	f := newFixture(t)
	result, err := NewTransfer(f.db, f.tasks, nil, f.clock, "").
		Import(context.Background(), f.user, meterImportDoc(10, 1e15, 20, 30))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if result.Readings != 3 {
		t.Errorf("imported %d readings, want the 3 valid ones", result.Readings)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], `meter "Odometer": reading 2 skipped`) {
		t.Errorf("warnings = %q, want one that names reading 2 of the odometer", result.Warnings)
	}
}
