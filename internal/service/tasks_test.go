package service

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

type fixture struct {
	db        *store.Pool
	tasks     *Tasks
	clock     *domain.FixedClock
	household uuid.UUID
	user      uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Fixture", Timezone: "America/Chicago", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}

	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	return &fixture{
		db:        db,
		tasks:     NewTasks(db, clock),
		clock:     clock,
		household: hh.ID,
		user:      owner.ID,
	}
}

func (f *fixture) addMember(t *testing.T, role dbgen.MemberRole) uuid.UUID {
	t.Helper()
	user := makeUser(t, f.db, uuid.NewString()+"@example.com")
	err := f.db.InHousehold(context.Background(), []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).AddMember(context.Background(), dbgen.AddMemberParams{
			HouseholdID: f.household, UserID: user.ID, Role: role,
		})
		return err
	})
	if err != nil {
		t.Fatalf("add member: %v", err)
	}
	return user.ID
}

func (f *fixture) occurrences(t *testing.T, taskID uuid.UUID) []dbgen.TaskOccurrence {
	t.Helper()
	var out []dbgen.TaskOccurrence
	err := f.db.InHousehold(context.Background(), []string{f.household.String()}, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListOccurrencesForTask(context.Background(),
			dbgen.ListOccurrencesForTaskParams{
				HouseholdID: f.household, TaskID: taskID, MaxRows: 500,
			})
		return err
	})
	if err != nil {
		t.Fatalf("list occurrences: %v", err)
	}
	return out
}

func (f *fixture) unresolved(t *testing.T, taskID uuid.UUID) []dbgen.TaskOccurrence {
	t.Helper()
	var out []dbgen.TaskOccurrence
	for _, o := range f.occurrences(t, taskID) {
		if !domain.OccurrenceState(o.State).IsResolved() {
			out = append(out, o)
		}
	}
	return out
}

