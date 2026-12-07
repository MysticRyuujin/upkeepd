package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// usageWindow is how far back the engine looks when estimating how fast a
// meter advances. Long enough to smooth out a quiet fortnight, short enough
// that last year's commute does not predict this year's.
const usageWindow = 180 * 24 * time.Hour

// minUsageSamples is the fewest readings that justify a forecast. One reading
// gives no rate at all, and two can be an artefact of when someone happened to
// write the number down.
const minUsageSamples = 3

// MeterStates gathers the current value, the value at the last completion, and
// the observed usage rate for each meter a task depends on.
//
// A meter with too little history gets a zero rate, and the recurrence engine
// then declines to forecast rather than inventing a date from one data point.
func MeterStates(
	ctx context.Context,
	q *dbgen.Queries,
	householdID uuid.UUID,
	meterIDs []uuid.UUID,
	baseValues map[uuid.UUID]float64,
	now time.Time,
) (map[string]domain.MeterState, error) {
	states := make(map[string]domain.MeterState, len(meterIDs))

	for _, id := range meterIDs {
		latest, err := q.LatestMeterReading(ctx, dbgen.LatestMeterReadingParams{
			HouseholdID: householdID,
			MeterID:     id,
		})
		if err != nil {
			// No readings yet is not an error: the task simply has nothing to
			// measure against and falls back to its time limit.
			continue
		}

		rate, err := q.MeterUsageRate(ctx, dbgen.MeterUsageRateParams{
			HouseholdID: householdID,
			MeterID:     id,
			Since:       pgtype.Timestamptz{Time: now.Add(-usageWindow), Valid: true},
		})
		if err != nil {
			return nil, fmt.Errorf("meter usage rate: %w", err)
		}

		state := domain.MeterState{
			MeterID:   id.String(),
			Current:   NumericFloat(latest.Value),
			BaseValue: baseValues[id],
		}
		if rate.Samples >= minUsageSamples && rate.Days > 0 {
			if perDay := NumericFloat(rate.Delta) / rate.Days; perDay > 0 {
				state.RatePerDay = perDay
			}
		}
		states[state.MeterID] = state
	}
	return states, nil
}

