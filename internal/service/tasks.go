package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// projectionWindow is how far ahead fixed schedules are materialized.
//
// Only fixed schedules use it. An after-completion schedule cannot be
// projected past its next occurrence, because every later date depends on when
// the current one is actually done, and a meter schedule additionally depends
// on usage nobody has recorded yet. Materializing those ahead would fabricate
// dates that quietly become wrong.
const projectionWindow = 180 * 24 * time.Hour

// maxProjected bounds one projection pass. A daily rule over the window is
// about 180 rows; anything far beyond that is a pathological RRULE.
const maxProjected = 400

// Tasks owns tasks, their schedule revisions, and occurrence projection.
type Tasks struct {
	db    *store.Pool
	clock domain.Clock
}

func NewTasks(db *store.Pool, clock domain.Clock) *Tasks {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Tasks{db: db, clock: clock}
}

// ScheduleInput describes a schedule to attach to a task.
type ScheduleInput struct {
	Kind         domain.ScheduleKind
	Timezone     string
	AllDay       bool
	LocalTime    time.Duration
	RRule        string
	DueOn        time.Time
	IntervalDays int
	WindowDays   int
	Shift        domain.DayShift
	SeasonStart  string
	SeasonEnd    string

	MeterConditions   []MeterConditionInput
	MeterIntervalDays int
}

type MeterConditionInput struct {
	MeterID   uuid.UUID
	Threshold float64
}

// NewTaskInput describes a task to create.
type NewTaskInput struct {
	HouseholdID    uuid.UUID
	TaskCategoryID *uuid.UUID
	AssetID        *uuid.UUID
	AssignedTo     *uuid.UUID
	Title          string
	Notes          string
	Schedule       ScheduleInput
}

// Create makes a task with its first schedule revision and projects it.
func (s *Tasks) Create(ctx context.Context, in NewTaskInput) (dbgen.Task, error) {
	title, err := requiredText(in.Title, "title", 300)
	if err != nil {
		return dbgen.Task{}, err
	}
	in.Title = title
	sched, err := buildSchedule(in.Schedule)
	if err != nil {
		return dbgen.Task{}, err
	}

	var task dbgen.Task
	err = s.db.InHousehold(ctx, in.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := validateMeterOwnership(ctx, q, in.HouseholdID, in.AssetID, in.Schedule.MeterConditions); err != nil {
			return err
		}
		if err := RequireAssignee(ctx, q, in.HouseholdID, in.AssignedTo); err != nil {
			return err
		}

		var notes *string
		if in.Notes != "" {
			notes = &in.Notes
		}
		task, err = q.CreateTask(ctx, dbgen.CreateTaskParams{
			HouseholdID:    in.HouseholdID,
			TaskCategoryID: in.TaskCategoryID,
			AssetID:        in.AssetID,
			AssignedTo:     in.AssignedTo,
			Title:          in.Title,
			Notes:          notes,
		})
		if err != nil {
			return fmt.Errorf("create task: %w", err)
		}

		rev, err := insertRevision(ctx, q, in.HouseholdID, task.ID, nil, in.Schedule, s.clock.Now())
		if err != nil {
			return err
		}
		if err := q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID:       in.HouseholdID,
			ID:                task.ID,
			CurrentRevisionID: &rev.ID,
		}); err != nil {
			return fmt.Errorf("set current revision: %w", err)
		}
		task.CurrentRevisionID = &rev.ID

		return s.project(ctx, q, in.HouseholdID, task, rev, sched)
	})
	if err != nil {
		return dbgen.Task{}, err
	}
	return task, nil
}

