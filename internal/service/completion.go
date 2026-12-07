package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// CompleteInput describes one completion.
type CompleteInput struct {
	HouseholdID  uuid.UUID
	OccurrenceID uuid.UUID

	// PerformedAt is when the work happened. Zero means now. It anchors the
	// next due date for an after-completion schedule, so a backdated entry
	// moves the schedule to where it actually belongs rather than to today.
	PerformedAt time.Time

	ActorUserID *uuid.UUID
	Source      dbgen.CompletionSource
	Note        string

	// MeterValue is the reading at completion, which resets the threshold
	// cycle for a meter schedule.
	MeterValue *float64

	// LinkEpoch is set for a completion link. The completion is refused unless
	// the household is still at this epoch when it is written, so a link
	// withdrawn between its lookup and this transaction completes nothing.
	LinkEpoch *int32
}

// CompleteResult reports what a completion did.
type CompleteResult struct {
	Occurrence dbgen.TaskOccurrence
	// AlreadyComplete is true when this occurrence was already done. Replaying
	// a completion link must be harmless, so this is a success, not an error.
	AlreadyComplete bool
	// NextDue is the following occurrence, when the schedule produced one.
	NextDue *time.Time
	// Timezone is the occurrence's own zone, so a caller can render NextDue as
	// the date the user will actually see rather than its UTC equivalent.
	Timezone string
}