func TestFixedScheduleProjectsAWindow(t *testing.T) {
	f := newFixture(t)

	task, err := f.tasks.Create(context.Background(), NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind:      domain.KindFixed,
			Timezone:  "America/Chicago",
			LocalTime: 7 * time.Hour,
			RRule:     "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	occs := f.occurrences(t, task.ID)
	// A weekly rule over a 180 day window is roughly 26 occurrences.
	if len(occs) < 20 || len(occs) > 30 {
		t.Errorf("projected %d occurrences, want roughly 26 for a weekly rule", len(occs))
	}
	chicago, _ := time.LoadLocation("America/Chicago")
	for _, o := range occs {
		local := o.DueAt.Time.In(chicago)
		if local.Weekday() != time.Tuesday {
			t.Errorf("occurrence on %s, want a Tuesday", local.Weekday())
		}
		if local.Format("15:04") != "07:00" {
			t.Errorf("occurrence at %s, want 07:00 local", local.Format("15:04"))
		}
	}
}

// TestAfterCompletionProjectsOnlyNext is the distinction the whole occurrence
// model rests on: a completion-anchored schedule cannot know its second
// occurrence, because that depends on when the first is actually done.
func TestAfterCompletionProjectsOnlyNext(t *testing.T) {
	f := newFixture(t)

	task, err := f.tasks.Create(context.Background(), NewTaskInput{
		HouseholdID: f.household,
		Title:       "Change the oil",
		Schedule: ScheduleInput{
			Kind:         domain.KindAfterCompletion,
			Timezone:     "America/Chicago",
			LocalTime:    9 * time.Hour,
			IntervalDays: 180,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := len(f.occurrences(t, task.ID)); got != 1 {
		t.Fatalf("projected %d occurrences, want exactly 1 for an after-completion schedule", got)
	}
}

// TestLateCompletionMovesTheSchedule is the behavior an RRULE cannot express.
func TestLateCompletionMovesTheSchedule(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Change the oil",
		Schedule: ScheduleInput{
			Kind:         domain.KindAfterCompletion,
			Timezone:     "UTC",
			LocalTime:    9 * time.Hour,
			IntervalDays: 180,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 open occurrence, got %d", len(open))
	}

	// Done 40 days later than planned. The next one must be 180 days from the
	// actual completion, not from when it was due.
	performed := f.clock.Now().Add(40 * 24 * time.Hour)
	res, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID:  f.household,
		OccurrenceID: open[0].ID,
		PerformedAt:  performed,
		Source:       dbgen.CompletionSourceWeb,
		ActorUserID:  &f.user,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if res.NextDue == nil {
		t.Fatal("completion produced no next occurrence")
	}

	want := performed.AddDate(0, 0, 180).UTC().Format("2006-01-02")
	if got := res.NextDue.UTC().Format("2006-01-02"); got != want {
		t.Errorf("next due %s, want %s (180 days after the actual completion)", got, want)
	}
}

func TestCompletionIsIdempotent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Water the plants",
		Schedule: ScheduleInput{
			Kind: domain.KindOneTime, Timezone: "UTC", LocalTime: 9 * time.Hour,
			DueOn: f.clock.Now().AddDate(0, 0, 3),
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence, got %d", len(open))
	}

	in := CompleteInput{
		HouseholdID:  f.household,
		OccurrenceID: open[0].ID,
		Source:       dbgen.CompletionSourceLink,
	}
	if _, err := f.tasks.Complete(ctx, in); err != nil {
		t.Fatalf("first completion: %v", err)
	}

	// Following the same completion link again must be harmless. Calendar
	// clients and link scanners will do exactly this.
	second, err := f.tasks.Complete(ctx, in)
	if err != nil {
		t.Fatalf("replayed completion: %v", err)
	}
	if !second.AlreadyComplete {
		t.Error("a replayed completion was not reported as already complete")
	}

	var completions int
	err = f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListOccurrencesForTask(ctx, dbgen.ListOccurrencesForTaskParams{
			HouseholdID: f.household, TaskID: task.ID, MaxRows: 100,
		})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.State == dbgen.OccurrenceStateCompleted {
				completions++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if completions != 1 {
		t.Errorf("%d completed occurrences, want 1", completions)
	}
}

// TestRescheduleSupersedesStaleOccurrences protects the completion-link
// contract: a token printed into a calendar event before an edit must stop
// resolving, rather than completing something the user has since changed.
func TestRescheduleSupersedesStaleOccurrences(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 7 * time.Hour,
			RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	before := f.unresolved(t, task.ID)
	if len(before) == 0 {
		t.Fatal("no occurrences projected")
	}
	stale := before[0]

	if err := f.tasks.Reschedule(ctx, f.household, task.ID, ScheduleInput{
		Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 7 * time.Hour,
		RRule: "FREQ=WEEKLY;BYDAY=TH",
	}); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}

	// The old occurrence must now be superseded, and completing it refused.
	var found dbgen.TaskOccurrence
	for _, o := range f.occurrences(t, task.ID) {
		if o.ID == stale.ID {
			found = o
		}
	}
	if found.State != dbgen.OccurrenceStateSuperseded {
		t.Errorf("stale occurrence state = %s, want superseded", found.State)
	}

	_, err = f.tasks.Complete(ctx, CompleteInput{
		HouseholdID:  f.household,
		OccurrenceID: stale.ID,
		Source:       dbgen.CompletionSourceLink,
	})
	var te *domain.TransitionError
	if !errors.As(err, &te) {
		t.Errorf("completing a superseded occurrence returned %v, want a transition error", err)
	}

	// The new schedule must have produced Thursday occurrences.
	for _, o := range f.unresolved(t, task.ID) {
		if wd := o.DueAt.Time.UTC().Weekday(); wd != time.Thursday {
			t.Errorf("new occurrence on %s, want Thursday", wd)
		}
	}
}

func TestSkipDoesNotAnchorTheSchedule(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Change the filter",
		Schedule: ScheduleInput{
			Kind: domain.KindAfterCompletion, Timezone: "UTC",
			LocalTime: 9 * time.Hour, IntervalDays: 90,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	open := f.unresolved(t, task.ID)

	if _, err := f.tasks.Skip(ctx, f.household, open[0].ID, "not needed"); err != nil {
		t.Fatalf("Skip: %v", err)
	}

	// A skip must move the schedule on, or the same date is proposed forever.
	// It anchors on the skipped occurrence's due date, not on the moment the
	// button was pressed, and never records work as done.
	next := f.unresolved(t, task.ID)
	if len(next) != 1 {
		t.Fatalf("want 1 open occurrence after a skip, got %d", len(next))
	}
	want := open[0].DueAt.Time.AddDate(0, 0, 90).UTC().Format("2006-01-02")
	if got := next[0].DueAt.Time.UTC().Format("2006-01-02"); got != want {
		t.Errorf("next due %s, want %s (90 days after the skipped due date)", got, want)
	}

	// The skip must not appear as a completion, or "last done" becomes a lie.
	err = f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).LatestCompletion(ctx, dbgen.LatestCompletionParams{
			HouseholdID: f.household, TaskID: task.ID,
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a skip recorded a completion (err = %v)", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("check completions: %v", err)
	}
}

func TestSnoozeKeepsTheDueDate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Vacuum",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 9 * time.Hour,
			RRule: "FREQ=WEEKLY;BYDAY=MO",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	open := f.unresolved(t, task.ID)
	original := open[0].DueAt.Time

	got, err := f.tasks.Snooze(ctx, f.household, open[0].ID, f.clock.Now().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("Snooze: %v", err)
	}
	if got.State != dbgen.OccurrenceStateSnoozed {
		t.Errorf("state = %s, want snoozed", got.State)
	}
	if !got.DueAt.Time.Equal(original) {
		t.Errorf("due moved to %s, want it unchanged at %s", got.DueAt.Time, original)
	}
}

func TestMeterScheduleWaitsForUsageHistory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var assetID, meterID uuid.UUID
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

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		AssetID:     &assetID,
		Title:       "Service",
		Schedule: ScheduleInput{
			Kind: domain.KindMeter, Timezone: "UTC", LocalTime: 9 * time.Hour,
			MeterConditions:   []MeterConditionInput{{MeterID: meterID, Threshold: 5000}},
			MeterIntervalDays: 180,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// With no readings the meter cannot be forecast, so the time limit is the
	// only thing that can produce a date.
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence from the time limit, got %d", len(open))
	}
	want := f.clock.Now().AddDate(0, 0, 180).Format("2006-01-02")
	if got := open[0].DueAt.Time.UTC().Format("2006-01-02"); got != want {
		t.Errorf("due %s, want the time limit %s when usage is unknown", got, want)
	}
}

func TestMeterScheduleMustUseItsAssetsMeter(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var otherAssetID, meterID uuid.UUID
	err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		types, err := q.ListAssetTypes(ctx, f.household)
		if err != nil {
			return err
		}
		truck, err := q.CreateAsset(ctx, dbgen.CreateAssetParams{
			HouseholdID: f.household, Name: "Truck", AssetTypeID: types[0].ID,
			Attributes: []byte("{}"),
		})
		if err != nil {
			return err
		}
		other, err := q.CreateAsset(ctx, dbgen.CreateAssetParams{
			HouseholdID: f.household, Name: "Generator", AssetTypeID: types[0].ID,
			Attributes: []byte("{}"),
		})
		if err != nil {
			return err
		}
		otherAssetID = other.ID
		meter, err := q.CreateMeter(ctx, dbgen.CreateMeterParams{
			HouseholdID: f.household, AssetID: truck.ID,
			Name: "Odometer", Unit: "km", Cumulative: true,
		})
		meterID = meter.ID
		return err
	})
	if err != nil {
		t.Fatalf("seed assets and meter: %v", err)
	}

	_, err = f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		AssetID:     &otherAssetID,
		Title:       "Service",
		Schedule: ScheduleInput{
			Kind: domain.KindMeter, Timezone: "UTC", AllDay: true,
			MeterConditions: []MeterConditionInput{{MeterID: meterID, Threshold: 5000}},
		},
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Create error = %v, want ErrInvalidInput", err)
	}
}

