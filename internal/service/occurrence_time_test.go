package service

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Google Tasks keeps a date and discards the time, so the date has to be the
// one the user sees. An evening chore in a negative-offset zone is already on
// the following day in UTC.
func TestDueDateInUsesTheOccurrenceZone(t *testing.T) {
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	due := time.Date(2026, time.March, 5, 20, 0, 0, 0, losAngeles)

	occ := dbgen.TaskOccurrence{
		DueAt:       pgtype.Timestamptz{Time: due, Valid: true},
		DueTimezone: "America/Los_Angeles",
		DueLocal: pgtype.Timestamp{Time: time.Date(
			2026, time.March, 5, 20, 0, 0, 0, time.UTC), Valid: true},
	}

	if got := dueDateIn(occ).Format("2006-01-02"); got != "2026-03-05" {
		t.Errorf("due date = %s, want 2026-03-05 (the UTC instant is the 6th)", got)
	}

	// The same answer with no stored local time to fall back on.
	occ.DueLocal = pgtype.Timestamp{}
	if got := dueDateIn(occ).Format("2006-01-02"); got != "2026-03-05" {
		t.Errorf("due date without due_local = %s, want 2026-03-05", got)
	}
}

func occurrenceDue(t *testing.T, local string, allDay bool, state domain.OccurrenceState) dbgen.TaskOccurrence {
	t.Helper()
	zone, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	wall, err := time.Parse("2006-01-02T15:04", local)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, zone)
	return dbgen.TaskOccurrence{
		DueAt:       pgtype.Timestamptz{Time: at, Valid: true},
		DueLocal:    pgtype.Timestamp{Time: wall, Valid: true},
		DueTimezone: "America/Chicago",
		AllDay:      allDay,
		State:       dbgen.OccurrenceState(state),
	}
}

func TestRolledToTodayMovesOnlyOpenOverdueWork(t *testing.T) {
	// 2026-12-05 10:00 in Chicago.
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		occ      dbgen.TaskOccurrence
		wantDate string
		wantTime string
	}{
		"all-day, three days late": {
			occurrenceDue(t, "2026-12-02T00:00", true, domain.StateOpen), "2026-12-05", "00:00",
		},
		"timed keeps its time of day": {
			occurrenceDue(t, "2026-11-20T07:30", false, domain.StateOpen), "2026-12-05", "07:30",
		},
		"due earlier today stays put": {
			occurrenceDue(t, "2026-12-05T08:00", false, domain.StateOpen), "2026-12-05", "08:00",
		},
		"not yet due stays put": {
			occurrenceDue(t, "2026-12-09T00:00", true, domain.StatePlanned), "2026-12-09", "00:00",
		},
		"completed stays where it happened": {
			occurrenceDue(t, "2026-12-01T00:00", true, domain.StateCompleted), "2026-12-01", "00:00",
		},
		"snoozed waits for its snooze": {
			occurrenceDue(t, "2026-12-01T00:00", true, domain.StateSnoozed), "2026-12-01", "00:00",
		},
	} {
		got := rolledToToday(tc.occ, now)
		if d := got.DueLocal.Time.Format("2006-01-02"); d != tc.wantDate {
			t.Errorf("%s: date = %s, want %s", name, d, tc.wantDate)
		}
		if h := got.DueLocal.Time.Format("15:04"); h != tc.wantTime {
			t.Errorf("%s: time = %s, want %s", name, h, tc.wantTime)
		}
		if !got.DueAt.Time.Equal(time.Date(
			got.DueLocal.Time.Year(), got.DueLocal.Time.Month(), got.DueLocal.Time.Day(),
			got.DueLocal.Time.Hour(), got.DueLocal.Time.Minute(), 0, 0,
			mustZone(t, "America/Chicago"))) {
			t.Errorf("%s: due_at %s disagrees with due_local %s", name, got.DueAt.Time, got.DueLocal.Time)
		}
	}
}