// Complete marks an occurrence done and projects what follows.
//
// Idempotent: the completions table has a unique constraint on occurrence_id,
// so replaying a completion link records one completion however many times the
// link is followed.
func (s *Tasks) Complete(ctx context.Context, in CompleteInput) (CompleteResult, error) {
	var res CompleteResult

	err := s.db.InHousehold(ctx, in.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if in.LinkEpoch != nil {
			// Held to the end of the transaction, and taken before the
			// occurrence. A withdrawal of the links updates the household row,
			// so it either lands first and this link is refused, or it waits
			// until this completion is committed. A plain read let the
			// withdrawal return while this transaction still waited for the
			// occurrence, and the withdrawn link then completed it.
			epoch, err := q.LockLinkEpoch(ctx, in.HouseholdID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && epoch != *in.LinkEpoch) {
				return ErrTokenRetired
			}
			if err != nil {
				return err
			}
		}

		// Locked, not merely read: the transition below is decided from this
		// state and then written, and two concurrent changes that both read
		// 'open' would each believe their move legal and the later write would
		// win. A completion and a snooze racing that way leaves a completion
		// row against an occurrence marked snoozed.
		occ, err := q.GetOccurrenceForUpdate(ctx, dbgen.GetOccurrenceForUpdateParams{
			HouseholdID: in.HouseholdID, ID: in.OccurrenceID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		res.Timezone = occ.DueTimezone
		if occ.State == dbgen.OccurrenceStateCompleted {
			res.Occurrence = occ
			res.AlreadyComplete = true
			// The next due date still, because this is the page somebody sees
			// after following a completion link twice. Returning nothing made
			// the second visit say the chore was done and then go quiet about
			// when it comes round again, which reads as though the schedule
			// had ended.
			next, err := s.nextDueForTask(ctx, q, in.HouseholdID, occ.TaskID)
			if err != nil {
				return err
			}
			res.NextDue = next
			return nil
		}

		state := domain.OccurrenceState(occ.State)
		if !domain.CanTransition(state, domain.StateCompleted) {
			// A cancelled or superseded occurrence must stay closed: a stale
			// completion link printed into a calendar event before a schedule
			// edit must not resurrect it.
			return &domain.TransitionError{From: state, To: domain.StateCompleted}
		}

		performed := in.PerformedAt
		if performed.IsZero() {
			performed = s.clock.Now()
		}

		var meter pgtype.Numeric
		if in.MeterValue != nil {
			if err := meter.Scan(formatNumeric(*in.MeterValue)); err != nil {
				return fmt.Errorf("meter value: %w", err)
			}
		}
		var note *string
		if in.Note != "" {
			note = &in.Note
		}

		if _, err := q.RecordCompletion(ctx, dbgen.RecordCompletionParams{
			HouseholdID:  in.HouseholdID,
			OccurrenceID: occ.ID,
			TaskID:       occ.TaskID,
			PerformedAt:  pgtype.Timestamptz{Time: performed, Valid: true},
			ActorUserID:  in.ActorUserID,
			Source:       in.Source,
			Note:         note,
			MeterValue:   meter,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			// ON CONFLICT DO NOTHING returns no rows when the completion
			// already existed, which is the idempotent path, not a failure.
			return fmt.Errorf("record completion: %w", err)
		}
		if err := q.ClearMeterBaselines(ctx, dbgen.ClearMeterBaselinesParams{
			HouseholdID: in.HouseholdID, TaskID: occ.TaskID,
		}); err != nil {
			return fmt.Errorf("clear meter baselines: %w", err)
		}

		updated, err := q.SetOccurrenceState(ctx, dbgen.SetOccurrenceStateParams{
			HouseholdID: in.HouseholdID,
			ID:          occ.ID,
			State:       dbgen.OccurrenceStateCompleted,
		})
		if err != nil {
			return err
		}
		res.Occurrence = updated

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{
			HouseholdID: in.HouseholdID, ID: occ.TaskID,
		})
		if err != nil {
			return err
		}
		if err := retireCompleted(
			ctx, q, in.HouseholdID, occ.TaskID, occ.ID, task.Title,
		); err != nil {
			return err
		}

		return s.reproject(ctx, q, in.HouseholdID, occ.TaskID, &res)
	})
	return res, err
}

// Skip closes an occurrence without recording it as done.
//
// For an after-completion schedule this deliberately does not anchor the next
// due date: skipping an oil change is not doing it, and treating the two alike
// would push the next service six months out on the strength of a dismissal.
func (s *Tasks) Skip(ctx context.Context, householdID, occurrenceID uuid.UUID, reason string) (dbgen.TaskOccurrence, error) {
	var out dbgen.TaskOccurrence

	err := s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		occ, err := q.GetOccurrenceForUpdate(ctx, dbgen.GetOccurrenceForUpdateParams{HouseholdID: householdID, ID: occurrenceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		state := domain.OccurrenceState(occ.State)
		if !domain.CanTransition(state, domain.StateSkipped) {
			return &domain.TransitionError{From: state, To: domain.StateSkipped}
		}
		if reason == "" {
			reason = "skipped"
		}

		out, err = q.SetOccurrenceState(ctx, dbgen.SetOccurrenceStateParams{
			HouseholdID:    householdID,
			ID:             occurrenceID,
			State:          dbgen.OccurrenceStateSkipped,
			TerminalReason: &reason,
		})
		if err != nil {
			return err
		}

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: occ.TaskID})
		if err != nil {
			return err
		}
		if err := retire(ctx, q, householdID, occurrenceID, task.Title, "skipped"); err != nil {
			return err
		}
		// A skip closes the cycle with no completion to count from. Without
		// this a task past its threshold is due again at once.
		if err := q.RebaseMeterConditions(ctx, dbgen.RebaseMeterConditionsParams{
			HouseholdID: householdID, TaskID: occ.TaskID,
		}); err != nil {
			return fmt.Errorf("rebase meter conditions: %w", err)
		}
		return s.reproject(ctx, q, householdID, occ.TaskID, nil)
	})
	return out, err
}

// Snooze suppresses reminders until a time, without moving the due date.
func (s *Tasks) Snooze(ctx context.Context, householdID, occurrenceID uuid.UUID, until time.Time) (dbgen.TaskOccurrence, error) {
	var out dbgen.TaskOccurrence

	err := s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		occ, err := q.GetOccurrenceForUpdate(ctx, dbgen.GetOccurrenceForUpdateParams{HouseholdID: householdID, ID: occurrenceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		model := &domain.Occurrence{State: domain.OccurrenceState(occ.State), DueAt: occ.DueAt.Time}
		if err := model.Snooze(until, s.clock.Now()); err != nil {
			return err
		}

		out, err = q.SetOccurrenceState(ctx, dbgen.SetOccurrenceStateParams{
			HouseholdID:  householdID,
			ID:           occurrenceID,
			State:        dbgen.OccurrenceStateSnoozed,
			SnoozedUntil: pgtype.Timestamptz{Time: until, Valid: true},
		})
		return err
	})
	return out, err
}