// The link printed into a calendar event has to survive a re-render. Only the
// hash is stored, so a random secret could never be reproduced: the secret is
// derived, and issuing again lands on the same row rather than adding another.
func TestCompletionLinkIsStableAcrossRenders(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	links := NewLinks(f.db, f.tasks, f.clock, make([]byte, 32))

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	occ := f.occurrences(t, task.ID)[0]

	issue := func() string {
		var secret string
		err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
			var err error
			secret, err = links.IssueFor(ctx, dbgen.New(tx), f.household, 0,
				occ.ID, occ.ScheduleRevisionID, map[uuid.UUID]string{})
			return err
		})
		if err != nil {
			t.Fatalf("issue link: %v", err)
		}
		return secret
	}

	first, second := issue(), issue()
	if first != second {
		t.Errorf("link changed between renders: %q then %q", first, second)
	}

	var rows int64
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM completion_tokens WHERE occurrence_id = $1`, occ.ID).Scan(&rows)
	}); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if rows != 1 {
		t.Errorf("completion_tokens rows = %d after two renders, want 1", rows)
	}

	target, err := links.Resolve(ctx, first)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if target.OccurrenceID != occ.ID {
		t.Errorf("resolved occurrence = %s, want %s", target.OccurrenceID, occ.ID)
	}
}

// "Next due" is the earliest occurrence still awaiting action. Reading the
// newest rows and taking the smallest of those reports a date months away on
// any task with a full projection window.
func TestCompleteReportsTheEarliestNextDue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Daily sweep",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=DAILY",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	all := f.occurrences(t, task.ID)
	if len(all) < 100 {
		t.Fatalf("projected %d occurrences, want a full window", len(all))
	}
	// occurrences() reports newest first, so the earliest is the last of them.
	earliest := all[len(all)-1]

	res, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: earliest.ID,
		Source: dbgen.CompletionSourceWeb,
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.NextDue == nil {
		t.Fatal("next due is missing")
	}
	if got := res.NextDue.Sub(earliest.DueAt.Time); got > 48*time.Hour {
		t.Errorf("next due is %s after the one just completed, want the following day", got)
	}
}

// Completing an occurrence early must not have the projector put it back. The
// live-slot index ignores resolved rows on purpose, so the projector is what
// has to remember the date is closed.
func TestCompletingEarlyDoesNotReprojectTheSameDate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Daily sweep",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=DAILY",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	all := f.occurrences(t, task.ID)
	earliest := all[len(all)-1]
	before := len(all)

	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: earliest.ID,
		Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var live int
	for _, occ := range f.occurrences(t, task.ID) {
		if occ.DueAt.Time.Equal(earliest.DueAt.Time) &&
			!domain.OccurrenceState(occ.State).IsResolved() {
			live++
		}
	}
	if live != 0 {
		t.Errorf("%d live occurrences remain on the completed date, want 0", live)
	}
	if got := len(f.occurrences(t, task.ID)); got > before+1 {
		t.Errorf("occurrence count went %d -> %d, want at most one new row", before, got)
	}
}

// Finishing a task before its due date must still leave the next one
// scheduled. The live-slot index ignores resolved rows exactly so this case
// can produce a fresh occurrence at the same instant.
func TestCompletingAnAfterCompletionTaskEarlyStillSchedulesTheNextOne(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Due a week out, so completing it today lands the next one on exactly
	// the instant the completed occurrence occupies.
	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Change the filter",
		Schedule: ScheduleInput{
			Kind: domain.KindAfterCompletion, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, IntervalDays: 7,
			DueOn: f.clock.Now().AddDate(0, 0, 7),
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	occ := f.occurrences(t, task.ID)[0]
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: occ.ID,
		Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var live int
	for _, o := range f.occurrences(t, task.ID) {
		if !domain.OccurrenceState(o.State).IsResolved() {
			live++
		}
	}
	if live == 0 {
		t.Error("no occurrence is scheduled after completing the only one")
	}
}

// A fixed schedule is filled to the horizon once and then only when it is
// completed or edited. One nobody touches reaches the end of its window and
// disappears from the agenda, so the tick has to keep the window moving.
func TestProjectionIsToppedUpAsTheHorizonApproaches(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	furthest := func() time.Time {
		var latest time.Time
		for _, o := range f.occurrences(t, task.ID) {
			if domain.OccurrenceState(o.State).IsResolved() {
				continue
			}
			if o.DueAt.Time.After(latest) {
				latest = o.DueAt.Time
			}
		}
		return latest
	}

	before := furthest()
	if before.IsZero() {
		t.Fatal("the task projected nothing")
	}

	// Far enough on that the task is inside the refresh horizon, without
	// anyone having touched it.
	f.clock.Advance(175 * 24 * time.Hour)
	if err := f.tasks.ExtendProjections(ctx, slog.New(slog.DiscardHandler), f.household); err != nil {
		t.Fatalf("extend projections: %v", err)
	}

	after := furthest()
	if !after.After(before) {
		t.Errorf("furthest occurrence stayed at %s, want it moved past %s", after, before)
	}
	if !after.After(f.clock.Now()) {
		t.Errorf("furthest occurrence %s is not in the future", after)
	}
}

// Reprojecting twice must be harmless. The second pass supersedes what the
// first produced, so if a superseded date counted as closed the task would be
// left with its near-term occurrences missing and no way to get them back.
func TestReprojectIsRepeatable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	live := func() int {
		var n int
		for _, o := range f.occurrences(t, task.ID) {
			if !domain.OccurrenceState(o.State).IsResolved() {
				n++
			}
		}
		return n
	}

	before := live()
	if before == 0 {
		t.Fatal("the task projected nothing")
	}
	for pass := range 3 {
		if err := f.tasks.Reproject(ctx, f.household, task.ID); err != nil {
			t.Fatalf("reproject %d: %v", pass, err)
		}
		if got := live(); got != before {
			t.Fatalf("after reproject %d there are %d live occurrences, want %d", pass, got, before)
		}
	}
}

// A rule finer than a day cannot work: LocalTime is the time of day, so every
// instant such a rule produces within one day collapses onto the same due
// moment. The projector then cannot advance and the tick would try to top the
// task up on every pass for ever, so the schedule is refused up front.
func TestSubDailyScheduleIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	for _, rule := range []string{"FREQ=HOURLY", "FREQ=MINUTELY", "FREQ=HOURLY;INTERVAL=6"} {
		_, err := f.tasks.Create(ctx, NewTaskInput{
			HouseholdID: f.household,
			Title:       "Too often",
			Schedule: ScheduleInput{
				Kind: domain.KindFixed, Timezone: "America/Chicago",
				LocalTime: 9 * time.Hour, RRule: rule,
			},
		})
		if !errors.Is(err, domain.ErrInvalidSchedule) {
			t.Errorf("Create with %s = %v, want ErrInvalidSchedule", rule, err)
		}
	}
}

// A daily rule keeps well over the refresh horizon of future after one pass,
// so the tick leaves it alone instead of redoing the projection every time.
func TestFreshlyProjectedTaskIsNotToppedUpAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if _, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Daily sweep",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=DAILY",
		},
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}

	var ids []uuid.UUID
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		var err error
		ids, err = dbgen.New(tx).TasksNeedingProjection(ctx, dbgen.TasksNeedingProjectionParams{
			HouseholdID: f.household,
			Before: pgtype.Timestamptz{
				Time: f.clock.Now().Add(projectionRefreshHorizon), Valid: true,
			},
			MaxRows: projectionRefreshBatch,
		})
		return err
	}); err != nil {
		t.Fatalf("list tasks needing projection: %v", err)
	}
	if len(ids) != 0 {
		t.Errorf("%d tasks want topping up right after projection, want 0", len(ids))
	}
}

// TestSkipAfterACompletionStillAdvancesTheSchedule covers the case the skip
// test above does not.
//
// History reads the latest completion and the latest skip. When it read the
// skip only where no completion existed, a task that had been done once and
// was then skipped fell back to the old completion date and re-proposed the
// very occurrence that had just been dismissed. Skipping it again did nothing,
// for ever.
func TestSkipAfterACompletionStillAdvancesTheSchedule(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Change the filter",
		Schedule: ScheduleInput{
			Kind: domain.KindAfterCompletion, Timezone: "UTC",
			LocalTime: 9 * time.Hour, IntervalDays: 90,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Done once, which anchors the schedule on the completion.
	open := f.unresolved(t, task.ID)
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: open[0].ID,
		Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// Then the next one is dismissed rather than done.
	next := f.unresolved(t, task.ID)
	if len(next) != 1 {
		t.Fatalf("want 1 open occurrence after completing, got %d", len(next))
	}
	skipped := next[0]
	if _, err := f.tasks.Skip(ctx, f.household, skipped.ID, "not needed"); err != nil {
		t.Fatalf("Skip: %v", err)
	}

	after := f.unresolved(t, task.ID)
	if len(after) != 1 {
		t.Fatalf("want 1 open occurrence after skipping, got %d", len(after))
	}
	if after[0].DueAt.Time.Equal(skipped.DueAt.Time) {
		t.Fatal("the skipped date was proposed again, so skipping it never advances")
	}
	want := skipped.DueAt.Time.AddDate(0, 0, 90).UTC().Format("2006-01-02")
	if got := after[0].DueAt.Time.UTC().Format("2006-01-02"); got != want {
		t.Errorf("next due %s, want %s (90 days after the skipped date)", got, want)
	}
}

// A rule saved before the time parts were refused is still in the table.
// Completing its occurrence reprojects the task, and a refusal there would
// roll the completion back.
func TestCompletingATaskWithAStoredTimePartRule(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Feed the cat",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 7 * time.Hour, RRule: "FREQ=DAILY",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE schedule_revisions SET rrule = 'FREQ=DAILY;BYHOUR=7' WHERE task_id = $1`, task.ID)
		return err
	}); err != nil {
		t.Fatalf("store the old rule: %v", err)
	}

	open := f.unresolved(t, task.ID)
	if len(open) == 0 {
		t.Fatal("the task projected nothing")
	}
	res, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID:  f.household,
		OccurrenceID: open[0].ID,
		Source:       dbgen.CompletionSourceWeb,
		ActorUserID:  &f.user,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if res.NextDue == nil {
		t.Error("completion produced no next occurrence")
	}
}