// Reschedule replaces a task's schedule with a new revision.
//
// Every unresolved occurrence on the old revision becomes superseded rather
// than deleted. The history stays intact, the completion tokens printed into
// calendar events stop resolving, and the calendar events themselves can be
// retired by the sync layer reading the superseded rows.
func (s *Tasks) Reschedule(ctx context.Context, householdID, taskID uuid.UUID, in ScheduleInput) error {
	sched, err := buildSchedule(in)
	if err != nil {
		return err
	}

	return s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := validateMeterOwnership(ctx, q, householdID, task.AssetID, in.MeterConditions); err != nil {
			return err
		}

		rev, err := insertRevision(ctx, q, householdID, taskID, task.CurrentRevisionID, in, s.clock.Now())
		if err != nil {
			return err
		}
		if err := q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID:       householdID,
			ID:                taskID,
			CurrentRevisionID: &rev.ID,
		}); err != nil {
			return err
		}
		if task.CurrentRevisionID != nil {
			if err := q.SupersedeRevision(ctx, dbgen.SupersedeRevisionParams{
				HouseholdID: householdID, ID: *task.CurrentRevisionID,
			}); err != nil {
				return err
			}
		}

		superseded, err := q.SupersedeFutureOccurrences(ctx, dbgen.SupersedeFutureOccurrencesParams{
			HouseholdID:        householdID,
			TaskID:             taskID,
			ScheduleRevisionID: rev.ID,
		})
		if err != nil {
			return fmt.Errorf("supersede future occurrences: %w", err)
		}
		// A link already printed into a calendar event points at one of these.
		// Retiring them is what stops an edit leaving live capabilities behind
		// for occurrences the user has changed their mind about.
		for _, old := range superseded {
			if err := retire(ctx, q, householdID, old.ID, task.Title, "schedule edited"); err != nil {
				return err
			}
		}

		task.CurrentRevisionID = &rev.ID
		return s.project(ctx, q, householdID, task, rev, sched)
	})
}