// reproject regenerates occurrences after a completion or a skip.
//
// An after-completion or meter schedule only ever knows its next occurrence,
// so the moment one closes is the moment the following one becomes knowable.
func (s *Tasks) reproject(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, taskID uuid.UUID,
	res *CompleteResult,
) error {
	task, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: taskID})
	if err != nil {
		return err
	}
	if task.CurrentRevisionID == nil || task.ArchivedAt.Valid {
		return nil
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
	if err := s.project(ctx, q, householdID, task, rev, sched); err != nil {
		return err
	}

	if res != nil {
		// Reported, not swallowed. A successful completion with no next date
		// is indistinguishable from a schedule that has genuinely ended.
		next, err := s.nextDueForTask(ctx, q, householdID, taskID)
		if err != nil {
			return err
		}
		res.NextDue = next
	}
	return nil
}

func (s *Tasks) nextDueForTask(ctx context.Context, q *dbgen.Queries, householdID, taskID uuid.UUID) (*time.Time, error) {
	occ, err := q.NextDueOccurrence(ctx, dbgen.NextDueOccurrenceParams{
		HouseholdID: householdID, TaskID: taskID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	due := occ.DueAt.Time
	return &due, nil
}

// scheduleFromRevision rebuilds the domain schedule from a stored revision.
func scheduleFromRevision(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	rev dbgen.ScheduleRevision,
) (domain.Schedule, error) {
	loc, err := time.LoadLocation(rev.Timezone)
	if err != nil {
		return domain.Schedule{}, fmt.Errorf("%w: %q", ErrInvalidZone, rev.Timezone)
	}

	sched := domain.Schedule{
		Kind:       domain.ScheduleKind(rev.Kind),
		Location:   loc,
		AllDay:     rev.AllDay,
		WindowDays: int(rev.WindowDays),
		Shift:      domain.DayShift(rev.Shift),
	}
	if rev.LocalTime.Valid {
		sched.LocalTime = time.Duration(rev.LocalTime.Microseconds) * time.Microsecond
	}
	if rev.Rrule != nil {
		sched.RRule = *rev.Rrule
	}
	if rev.DueOn.Valid {
		sched.DueOn = rev.DueOn.Time
	}
	if rev.SeasonStart != nil {
		sched.SeasonStart = *rev.SeasonStart
	}
	if rev.SeasonEnd != nil {
		sched.SeasonEnd = *rev.SeasonEnd
	}
	if rev.IntervalDays != nil {
		if sched.Kind == domain.KindMeter {
			sched.MeterIntervalDays = int(*rev.IntervalDays)
		} else {
			sched.IntervalDays = int(*rev.IntervalDays)
		}
	}

	conds, err := q.ListMeterConditions(ctx, dbgen.ListMeterConditionsParams{
		HouseholdID: householdID, ScheduleRevisionID: rev.ID,
	})
	if err != nil {
		return domain.Schedule{}, err
	}
	for _, c := range conds {
		sched.MeterConditions = append(sched.MeterConditions, domain.MeterCondition{
			MeterID:   c.MeterID.String(),
			Threshold: NumericFloat(c.Threshold),
		})
	}
	return sched, nil
}

// NextDueFor is nextDueForTask for a caller that has no transaction of its own.
//
// The completion-link path needs it: a second tap on a link never reaches
// Complete, so the page that says "already done" has to ask for the following
// date itself.
func (s *Tasks) NextDueFor(ctx context.Context, householdID, taskID uuid.UUID) (*time.Time, error) {
	var out *time.Time
	err := s.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		var err error
		out, err = s.nextDueForTask(ctx, dbgen.New(tx), householdID, taskID)
		return err
	})
	return out, err
}