// formatNumeric renders a float for a numeric column.
//
// Not %f: that pads to six decimal places and truncates anything finer, so a
// threshold or a reading with more precision than that is silently rounded on
// the way in. 'f' with -1 emits exactly the digits the value carries.
func formatNumeric(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// NumericFloat converts a Postgres numeric to a float64.
//
// Meter values are stored as numeric so a reading is recorded exactly as
// entered. Float is fine for the rate arithmetic that follows, because a
// forecast of when an odometer crosses a threshold is an estimate regardless.
func NumericFloat(n pgtype.Numeric) float64 {
	if !n.Valid {
		return 0
	}
	f, err := n.Float64Value()
	if err != nil || !f.Valid {
		return 0
	}
	return f.Float64
}

// ReadingSpan describes how a new reading relates to the one before it, which
// decides whether it counts as usage or as a meter reset.
type ReadingSpan struct {
	Previous float64
	Next     float64
	// Cumulative meters only go up. A drop means the counter was replaced or
	// rolled over, not that the car was driven backwards.
	Cumulative bool
}

// IsReset reports whether a reading should be recorded as a meter reset.
func (s ReadingSpan) IsReset() bool {
	return s.Cumulative && s.Next < s.Previous
}

// ReadingInput describes one meter reading to record.
type ReadingInput struct {
	MeterID uuid.UUID
	Value   float64
	// ObservedAt is when the reading was true. Zero means now. A reading
	// written down last week and typed in today is still last week's reading,
	// so the observation time is what the engine uses.
	ObservedAt time.Time
	Source     dbgen.CompletionSource
	Note       *string
	// ConfirmReset accepts a cumulative reading lower than the last one.
	// Without it that is refused: a mistyped odometer is far more likely than
	// a replaced one, and recording the drop silently rewrites the baseline
	// every meter-driven forecast depends on.
	ConfirmReset bool
}

// AddReading records a meter reading and brings the tasks that watch the meter
// in line with it, inside the caller's transaction.
//
// A meter schedule is otherwise projected only when its occurrence closes, so
// a reading that crossed a threshold, or moved the forecast, changed nothing
// until then.
func (s *Tasks) AddReading(
	ctx context.Context, q *dbgen.Queries, householdID uuid.UUID, in ReadingInput,
) (dbgen.MeterReading, error) {
	meter, err := q.LockMeter(ctx, dbgen.LockMeterParams{HouseholdID: householdID, ID: in.MeterID})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbgen.MeterReading{}, ErrNotFound
	}
	if err != nil {
		return dbgen.MeterReading{}, err
	}

	var resetFrom pgtype.Numeric
	first := false
	if previous, err := q.LatestMeterReading(ctx, dbgen.LatestMeterReadingParams{
		HouseholdID: householdID, MeterID: in.MeterID,
	}); err == nil {
		span := ReadingSpan{
			Previous:   NumericFloat(previous.Value),
			Next:       in.Value,
			Cumulative: meter.Cumulative,
		}
		// A cumulative counter that went backwards was replaced or rolled
		// over. Recording that stops the drop being read as negative usage
		// and skewing every forecast, but it is rare enough that it has to
		// be meant rather than assumed.
		if span.IsReset() {
			if !in.ConfirmReset {
				return dbgen.MeterReading{}, fmt.Errorf("%w: the last %s reading was %s. Confirm to record this as a replaced or rolled-over meter.",
					ErrMeterWentBackwards, meter.Unit, formatNumeric(span.Previous))
			}
			resetFrom = previous.Value
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		first = true
	} else {
		return dbgen.MeterReading{}, err
	}

	var value pgtype.Numeric
	if err := value.Scan(formatNumeric(in.Value)); err != nil {
		return dbgen.MeterReading{}, badInput("value is not a number")
	}
	var firstReading pgtype.Numeric
	if first {
		firstReading = value
	}
	observed := in.ObservedAt
	if observed.IsZero() {
		observed = s.clock.Now()
	}

	row, err := q.AddMeterReading(ctx, dbgen.AddMeterReadingParams{
		HouseholdID: householdID,
		MeterID:     in.MeterID,
		Value:       value,
		ObservedAt:  pgtype.Timestamptz{Time: observed, Valid: true},
		Source:      in.Source,
		Note:        in.Note,
		ResetFrom:   resetFrom,
	})
	if err != nil {
		return dbgen.MeterReading{}, err
	}
	return row, s.reprojectForMeter(ctx, q, householdID, in.MeterID, firstReading)
}

// reprojectForMeter recomputes the forecast of every task that watches a meter.
//
// An occurrence the forecast still lands on is left alone, so a snooze on it
// survives. So is one the user moved in a calendar, until the task is due
// now. One the forecast has moved away from is retired like any other
// occurrence that stops being actionable, and the new date is projected.
// Projection upserts by due instant, so without the retirement the task would
// keep both.
func (s *Tasks) reprojectForMeter(
	ctx context.Context, q *dbgen.Queries, householdID, meterID uuid.UUID, firstReading pgtype.Numeric,
) error {
	ids, err := q.ListTasksWatchingMeter(ctx, dbgen.ListTasksWatchingMeterParams{
		HouseholdID: householdID, MeterID: meterID,
	})
	if err != nil {
		return err
	}

	const reason = "meter reading moved the forecast"
	for _, id := range ids {
		// Locked and read again: the list above is a snapshot, and a schedule
		// edit that committed since may have dropped the meter. The task row
		// comes before its occurrences, the order a schedule edit, an archive,
		// and a delete take them in.
		task, err := q.LockTask(ctx, dbgen.LockTaskParams{HouseholdID: householdID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := q.LockLiveOccurrences(ctx, dbgen.LockLiveOccurrencesParams{
			HouseholdID: householdID, TaskID: id,
		}); err != nil {
			return err
		}
		if task.CurrentRevisionID == nil {
			continue
		}
		// After the occurrence locks, the order a completion and a skip write
		// the baseline in. An archived task takes it too, for its restore.
		if firstReading.Valid {
			if err := q.BaselineFromFirstReading(ctx, dbgen.BaselineFromFirstReadingParams{
				HouseholdID: householdID, TaskID: task.ID, MeterID: meterID, Value: firstReading,
			}); err != nil {
				return err
			}
		}
		if task.ArchivedAt.Valid {
			continue
		}
		rev, err := q.GetScheduleRevision(ctx, dbgen.GetScheduleRevisionParams{
			HouseholdID: householdID, ID: *task.CurrentRevisionID,
		})
		if err != nil {
			return err
		}
		sched, err := scheduleFromRevision(ctx, q, householdID, rev)
		if errors.Is(err, ErrInvalidZone) {
			// A revision naming a zone this build's tzdb does not have must
			// not stop the reading being recorded.
			continue
		}
		if err != nil {
			return err
		}
		watches := false
		for _, c := range sched.MeterConditions {
			watches = watches || c.MeterID == meterID.String()
		}
		if !watches {
			continue
		}

		hist, err := s.history(ctx, q, householdID, task.ID, rev, sched)
		if err != nil {
			return err
		}
		now := s.clock.Now()
		var forecast pgtype.Timestamptz
		due, err := domain.NextDue(sched, hist, now)
		switch {
		case err == nil:
			forecast = pgtype.Timestamptz{Time: due, Valid: true}
		case !errors.Is(err, domain.ErrNoNextDue):
			return err
		}

		// A due-now forecast that a weekend shift carried to a business day
		// takes the clock time of the reading, so it differs at each reading.
		// The occurrence an earlier reading put on that day, or before it,
		// stays.
		dueNow := forecast.Valid && !due.After(now)
		keepThrough := now
		if forecast.Valid && !dueNow && sched.Shift != domain.ShiftNone {
			unshifted := sched
			unshifted.Shift = domain.ShiftNone
			if raw, err := domain.NextDue(unshifted, hist, now); err == nil && !raw.After(now) {
				dueNow = true
				y, m, d := due.In(sched.Location).Date()
				keepThrough = time.Date(y, m, d+1, 0, 0, 0, 0, sched.Location)
			}
		}

		terminal := reason
		moved, err := q.SupersedeMovedOccurrences(ctx, dbgen.SupersedeMovedOccurrencesParams{
			HouseholdID:    householdID,
			TaskID:         task.ID,
			TerminalReason: &terminal,
			Forecast:       forecast,
			DueNow:         dueNow,
			Now:            pgtype.Timestamptz{Time: keepThrough, Valid: true},
		})
		if err != nil {
			return fmt.Errorf("supersede moved occurrences: %w", err)
		}
		for _, old := range moved {
			if err := retire(ctx, q, householdID, old.ID, task.Title, reason); err != nil {
				return err
			}
		}

		live, err := q.CountOpenOccurrences(ctx, dbgen.CountOpenOccurrencesParams{
			HouseholdID: householdID, TaskID: task.ID,
		})
		if err != nil {
			return err
		}
		if live > 0 {
			continue
		}
		if err := s.project(ctx, q, householdID, task, rev, sched); err != nil {
			return err
		}
	}
	return nil
}