func TestRescheduleToOneTimeIgnoresEarlierHistory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	oneTime := func(due string) ScheduleInput {
		on, err := time.Parse(time.DateOnly, due)
		if err != nil {
			t.Fatalf("parse %q: %v", due, err)
		}
		return ScheduleInput{Kind: domain.KindOneTime, Timezone: "UTC", LocalTime: 9 * time.Hour, DueOn: on}
	}

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, Title: "Renew the permit", Schedule: oneTime("2026-09-10"),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	open := f.unresolved(t, task.ID)
	if len(open) != 1 {
		t.Fatalf("want 1 occurrence, got %d", len(open))
	}
	if _, err := f.tasks.Skip(ctx, f.household, open[0].ID, ""); err != nil {
		t.Fatalf("Skip: %v", err)
	}
	if left := f.unresolved(t, task.ID); len(left) != 0 {
		t.Fatalf("a skipped one-time task kept %d occurrences", len(left))
	}

	for _, due := range []string{"2026-10-10", "2026-11-10"} {
		if err := f.tasks.Reschedule(ctx, f.household, task.ID, oneTime(due)); err != nil {
			t.Fatalf("Reschedule to %s: %v", due, err)
		}
		open = f.unresolved(t, task.ID)
		if len(open) != 1 {
			t.Fatalf("rescheduled to %s: want 1 occurrence, got %d", due, len(open))
		}
		if got := open[0].DueAt.Time.UTC().Format(time.DateOnly); got != due {
			t.Errorf("due %s, want %s", got, due)
		}
		if _, err := f.tasks.Complete(ctx, CompleteInput{
			HouseholdID: f.household, OccurrenceID: open[0].ID, Source: dbgen.CompletionSourceWeb,
		}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if left := f.unresolved(t, task.ID); len(left) != 0 {
			t.Fatalf("a completed one-time task kept %d occurrences", len(left))
		}
	}
}

