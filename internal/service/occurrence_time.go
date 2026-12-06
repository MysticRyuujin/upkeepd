package service

import (
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func allDayBounds(occ dbgen.TaskOccurrence) (time.Time, time.Time) {
	local := occ.DueLocal.Time
	year, month, day := local.Date()
	start := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	if !occ.WindowEndAt.Valid {
		return start, start.AddDate(0, 0, 1)
	}

	zone, err := time.LoadLocation(occ.DueTimezone)
	if err != nil {
		return start, start.AddDate(0, 0, 1)
	}
	endLocal := occ.WindowEndAt.Time.In(zone)
	year, month, day = endLocal.Date()
	end := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	return start, end
}

// dueDateIn is the calendar date an occurrence falls on, in its own zone.
//
// Google Tasks stores a date and discards any time, so the date has to be the
// one the user sees. Taking it from the UTC instant puts an evening chore in
// a negative-offset zone on the following day.
func dueDateIn(occ dbgen.TaskOccurrence) time.Time {
	local := occ.DueLocal.Time
	if !occ.DueLocal.Valid {
		local = occ.DueAt.Time
		if zone, err := time.LoadLocation(occ.DueTimezone); err == nil {
			local = local.In(zone)
		}
	}
	y, m, d := local.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// localStamp renders an instant as the wall clock in a zone, for the
// due_local column.
//
// The column is a timestamp without a zone holding a local reading, so a
// renderer can show the time somebody actually set rather than its UTC
// equivalent. Storing the UTC reading in it instead records a clock nobody set.
//
// It was also meant to make a later time zone database update detectable, by
// comparing a stored reading against a recomputed one. Nothing does that
// comparison yet, and tzdb_version on the revision is written and never read
// back either, so a tzdb change still shifts stored occurrences silently.
func localStamp(at time.Time, timezone string) pgtype.Timestamp {
	local := at
	if zone, err := time.LoadLocation(timezone); err == nil {
		local = at.In(zone)
	}
	return pgtype.Timestamp{Time: time.Date(
		local.Year(), local.Month(), local.Day(),
		local.Hour(), local.Minute(), 0, 0, time.UTC), Valid: true}
}

// rolledToToday shows an open overdue occurrence on today, in its own zone.
//
// Only the copy given to a calendar moves. The occurrence keeps its real due
// date, so the agenda still reports how overdue it is. The time of day and
// the length of any window are kept.
func rolledToToday(occ dbgen.TaskOccurrence, now time.Time) dbgen.TaskOccurrence {
	if domain.OccurrenceState(occ.State) != domain.StateOpen {
		return occ
	}
	zone, err := time.LoadLocation(occ.DueTimezone)
	if err != nil {
		return occ
	}
	due := occ.DueLocal.Time
	dy, dm, dd := due.Date()
	ty, tm, td := now.In(zone).Date()
	days := int(time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC).
		Sub(time.Date(dy, dm, dd, 0, 0, 0, 0, time.UTC)).Hours() / 24)
	if days <= 0 {
		return occ
	}

	moved := due.AddDate(0, 0, days)
	occ.DueLocal.Time = moved
	occ.DueAt.Time = time.Date(moved.Year(), moved.Month(), moved.Day(),
		moved.Hour(), moved.Minute(), moved.Second(), 0, zone)
	if occ.WindowEndAt.Valid {
		occ.WindowEndAt.Time = occ.WindowEndAt.Time.In(zone).AddDate(0, 0, days)
	}
	return occ
}