func validateMeterOwnership(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	assetID *uuid.UUID,
	conditions []MeterConditionInput,
) error {
	if len(conditions) == 0 {
		return nil
	}
	if assetID == nil {
		return badInput("a meter schedule must apply to the asset that owns the meter")
	}
	// Locked, in id order, until the revision that names them commits. A
	// reading takes the same lock before it lists the tasks watching its
	// meter, so it either sees this revision or this revision sees it.
	ids := make([]uuid.UUID, 0, len(conditions))
	for _, condition := range conditions {
		ids = append(ids, condition.MeterID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, id := range slices.Compact(ids) {
		meter, err := q.LockMeter(ctx, dbgen.LockMeterParams{
			HouseholdID: householdID,
			ID:          id,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return badInput("meter not found")
		}
		if err != nil {
			return err
		}
		if meter.AssetID != *assetID {
			return badInput("the selected meter does not belong to the task's asset")
		}
	}
	return nil
}

// project materializes occurrences for a task's current revision.
func (s *Tasks) project(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	task dbgen.Task,
	rev dbgen.ScheduleRevision,
	sched domain.Schedule,
) error {
	hist, err := s.history(ctx, q, householdID, task.ID, rev, sched)
	if err != nil {
		return err
	}

	now := s.clock.Now()
	horizon := now.Add(projectionWindow)
	cursor := now

	// Fixed schedules are a pure function of the calendar, so the whole window
	// can be filled. Everything else knows only its next occurrence.
	steps := 1
	if sched.Kind == domain.KindFixed {
		steps = maxProjected
	}

	// Dates this revision has already closed, so a date the user has
	// finished or dismissed is not proposed again. The live-slot index ignores
	// resolved rows on purpose, so nothing else would stop it.
	//
	// Fixed schedules only. Their next date is a function of the calendar, so
	// the loop can step over a closed instant and go on to the following one.
	// Every other kind computes its next date from the last completion and
	// ignores the cursor entirely, so skipping is all it could do: completing
	// a weekly task the week before it is due lands the next occurrence on the
	// instant just closed, and refusing to write it would leave the task with
	// nothing scheduled at all. That collision is precisely what the partial
	// index exists to permit.
	closed := map[int64]struct{}{}
	if sched.Kind == domain.KindFixed {
		resolved, err := q.ResolvedDueLocals(ctx, dbgen.ResolvedDueLocalsParams{
			HouseholdID:        householdID,
			ScheduleRevisionID: rev.ID,
		})
		if err != nil {
			return fmt.Errorf("resolved due dates: %w", err)
		}
		closed = make(map[int64]struct{}, len(resolved))
		for _, local := range resolved {
			closed[local.Time.Unix()] = struct{}{}
		}
	}

	// Rule dates whose occurrence the user moved in a calendar. Both sets are
	// keyed on the wall clock, not on the instant: the instant of a rule date
	// changes when the zone's rules change, and the wall clock does not.
	moved := map[int64]struct{}{}
	if sched.Kind == domain.KindFixed {
		locals, err := q.MovedFromLocals(ctx, dbgen.MovedFromLocalsParams{
			HouseholdID:        householdID,
			ScheduleRevisionID: rev.ID,
		})
		if err != nil {
			return fmt.Errorf("moved occurrences: %w", err)
		}
		for _, local := range locals {
			moved[local.Time.Unix()] = struct{}{}
		}
	}

	for range steps {
		due, err := domain.NextDue(sched, hist, cursor)
		if errors.Is(err, domain.ErrNoNextDue) {
			return nil
		}
		if err != nil {
			return err
		}
		if sched.Kind == domain.KindFixed && due.After(horizon) {
			return nil
		}

		local := localStamp(due, rev.Timezone).Time.Unix()
		_, done := closed[local]
		_, taken := moved[local]
		if !done && !taken {
			if err := upsertOccurrence(ctx, q, householdID, task, rev, sched, due); err != nil {
				return err
			}
		}
		if !due.After(cursor) {
			// A rule that cannot advance would loop forever.
			return nil
		}
		cursor = due
	}
	return nil
}

func upsertOccurrence(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	task dbgen.Task,
	rev dbgen.ScheduleRevision,
	sched domain.Schedule,
	due time.Time,
) error {
	var windowEnd pgtype.Timestamptz
	if end := sched.WindowEnd(due); !end.IsZero() {
		windowEnd = pgtype.Timestamptz{Time: end, Valid: true}
	}

	_, err := q.UpsertOccurrence(ctx, dbgen.UpsertOccurrenceParams{
		HouseholdID:        householdID,
		TaskID:             task.ID,
		ScheduleRevisionID: rev.ID,
		DueAt:              pgtype.Timestamptz{Time: due, Valid: true},
		DueLocal:           localStamp(due, rev.Timezone),
		DueTimezone:        rev.Timezone,
		AllDay:             sched.AllDay,
		WindowEndAt:        windowEnd,
		State:              dbgen.OccurrenceStatePlanned,
	})
	if err != nil {
		return fmt.Errorf("upsert occurrence: %w", err)
	}
	return nil
}

// history gathers what the schedule needs to know about the past.
func (s *Tasks) history(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, taskID uuid.UUID,
	rev dbgen.ScheduleRevision,
	sched domain.Schedule,
) (domain.History, error) {
	var h domain.History

	if sched.Kind == domain.KindOneTime {
		// A one-time schedule is closed by its own revision's occurrence, not
		// by the task's history. Rescheduling a task that was once completed
		// or skipped to a new date must produce that date.
		closed, err := q.RevisionHasClosedOccurrence(ctx, dbgen.RevisionHasClosedOccurrenceParams{
			HouseholdID: householdID, ScheduleRevisionID: rev.ID,
		})
		if err != nil {
			return h, fmt.Errorf("closed occurrence of revision: %w", err)
		}
		h.Completed = closed
		return h, nil
	}

	last, err := q.LatestCompletion(ctx, dbgen.LatestCompletionParams{
		HouseholdID: householdID, TaskID: taskID,
	})
	switch {
	case err == nil:
		h.LastCompletedAt = last.PerformedAt.Time
		h.Completed = true
	case !errors.Is(err, pgx.ErrNoRows):
		return h, fmt.Errorf("latest completion: %w", err)
	}

	// A skip closes an occurrence without recording work, so it must still
	// move the schedule on. Read whether or not anything has been completed:
	// a skip after a completion is the ordinary case, and ignoring it would
	// re-propose the date that was just dismissed.
	if skipped, err := q.LatestSkippedOccurrence(ctx, dbgen.LatestSkippedOccurrenceParams{
		HouseholdID: householdID, TaskID: taskID,
	}); err == nil {
		h.LastSkippedDueAt = skipped.DueAt.Time
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return h, fmt.Errorf("latest skipped occurrence: %w", err)
	}

	if len(sched.MeterConditions) == 0 {
		return h, nil
	}
	h.EffectiveFrom = rev.CreatedAt.Time

	conditions, err := q.ListMeterConditions(ctx, dbgen.ListMeterConditionsParams{
		HouseholdID: householdID, ScheduleRevisionID: rev.ID,
	})
	if err != nil {
		return h, fmt.Errorf("meter conditions: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(conditions))
	base := make(map[uuid.UUID]float64, len(conditions))
	for _, c := range conditions {
		id := c.MeterID
		ids = append(ids, id)
		// A stored baseline is newer than the last completion, because a
		// completion clears it.
		if c.Baseline.Valid {
			base[id] = NumericFloat(c.Baseline)
			continue
		}
		if !h.Completed {
			continue
		}
		// The threshold is measured from where the meter stood at the previous
		// service, so a completion resets the cycle. The reading entered with
		// the completion is what the person saw at the service, but it is one
		// number with no meter named. It is this meter's only when the task
		// watched this meter alone at the time: a task since moved to another
		// meter must not take the old meter's value as its baseline.
		if last.MeterValue.Valid {
			measured, err := q.CompletionMeasuredMeter(ctx, dbgen.CompletionMeasuredMeterParams{
				HouseholdID: householdID, OccurrenceID: last.OccurrenceID, MeterID: id,
			})
			if err != nil {
				return h, fmt.Errorf("meter of completion: %w", err)
			}
			if measured {
				base[id] = NumericFloat(last.MeterValue)
				continue
			}
		}
		// Otherwise each meter is asked what it read at the time.
		reading, err := q.MeterReadingAt(ctx, dbgen.MeterReadingAtParams{
			HouseholdID: householdID,
			MeterID:     id,
			At:          last.PerformedAt,
		})
		switch {
		case err == nil:
			base[id] = NumericFloat(reading.Value)
		case errors.Is(err, pgx.ErrNoRows):
		default:
			return h, fmt.Errorf("meter reading at completion: %w", err)
		}
	}

	h.Meters, err = MeterStates(ctx, q, householdID, ids, base, s.clock.Now())
	return h, err
}

func insertRevision(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, taskID uuid.UUID,
	previous *uuid.UUID,
	in ScheduleInput,
	now time.Time,
) (dbgen.ScheduleRevision, error) {
	var localTime pgtype.Time
	if !in.AllDay {
		localTime = pgtype.Time{Microseconds: int64(in.LocalTime / time.Microsecond), Valid: true}
	}
	var dueOn pgtype.Date
	if !in.DueOn.IsZero() {
		dueOn = pgtype.Date{Time: in.DueOn, Valid: true}
	}
	var rrule, seasonStart, seasonEnd *string
	if in.RRule != "" {
		rrule = &in.RRule
	}
	if in.SeasonStart != "" {
		seasonStart = &in.SeasonStart
		seasonEnd = &in.SeasonEnd
	}
	var interval *int32
	if in.IntervalDays > 0 {
		v := int32(in.IntervalDays)
		interval = &v
	} else if in.MeterIntervalDays > 0 {
		v := int32(in.MeterIntervalDays)
		interval = &v
	}

	shift := in.Shift
	if shift == "" {
		shift = domain.ShiftNone
	}

	rev, err := q.CreateScheduleRevision(ctx, dbgen.CreateScheduleRevisionParams{
		HouseholdID:  householdID,
		TaskID:       taskID,
		Kind:         dbgen.ScheduleKind(in.Kind),
		Timezone:     in.Timezone,
		TzdbVersion:  tzdbVersion(),
		AllDay:       in.AllDay,
		LocalTime:    localTime,
		Rrule:        rrule,
		DueOn:        dueOn,
		IntervalDays: interval,
		WindowDays:   int32(in.WindowDays),
		Shift:        dbgen.DayShift(shift),
		SeasonStart:  seasonStart,
		SeasonEnd:    seasonEnd,
		CreatedAt:    pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return dbgen.ScheduleRevision{}, fmt.Errorf("create schedule revision: %w", err)
	}

	baselines, err := meterBaselines(ctx, q, householdID, taskID, previous, in.MeterConditions)
	if err != nil {
		return dbgen.ScheduleRevision{}, err
	}
	for _, c := range in.MeterConditions {
		var threshold pgtype.Numeric
		if err := threshold.Scan(formatNumeric(c.Threshold)); err != nil {
			return dbgen.ScheduleRevision{}, fmt.Errorf("meter threshold: %w", err)
		}
		if _, err := q.CreateMeterCondition(ctx, dbgen.CreateMeterConditionParams{
			HouseholdID:        householdID,
			ScheduleRevisionID: rev.ID,
			MeterID:            c.MeterID,
			Threshold:          threshold,
			Baseline:           baselines[c.MeterID],
		}); err != nil {
			return dbgen.ScheduleRevision{}, fmt.Errorf("create meter condition: %w", err)
		}
	}
	return rev, nil
}

// meterBaselines gives the reading each threshold of a new revision is
// counted from.
//
// A baseline the previous revision stored is kept, so a schedule edit does
// not start the cycle again. A task that was never completed otherwise starts
// at what the meter reads now. A completed task with no stored baseline gets
// none: its cycle starts at the completion.
func meterBaselines(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, taskID uuid.UUID,
	previous *uuid.UUID,
	conditions []MeterConditionInput,
) (map[uuid.UUID]pgtype.Numeric, error) {
	baselines := make(map[uuid.UUID]pgtype.Numeric, len(conditions))
	if len(conditions) == 0 {
		return baselines, nil
	}
	if previous != nil {
		old, err := q.ListMeterConditions(ctx, dbgen.ListMeterConditionsParams{
			HouseholdID: householdID, ScheduleRevisionID: *previous,
		})
		if err != nil {
			return nil, fmt.Errorf("previous meter conditions: %w", err)
		}
		for _, c := range old {
			if c.Baseline.Valid {
				baselines[c.MeterID] = c.Baseline
			}
		}
	}

	_, err := q.LatestCompletion(ctx, dbgen.LatestCompletionParams{
		HouseholdID: householdID, TaskID: taskID,
	})
	if err == nil {
		return baselines, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("latest completion: %w", err)
	}
	for _, c := range conditions {
		if _, kept := baselines[c.MeterID]; kept {
			continue
		}
		reading, err := q.LatestMeterReading(ctx, dbgen.LatestMeterReadingParams{
			HouseholdID: householdID, MeterID: c.MeterID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("latest meter reading: %w", err)
		}
		baselines[c.MeterID] = reading.Value
	}
	return baselines, nil
}

func buildSchedule(in ScheduleInput) (domain.Schedule, error) {
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil {
		return domain.Schedule{}, fmt.Errorf("%w: %q", ErrInvalidZone, in.Timezone)
	}

	conds := make([]domain.MeterCondition, 0, len(in.MeterConditions))
	for _, c := range in.MeterConditions {
		conds = append(conds, domain.MeterCondition{
			MeterID:   c.MeterID.String(),
			Threshold: c.Threshold,
		})
	}

	shift := in.Shift
	if shift == "" {
		shift = domain.ShiftNone
	}

	sched := domain.Schedule{
		Kind:              in.Kind,
		Location:          loc,
		AllDay:            in.AllDay,
		LocalTime:         in.LocalTime,
		RRule:             in.RRule,
		DueOn:             in.DueOn,
		IntervalDays:      in.IntervalDays,
		WindowDays:        in.WindowDays,
		Shift:             shift,
		SeasonStart:       in.SeasonStart,
		SeasonEnd:         in.SeasonEnd,
		MeterConditions:   conds,
		MeterIntervalDays: in.MeterIntervalDays,
	}
	if err := sched.Validate(); err != nil {
		return domain.Schedule{}, err
	}
	return sched, nil
}

// PreviewSchedule returns the next few dates a schedule would produce.
//
// It runs the same NextDue the scheduler runs, on the same domain.Schedule the
// task would store, so what a form shows is what the task will actually do. A
// preview built any other way is a second implementation to keep in step, and
// the one people would trust is the wrong one.
//
// History is deliberately empty: this is what the schedule does for a task
// nobody has completed yet, which is the question the form is asking. A meter
// schedule depends on usage nobody has recorded, so its dates are the time
// bound only, and the caller labels them as a forecast.
func PreviewSchedule(in ScheduleInput, count int, from time.Time) ([]time.Time, error) {
	sched, err := buildSchedule(in)
	if err != nil {
		return nil, err
	}
	if count < 1 {
		count = 1
	}
	if count > 10 {
		count = 10
	}

	out := make([]time.Time, 0, count)
	cursor := from
	for range count {
		next, err := domain.NextDue(sched, domain.History{}, cursor)
		if errors.Is(err, domain.ErrNoNextDue) {
			break
		}
		if err != nil {
			return nil, err
		}
		// A schedule that keeps proposing the same moment has one date, not
		// count copies of it. A one-time schedule is the ordinary way here:
		// with nothing completed, its answer never moves.
		if len(out) > 0 && !next.After(out[len(out)-1]) {
			break
		}
		out = append(out, next)
		cursor = next
	}
	return out, nil
}

// Delete removes a task and retires everything that pointed at it.
//
// Cancelling the occurrences is not enough on its own. Each one may have a
// completion link printed into a calendar event and a mapping to that event on
// a provider Upkeepd cannot reach into, so both have to be retired here or the
// chore stays in somebody's calendar with a live button on it.
//
// The attachment files go the same way an asset's do: the rows are taken by
// the cascade, which cannot reach the filesystem, so their keys are handed to
// a job enqueued in this transaction. Leaving them to the periodic orphan
// sweep meant a day of bytes on disk that the quota, counted from the rows,
// had already given back.
func (s *Tasks) Delete(
	ctx context.Context, householdID, taskID uuid.UUID, enqueue EnqueueInTx,
) error {
	return s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// The task row before its occurrences, as every other writer of both
		// takes them.
		task, err := q.LockTask(ctx, dbgen.LockTaskParams{HouseholdID: householdID, ID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		reason := "task deleted"
		cancelled, err := q.CancelOccurrencesForTask(ctx, dbgen.CancelOccurrencesForTaskParams{
			HouseholdID: householdID, TaskID: taskID, TerminalReason: &reason,
		})
		if err != nil {
			return err
		}
		for _, occ := range cancelled {
			if err := retire(ctx, q, householdID, occ.ID, task.Title, reason); err != nil {
				return err
			}
		}
		// The entry kept for the last completion goes too. Its occurrence is
		// about to be deleted, and nothing would retire it afterwards.
		if err := q.TombstoneExternalEventsForTask(ctx, dbgen.TombstoneExternalEventsForTaskParams{
			HouseholdID: householdID, TaskID: taskID,
		}); err != nil {
			return err
		}

		// The same lock an upload takes. Without it a file committed between
		// the key query and the delete is cascaded with its key unseen, and
		// its bytes wait for the next daily sweep. Holding it means an upload
		// racing this either commits first, and is collected, or blocks and
		// then fails on the foreign key with its own file already cleaned up.
		if err := q.LockHouseholdQuota(ctx, householdID.String()); err != nil {
			return err
		}

		keys, err := q.ListTaskAttachmentKeys(ctx, dbgen.ListTaskAttachmentKeysParams{
			HouseholdID: householdID, TaskID: &taskID,
		})
		if err != nil {
			return err
		}

		n, err := q.DeleteTask(ctx, dbgen.DeleteTaskParams{HouseholdID: householdID, ID: taskID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if len(keys) > 0 && enqueue != nil {
			return enqueue(ctx, tx, householdID, keys)
		}
		return nil
	})
}

// Reproject recomputes a task's occurrences from its current history.
//
// Needed after history arrives out of band, which is what an import does: the
// task is created before its completions are known, so its first occurrence is
// placed as though it had never been done.
func (s *Tasks) Reproject(ctx context.Context, householdID, taskID uuid.UUID) error {
	return s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if task.CurrentRevisionID == nil {
			return nil
		}

		reason := "rescheduled from imported history"
		superseded, err := q.SupersedeUnresolvedOccurrences(ctx, dbgen.SupersedeUnresolvedOccurrencesParams{
			HouseholdID:    householdID,
			TaskID:         taskID,
			TerminalReason: &reason,
		})
		if err != nil {
			return err
		}
		for _, old := range superseded {
			if err := retire(ctx, q, householdID, old.ID, task.Title, reason); err != nil {
				return err
			}
		}

		rev, err := q.GetScheduleRevision(ctx, dbgen.GetScheduleRevisionParams{
			HouseholdID: householdID, ID: *task.CurrentRevisionID,
		})
		if err != nil {
			return err
		}
		sched, err := scheduleFromRevision(ctx, q, householdID, rev)
		if err != nil {
			return err
		}
		return s.project(ctx, q, householdID, task, rev, sched)
	})
}

// projectionRefreshHorizon is how much future a fixed schedule must still
// have before it is left alone.
//
// Measured from now rather than from the end of the projection window on
// purpose. maxProjected caps how many rows one pass writes, so a frequent rule
// fills far fewer than projectionWindow days and could never satisfy a test
// pitched near that edge: it would be re-projected on every tick for ever.
// Days of remaining future is the question that has an answer.
const projectionRefreshHorizon = 14 * 24 * time.Hour

// projectionRefreshBatch bounds one pass, so a household with many tasks is
// worked through over several ticks rather than in one long transaction.
const projectionRefreshBatch = 50

// ExtendProjections tops up fixed schedules that are running out of dates.
//
// Only fixed schedules materialize ahead, and only creating, editing, or
// closing an occurrence re-runs the projector. A weekly chore nobody completes
// therefore reaches the end of its window and vanishes from the agenda, which
// reads as the task having been deleted. The tick calls this so the window
// keeps moving whether or not anyone touches the task.
//
// Each task is projected in a savepoint. One stored schedule that fails must
// not roll back the rest of the batch, and the tick must still go on to
// promote what is due.
func (s *Tasks) ExtendProjections(ctx context.Context, log *slog.Logger, householdID uuid.UUID) error {
	return s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		ids, err := q.TasksNeedingProjection(ctx, dbgen.TasksNeedingProjectionParams{
			HouseholdID: householdID,
			Before: pgtype.Timestamptz{
				Time:  s.clock.Now().Add(projectionRefreshHorizon),
				Valid: true,
			},
			MaxRows: projectionRefreshBatch,
		})
		if err != nil {
			return err
		}

		for _, id := range ids {
			task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: id})
			if err != nil {
				return err
			}
			if task.CurrentRevisionID == nil {
				continue
			}
			rev, err := q.GetScheduleRevision(ctx, dbgen.GetScheduleRevisionParams{
				HouseholdID: householdID, ID: *task.CurrentRevisionID,
			})
			if err != nil {
				return err
			}
			sched, err := scheduleFromRevision(ctx, q, householdID, rev)
			if err != nil {
				// A revision naming a zone this build's tzdb does not have
				// must not stop every other task being topped up.
				continue
			}
			if err := attempt(ctx, tx, func(q *dbgen.Queries) error {
				return s.project(ctx, q, householdID, task, rev, sched)
			}); err != nil {
				if ctx.Err() != nil {
					return err
				}
				log.Error("extend projection", "household", householdID, "task", id, "error", err)
			}
		}
		return nil
	})
}

// ApplyArchive brings a task's occurrences in line with an archive change,
// inside the transaction that made it.
//
// Archiving only stamped the task, so its next occurrence stayed planned and
// every calendar kept showing a chore the user had removed. Archiving now
// retires the unresolved occurrences, which revokes their completion links and
// queues their provider events for deletion. Restoring projects the task
// again, because nothing else would.
func (s *Tasks) ApplyArchive(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	task dbgen.Task,
	wasArchived bool,
) error {
	archived := task.ArchivedAt.Valid
	switch {
	case archived && !wasArchived:
		reason := "task archived"
		superseded, err := q.SupersedeUnresolvedOccurrences(ctx, dbgen.SupersedeUnresolvedOccurrencesParams{
			HouseholdID:    householdID,
			TaskID:         task.ID,
			TerminalReason: &reason,
		})
		if err != nil {
			return err
		}
		for _, old := range superseded {
			if err := retire(ctx, q, householdID, old.ID, task.Title, reason); err != nil {
				return err
			}
		}
		return nil
	case !archived && wasArchived && task.CurrentRevisionID != nil:
		rev, err := q.GetScheduleRevision(ctx, dbgen.GetScheduleRevisionParams{
			HouseholdID: householdID, ID: *task.CurrentRevisionID,
		})
		if err != nil {
			return err
		}
		sched, err := scheduleFromRevision(ctx, q, householdID, rev)
		if err != nil {
			return err
		}
		return s.project(ctx, q, householdID, task, rev, sched)
	default:
		return nil
	}
}

// RequireAssignee refuses an assignee who is not in the household.
//
// The foreign key on the column only says the user exists. Without this a
// chore could be assigned to somebody in another household, or to a member who
// has left, and a feed scoped to that person would then carry it.
//
// The membership row is locked until the caller's transaction ends. A removal
// that clears this member's assignments waits for it, so the write cannot land
// just after that clearing ran.
func RequireAssignee(ctx context.Context, q *dbgen.Queries, householdID uuid.UUID, assignee *uuid.UUID) error {
	if assignee == nil {
		return nil
	}
	if err := q.LockMemberUser(ctx, *assignee); err != nil {
		return err
	}
	_, err := q.LockMembership(ctx, dbgen.LockMembershipParams{
		HouseholdID: householdID, UserID: *assignee,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return badInput("assigned_to must be a member of this household")
	}
	return err
}