func TestCompletingAShiftedOccurrenceDoesNotBringItBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Weekend prep",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 9 * time.Hour,
			RRule: "FREQ=WEEKLY;BYDAY=SA", Shift: domain.ShiftPrevBusiness,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	open := f.unresolved(t, task.ID)
	first := open[len(open)-1]
	friday := time.Date(2026, time.September, 4, 9, 0, 0, 0, time.UTC)
	if !first.DueAt.Time.Equal(friday) {
		t.Fatalf("first occurrence due %s, want Saturday moved back to %s", first.DueAt.Time, friday)
	}

	// Done an hour after it was due, with the Saturday it stands for still
	// ahead.
	f.clock.Set(friday.Add(time.Hour))
	res, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: first.ID, Source: dbgen.CompletionSourceWeb,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if want := friday.AddDate(0, 0, 7); res.NextDue == nil || !res.NextDue.Equal(want) {
		t.Errorf("next due = %v, want the following week, %s", res.NextDue, want)
	}
	seen := map[int64]bool{}
	for _, o := range f.unresolved(t, task.ID) {
		if !o.DueAt.Time.After(f.clock.Now()) {
			t.Errorf("a live occurrence is due %s, at or before the completion", o.DueAt.Time)
		}
		if seen[o.DueAt.Time.Unix()] {
			t.Errorf("two live occurrences are due %s", o.DueAt.Time)
		}
		seen[o.DueAt.Time.Unix()] = true
	}
}

