package service

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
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

// NumericFloat converts a Postgres numeric to a float64.
//
// Meter values are stored as numeric so a reading is recorded exactly as
// entered. Float is fine for the rate arithmetic that follows, because a
// forecast of when an odometer crosses a threshold is an estimate regardless.
// formatNumeric renders a float for a numeric column.
//
// Not %f: that pads to six decimal places and truncates anything finer, so a
// threshold or a reading with more precision than that is silently rounded on
// the way in. 'f' with -1 emits exactly the digits the value carries.
func formatNumeric(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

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