// "Today" is the household's day, not UTC's. At 01:00 UTC it is still the
// previous evening in Chicago, so a chore due that evening is not late yet.
func TestRolledToTodayUsesTheOccurrenceZone(t *testing.T) {
	now := time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC) // 19:00 on the 5th in Chicago
	occ := occurrenceDue(t, "2026-12-05T00:00", true, domain.StateOpen)

	if got := rolledToToday(occ, now).DueLocal.Time.Format("2006-01-02"); got != "2026-12-05" {
		t.Errorf("date = %s, want 2026-12-05: the day has not ended in Chicago", got)
	}
}

func TestRolledToTodayKeepsTheWindowLength(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	occ := occurrenceDue(t, "2026-12-01T09:00", false, domain.StateOpen)
	occ.WindowEndAt = pgtype.Timestamptz{Time: occ.DueAt.Time.Add(2 * time.Hour), Valid: true}

	got := rolledToToday(occ, now)
	if d := got.WindowEndAt.Time.Sub(got.DueAt.Time); d != 2*time.Hour {
		t.Errorf("window = %s, want 2h", d)
	}
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

// TestRemoteMoveReadsAllDayDatesAsDates pins the drift found in production:
// an untouched all-day event in Chicago read as moved to the previous
// evening, and the chore slipped a day earlier on every sync.
func TestRemoteMoveReadsAllDayDatesAsDates(t *testing.T) {
	chicago := mustZone(t, "America/Chicago")
	allDay := occurrenceDue(t, "2027-03-01T00:00", true, domain.StatePlanned)
	timed := occurrenceDue(t, "2027-03-01T07:30", false, domain.StatePlanned)

	for name, tc := range map[string]struct {
		event     google.Event
		occ       dbgen.TaskOccurrence
		wantMoved bool
		want      time.Time
	}{
		"untouched all-day event": {
			google.Event{Start: google.EventTime{Date: "2027-03-01"}}, allDay, false, time.Time{},
		},
		"all-day event dragged to another day": {
			google.Event{Start: google.EventTime{Date: "2027-03-04"}}, allDay, true,
			time.Date(2027, 3, 4, 0, 0, 0, 0, chicago),
		},
		"untouched timed event": {
			google.Event{Start: google.EventTime{DateTime: "2027-03-01T07:30:00-06:00"}}, timed, false, time.Time{},
		},
		"timed event moved an hour": {
			google.Event{Start: google.EventTime{DateTime: "2027-03-01T08:30:00-06:00"}}, timed, true,
			time.Date(2027, 3, 1, 8, 30, 0, 0, chicago),
		},
		"event with no start": {google.Event{}, allDay, false, time.Time{}},
	} {
		got, moved := remoteMove(tc.event, tc.occ)
		if moved != tc.wantMoved {
			t.Errorf("%s: moved = %v, want %v", name, moved, tc.wantMoved)
			continue
		}
		if moved && !got.Equal(tc.want) {
			t.Errorf("%s: start = %s, want %s", name, got, tc.want)
		}
	}
}

// A rolled overdue event sits on today because Upkeepd put it there. Read
// back against the rolled copy, it is not a move, so the real due date stays.
func TestRemoteMoveIgnoresARolledOverdueEvent(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	occ := occurrenceDue(t, "2026-12-01T00:00", true, domain.StateOpen)

	written := rolledToToday(occ, now)
	if _, moved := remoteMove(google.Event{Start: google.EventTime{Date: "2026-12-05"}}, written); moved {
		t.Error("the rolled event read as moved by the user")
	}
}

// A chore that is completed or archived is cancelled on purpose. Restoring it
// because Google holds it as deleted put removed chores back in the calendar.
func TestNeedsRestoreOnlyRevivesLiveChores(t *testing.T) {
	live := google.Event{Status: "confirmed"}
	dropped := google.Event{Status: "cancelled"}
	for name, tc := range map[string]struct {
		want, held google.Event
		restore    bool
	}{
		"live chore, deleted in Google":   {live, dropped, true},
		"live chore, present in Google":   {live, live, false},
		"closed chore, deleted in Google": {dropped, dropped, false},
		"closed chore, present in Google": {dropped, live, false},
	} {
		if got := needsRestore(tc.want, tc.held); got != tc.restore {
			t.Errorf("%s: needsRestore = %v, want %v", name, got, tc.restore)
		}
	}
}