// A snoozed row carries snoozed_until, and the table allows that only in the
// snoozed state. Every path that retires occurrences in bulk must clear it.
func TestSnoozedOccurrenceDoesNotBlockRescheduleArchiveOrDelete(t *testing.T) {
	weekly := func(day string) ScheduleInput {
		return ScheduleInput{
			Kind: domain.KindFixed, Timezone: "UTC", LocalTime: 9 * time.Hour,
			RRule: "FREQ=WEEKLY;BYDAY=" + day,
		}
	}
	snoozedTask := func(t *testing.T, f *fixture) (dbgen.Task, uuid.UUID) {
		t.Helper()
		ctx := context.Background()
		task, err := f.tasks.Create(ctx, NewTaskInput{
			HouseholdID: f.household, Title: "Vacuum", Schedule: weekly("MO"),
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		open := f.unresolved(t, task.ID)
		if _, err := f.tasks.Snooze(ctx, f.household, open[0].ID, f.clock.Now().Add(48*time.Hour)); err != nil {
			t.Fatalf("Snooze: %v", err)
		}
		return task, open[0].ID
	}
	stateOf := func(t *testing.T, f *fixture, taskID, occurrenceID uuid.UUID) dbgen.TaskOccurrence {
		t.Helper()
		for _, o := range f.occurrences(t, taskID) {
			if o.ID == occurrenceID {
				return o
			}
		}
		t.Fatalf("occurrence %s not found", occurrenceID)
		return dbgen.TaskOccurrence{}
	}

	t.Run("reschedule", func(t *testing.T) {
		f := newFixture(t)
		task, snoozed := snoozedTask(t, f)
		if err := f.tasks.Reschedule(context.Background(), f.household, task.ID, weekly("TU")); err != nil {
			t.Fatalf("Reschedule: %v", err)
		}
		got := stateOf(t, f, task.ID, snoozed)
		if got.State != dbgen.OccurrenceStateSuperseded || got.SnoozedUntil.Valid {
			t.Errorf("state = %s, snoozed_until set = %v; want superseded and cleared", got.State, got.SnoozedUntil.Valid)
		}
	})

	t.Run("archive", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		task, snoozed := snoozedTask(t, f)
		err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
			q := dbgen.New(tx)
			archived, err := q.UpdateTask(ctx, dbgen.UpdateTaskParams{
				HouseholdID: f.household, ID: task.ID, Title: task.Title,
				ArchivedAt: pgtype.Timestamptz{Time: f.clock.Now(), Valid: true},
			})
			if err != nil {
				return err
			}
			return f.tasks.ApplyArchive(ctx, q, f.household, archived, false)
		})
		if err != nil {
			t.Fatalf("archive: %v", err)
		}
		if got := stateOf(t, f, task.ID, snoozed); got.State != dbgen.OccurrenceStateSuperseded {
			t.Errorf("state = %s, want superseded", got.State)
		}
	})

	t.Run("delete", func(t *testing.T) {
		f := newFixture(t)
		task, _ := snoozedTask(t, f)
		if err := f.tasks.Delete(context.Background(), f.household, task.ID, nil); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	})
}
