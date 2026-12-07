package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func mustTime(t *testing.T, layout, value string, loc *time.Location) time.Time {
	t.Helper()
	got, err := time.ParseInLocation(layout, value, loc)
	if err != nil {
		t.Fatalf("ParseInLocation(%q): %v", value, err)
	}
	return got
}

const nineAM = 9 * time.Hour

func TestFixedWeeklyKeepsWallClockAcrossDST(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	s := Schedule{
		Kind:      KindFixed,
		Location:  chicago,
		LocalTime: nineAM,
		RRule:     "FREQ=WEEKLY;BYDAY=TU",
	}

	// US DST began 2026-03-08. The due time must stay at 09:00 local across
	// that boundary, which moves its UTC instant by an hour.
	before := mustTime(t, "2006-01-02 15:04", "2026-03-03 09:00", chicago)
	next, err := NextDue(s, History{}, before)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}

	got := next.In(chicago)
	if h, m := got.Hour(), got.Minute(); h != 9 || m != 0 {
		t.Errorf("local time = %02d:%02d, want 09:00", h, m)
	}
	if got.Weekday() != time.Tuesday {
		t.Errorf("weekday = %s, want Tuesday", got.Weekday())
	}
	if !got.After(before) {
		t.Errorf("next %s is not after %s", got, before)
	}
	// The UTC offset must actually have changed, or this test proves nothing.
	_, beforeOff := before.Zone()
	_, afterOff := got.Zone()
	if beforeOff == afterOff {
		t.Skip("no DST transition between the two dates; test needs new anchors")
	}
}

func TestFixedScheduleIncludesTodayBeforeLocalTime(t *testing.T) {
	s := Schedule{
		Kind:      KindFixed,
		Location:  time.UTC,
		LocalTime: nineAM,
		RRule:     "FREQ=WEEKLY;BYDAY=TU",
	}
	after := time.Date(2026, time.September, 1, 8, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	want := time.Date(2026, time.September, 1, 9, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("next = %s, want %s", next, want)
	}
}

func TestFixedScheduleSkipsDatesOutsideSeason(t *testing.T) {
	s := Schedule{
		Kind:        KindFixed,
		Location:    time.UTC,
		LocalTime:   nineAM,
		RRule:       "FREQ=WEEKLY;BYDAY=TU",
		SeasonStart: "04-01",
		SeasonEnd:   "10-31",
	}
	after := time.Date(2026, time.November, 3, 10, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02 15:04"); got != "2027-04-06 09:00" {
		t.Errorf("next = %s, want the first Tuesday in the next season", got)
	}
}

func TestSpringForwardGapShiftsForward(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	// 02:30 does not exist on 2026-03-08 in Chicago.
	got := resolveLocal(2026, time.March, 8, 2*time.Hour+30*time.Minute, chicago)

	local := got.In(chicago)
	if local.Hour() == 2 {
		t.Errorf("resolved to %s, but 02:30 does not exist that day", local)
	}
	if local.Day() != 8 {
		t.Errorf("resolved to day %d, want to stay on the 8th", local.Day())
	}
	if got, want := local.Format("15:04"), "03:30"; got != want {
		t.Errorf("gap time = %s, want %s (shifted by the gap length)", got, want)
	}
}

func TestFallBackAmbiguousPicksFirst(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	// 01:30 happens twice on 2026-11-01 in Chicago.
	got := resolveLocal(2026, time.November, 1, time.Hour+30*time.Minute, chicago)

	local := got.In(chicago)
	if l := local.Format("15:04"); l != "01:30" {
		t.Fatalf("local = %s, want 01:30", l)
	}
	// The earlier of the two is still on daylight time, offset -0500.
	_, offset := local.Zone()
	if offset != -5*3600 {
		t.Errorf("offset = %d, want -18000 (the first, DST occurrence)", offset)
	}
}

func TestAfterCompletionAnchorsOnActualCompletion(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     chicago,
		LocalTime:    nineAM,
		IntervalDays: 180,
	}

	// Due on the 5th, actually done on the 20th. The next one must be 180
	// days from the 20th, because a late oil change moves the schedule.
	done := mustTime(t, "2006-01-02 15:04", "2026-01-20 16:45", chicago)
	next, err := NextDue(s, History{LastCompletedAt: done}, done)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}

	want := mustTime(t, "2006-01-02 15:04", "2026-07-19 09:00", chicago)
	if !next.Equal(want) {
		t.Errorf("next = %s, want %s", next.In(chicago), want)
	}
}

func TestAfterCompletionNeverDoneIsDueNow(t *testing.T) {
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     time.UTC,
		LocalTime:    nineAM,
		IntervalDays: 90,
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{}, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if !next.Equal(now) {
		t.Errorf("next = %s, want new task due now at %s", next, now)
	}
}

func TestAfterCompletionCrossesDSTAtSameWallClock(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     chicago,
		LocalTime:    nineAM,
		IntervalDays: 30,
	}

	// From standard time into daylight time. 30 calendar days, not 720 hours.
	done := mustTime(t, "2006-01-02 15:04", "2026-02-20 09:00", chicago)
	next, err := NextDue(s, History{LastCompletedAt: done}, done)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.In(chicago).Format("15:04"); got != "09:00" {
		t.Errorf("local time = %s, want 09:00 after crossing DST", got)
	}
}

func TestLeapDayInterval(t *testing.T) {
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     time.UTC,
		LocalTime:    nineAM,
		IntervalDays: 1,
	}
	done := time.Date(2028, time.February, 28, 9, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{LastCompletedAt: done}, done)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02"); got != "2028-02-29" {
		t.Errorf("next = %s, want 2028-02-29 (2028 is a leap year)", got)
	}
}

func TestOneTimeCompletesAndStops(t *testing.T) {
	s := Schedule{
		Kind:      KindOneTime,
		Location:  time.UTC,
		LocalTime: nineAM,
		DueOn:     time.Date(2026, time.October, 4, 0, 0, 0, 0, time.UTC),
	}
	now := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{}, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02 15:04"); got != "2026-10-04 09:00" {
		t.Errorf("next = %s, want 2026-10-04 09:00", got)
	}

	if _, err := NextDue(s, History{Completed: true}, now); !errors.Is(err, ErrNoNextDue) {
		t.Errorf("after completion err = %v, want ErrNoNextDue", err)
	}
}

func TestUnscheduledHasNoDueDate(t *testing.T) {
	s := Schedule{Kind: KindUnscheduled, Location: time.UTC}
	if _, err := NextDue(s, History{}, time.Now()); !errors.Is(err, ErrNoNextDue) {
		t.Errorf("err = %v, want ErrNoNextDue", err)
	}
}

func TestMeterAlreadyPastThresholdIsDueNow(t *testing.T) {
	s := Schedule{
		Kind:            KindMeter,
		Location:        time.UTC,
		LocalTime:       nineAM,
		MeterConditions: []MeterCondition{{MeterID: "odo", Threshold: 5000}},
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	h := History{Meters: map[string]MeterState{
		"odo": {MeterID: "odo", BaseValue: 40000, Current: 45200, RatePerDay: 50},
	}}

	next, err := NextDue(s, h, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if !next.Equal(now) {
		t.Errorf("next = %s, want %s (threshold already crossed)", next, now)
	}
}

func TestMeterForecastsFromUsageRate(t *testing.T) {
	s := Schedule{
		Kind:            KindMeter,
		Location:        time.UTC,
		LocalTime:       nineAM,
		MeterConditions: []MeterCondition{{MeterID: "odo", Threshold: 5000}},
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	// 2000 km used, 3000 to go, 50 per day: 60 days out.
	h := History{Meters: map[string]MeterState{
		"odo": {MeterID: "odo", BaseValue: 40000, Current: 42000, RatePerDay: 50},
	}}

	next, err := NextDue(s, h, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02"); got != "2026-10-31" {
		t.Errorf("next = %s, want 2026-10-31 (60 days out)", got)
	}
}

func TestMeterForecastRoundsUpToThresholdDay(t *testing.T) {
	s := Schedule{
		Kind:            KindMeter,
		Location:        time.UTC,
		LocalTime:       nineAM,
		MeterConditions: []MeterCondition{{MeterID: "odo", Threshold: 100}},
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	h := History{Meters: map[string]MeterState{
		"odo": {MeterID: "odo", Current: 1, RatePerDay: 50},
	}}

	next, err := NextDue(s, h, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02 15:04"); got != "2026-09-03 09:00" {
		t.Errorf("next = %s, want 2026-09-03 09:00", got)
	}
}

func TestScheduleValidationRejectsInvalidModifiers(t *testing.T) {
	base := Schedule{Kind: KindOneTime, Location: time.UTC, DueOn: time.Now()}
	for name, mutate := range map[string]func(*Schedule){
		"negative window": func(s *Schedule) { s.WindowDays = -1 },
		// The schedule columns are 32-bit. A day count past them truncates on
		// the way to the database and stores a schedule nobody asked for.
		"huge window":    func(s *Schedule) { s.WindowDays = 1 << 32 },
		"unknown shift":  func(s *Schedule) { s.Shift = "sideways" },
		"bad local time": func(s *Schedule) { s.LocalTime = 24 * time.Hour },
		"bad season":     func(s *Schedule) { s.SeasonStart, s.SeasonEnd = "02-30", "10-01" },
	} {
		t.Run(name, func(t *testing.T) {
			s := base
			mutate(&s)
			if err := s.Validate(); !errors.Is(err, ErrInvalidSchedule) {
				t.Errorf("Validate error = %v, want ErrInvalidSchedule", err)
			}
		})
	}
}

func TestScheduleValidationRejectsOutsizedIntervals(t *testing.T) {
	for name, s := range map[string]Schedule{
		"after completion": {
			Kind: KindAfterCompletion, Location: time.UTC, IntervalDays: 1 << 32,
		},
		"meter": {
			Kind:              KindMeter,
			Location:          time.UTC,
			MeterConditions:   []MeterCondition{{MeterID: "odo", Threshold: 1}},
			MeterIntervalDays: 1 << 32,
		},
		// The revision row stores whichever interval is positive without
		// consulting the kind, so a kind that never reads one still has to
		// refuse a value the column cannot hold.
		"interval on a kind that ignores it": {
			Kind: KindFixed, Location: time.UTC, RRule: "FREQ=WEEKLY;BYDAY=TU",
			IntervalDays: 1 << 32,
		},
		"meter interval on a kind that ignores it": {
			Kind: KindOneTime, Location: time.UTC, DueOn: time.Now(),
			MeterIntervalDays: 1 << 32,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.Validate(); !errors.Is(err, ErrInvalidSchedule) {
				t.Errorf("Validate error = %v, want ErrInvalidSchedule", err)
			}
		})
	}
}

func TestScheduleValidationRejectsInvalidMeterConditions(t *testing.T) {
	for name, conditions := range map[string][]MeterCondition{
		"missing meter":   {{Threshold: 1}},
		"zero threshold":  {{MeterID: "odo"}},
		"duplicate meter": {{MeterID: "odo", Threshold: 1}, {MeterID: "odo", Threshold: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			s := Schedule{Kind: KindMeter, Location: time.UTC, MeterConditions: conditions}
			if err := s.Validate(); !errors.Is(err, ErrInvalidSchedule) {
				t.Errorf("Validate error = %v, want ErrInvalidSchedule", err)
			}
		})
	}
}

func TestMeterWithoutUsageRateDeclinesToGuess(t *testing.T) {
	s := Schedule{
		Kind:            KindMeter,
		Location:        time.UTC,
		LocalTime:       nineAM,
		MeterConditions: []MeterCondition{{MeterID: "odo", Threshold: 5000}},
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	h := History{Meters: map[string]MeterState{
		"odo": {MeterID: "odo", BaseValue: 40000, Current: 41000, RatePerDay: 0},
	}}

	// An invented date is worse than none: it would show a confident forecast
	// built on no evidence.
	if _, err := NextDue(s, h, now); !errors.Is(err, ErrNoNextDue) {
		t.Errorf("err = %v, want ErrNoNextDue with no usage history", err)
	}
}

func TestNewMeterScheduleUsesItsTimeLimit(t *testing.T) {
	s := Schedule{
		Kind:              KindMeter,
		Location:          time.UTC,
		LocalTime:         nineAM,
		MeterConditions:   []MeterCondition{{MeterID: "odo", Threshold: 5000}},
		MeterIntervalDays: 180,
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{}, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02"); got != "2027-02-28" {
		t.Errorf("next = %s, want 2027-02-28", got)
	}
}

func TestMeterTakesWhicheverComesFirst(t *testing.T) {
	s := Schedule{
		Kind:              KindMeter,
		Location:          time.UTC,
		LocalTime:         nineAM,
		MeterConditions:   []MeterCondition{{MeterID: "odo", Threshold: 5000}},
		MeterIntervalDays: 180,
	}
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	// Usage puts the meter 60 days out; the time limit is 180. Take 60.
	h := History{
		LastCompletedAt: now,
		Meters: map[string]MeterState{
			"odo": {MeterID: "odo", BaseValue: 40000, Current: 42000, RatePerDay: 50},
		},
	}

	next, err := NextDue(s, h, now)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02"); got != "2026-10-31" {
		t.Errorf("next = %s, want the meter date 2026-10-31", got)
	}
}

func TestBusinessDayShift(t *testing.T) {
	s := Schedule{
		Kind:      KindOneTime,
		Location:  time.UTC,
		LocalTime: nineAM,
		DueOn:     time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC), // Saturday
		Shift:     ShiftNextBusiness,
	}

	next, err := NextDue(s, History{}, time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Weekday(); got != time.Monday {
		t.Errorf("weekday = %s, want Monday", got)
	}
	if got := next.Format("2006-01-02"); got != "2026-10-05" {
		t.Errorf("next = %s, want 2026-10-05", got)
	}
}

func TestSeasonalPushesToSeasonOpening(t *testing.T) {
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     time.UTC,
		LocalTime:    nineAM,
		IntervalDays: 30,
		SeasonStart:  "04-01",
		SeasonEnd:    "10-31",
	}
	// Mowing done in late October; 30 days later is out of season.
	done := time.Date(2026, time.October, 20, 9, 0, 0, 0, time.UTC)

	next, err := NextDue(s, History{LastCompletedAt: done}, done)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := next.Format("2006-01-02"); got != "2027-04-01" {
		t.Errorf("next = %s, want 2027-04-01 (next season opening)", got)
	}
}

func TestSeasonWrappingNewYear(t *testing.T) {
	for name, tc := range map[string]struct {
		cur  monthDay
		want bool
	}{
		"December in season": {monthDay{time.December, 15}, true},
		"January in season":  {monthDay{time.January, 15}, true},
		"June out of season": {monthDay{time.June, 15}, false},
	} {
		t.Run(name, func(t *testing.T) {
			// A heating-system season: November through March.
			start, end := monthDay{time.November, 1}, monthDay{time.March, 31}
			if got := inSeason(tc.cur, start, end); got != tc.want {
				t.Errorf("inSeason(%v) = %v, want %v", tc.cur, got, tc.want)
			}
		})
	}
}

func TestWindowEnd(t *testing.T) {
	s := Schedule{Location: time.UTC, LocalTime: nineAM, WindowDays: 30}
	due := time.Date(2026, time.October, 1, 9, 0, 0, 0, time.UTC)

	end := s.WindowEnd(due)
	if got := end.Format("2006-01-02 15:04"); got != "2026-10-31 09:00" {
		t.Errorf("window end = %s, want 2026-10-31 09:00", got)
	}

	noWindow := Schedule{Location: time.UTC}
	if got := noWindow.WindowEnd(due); !got.IsZero() {
		t.Errorf("window end = %s, want zero when no window is set", got)
	}
}

func TestAllDayWindowEndsAfterTheDueDate(t *testing.T) {
	due := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	s := Schedule{Location: time.UTC, AllDay: true}

	end := s.WindowEnd(due)
	if got := end.Format("2006-01-02 15:04"); got != "2026-10-02 00:00" {
		t.Errorf("window end = %s, want 2026-10-02 00:00", got)
	}
}

func TestAfterCompletionUsesFirstDueDate(t *testing.T) {
	dueOn := time.Date(2026, time.October, 12, 0, 0, 0, 0, time.UTC)
	s := Schedule{
		Kind: KindAfterCompletion, Location: time.UTC, AllDay: true,
		DueOn: dueOn, IntervalDays: 90,
	}

	due, err := NextDue(s, History{}, time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if !due.Equal(dueOn) {
		t.Errorf("next due = %s, want %s", due, dueOn)
	}
}

func TestValidateRejectsIncompleteSchedules(t *testing.T) {
	for name, s := range map[string]Schedule{
		"fixed without rrule":     {Kind: KindFixed, Location: time.UTC},
		"fixed with bad rrule":    {Kind: KindFixed, Location: time.UTC, RRule: "FREQ=NONSENSE"},
		"one-time without date":   {Kind: KindOneTime, Location: time.UTC},
		"after-completion zero":   {Kind: KindAfterCompletion, Location: time.UTC},
		"meter without condition": {Kind: KindMeter, Location: time.UTC},
		"missing timezone":        {Kind: KindFixed, RRule: "FREQ=DAILY"},
		"unknown kind":            {Kind: "weekly-ish", Location: time.UTC},
		"half a season":           {Kind: KindUnscheduled, Location: time.UTC, SeasonStart: "04-01"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := s.Validate(); err == nil {
				t.Error("Validate accepted an invalid schedule")
			}
		})
	}
}

// The ordinary hours on a transition day, which are neither ambiguous nor in
// the gap. Nine o'clock has to be nine o'clock on all 365 days: adding the
// local time to midnight as a duration lands an hour out on the two days a
// year that are 23 or 25 hours long.
func TestTransitionDaysKeepTheWallClock(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")

	for name, day := range map[string]struct {
		y int
		m time.Month
		d int
	}{
		"clocks go back":    {2026, time.November, 1},
		"clocks go forward": {2026, time.March, 8},
	} {
		t.Run(name, func(t *testing.T) {
			got := resolveLocal(day.y, day.m, day.d, 9*time.Hour, chicago).In(chicago)
			if reading := got.Format("15:04"); reading != "09:00" {
				t.Errorf("time = %s, want 09:00 on %s", got.Format(time.RFC3339), name)
			}
			if got.Day() != day.d {
				t.Errorf("moved to day %d, want to stay on %d", got.Day(), day.d)
			}
		})
	}
}

// The same day through the whole scheduler, not just the helper: a weekly
// chore must not drift an hour when its due date lands on a transition.
func TestFixedScheduleHoldsItsHourAcrossTransitions(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	s := Schedule{
		Kind:      KindFixed,
		Location:  chicago,
		LocalTime: 9 * time.Hour,
		// Sundays, which is when the US changes its clocks.
		RRule: "FREQ=WEEKLY;BYDAY=SU",
	}

	// The Sunday before the autumn change, so the next one is the change.
	after := time.Date(2026, time.October, 26, 12, 0, 0, 0, chicago)
	due, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := due.In(chicago).Format("2006-01-02 15:04"); got != "2026-11-01 09:00" {
		t.Errorf("autumn = %s, want 2026-11-01 09:00", got)
	}

	after = time.Date(2026, time.March, 2, 12, 0, 0, 0, chicago)
	due, err = NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if got := due.In(chicago).Format("2006-01-02 15:04"); got != "2026-03-08 09:00" {
		t.Errorf("spring = %s, want 2026-03-08 09:00", got)
	}
}

func TestSeasonOpeningKeepsWallClockAcrossDST(t *testing.T) {
	newYork := mustLoad(t, "America/New_York")

	// The season opens on 8 March. In 2026 that is the day the clocks go
	// forward, so adding nine hours to local midnight lands at ten.
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     newYork,
		LocalTime:    nineAM,
		IntervalDays: 30,
		SeasonStart:  "03-08",
		SeasonEnd:    "10-31",
	}
	h := History{LastCompletedAt: mustTime(t, "2006-01-02 15:04", "2025-12-01 12:00", newYork)}

	got, err := NextDue(s, h, mustTime(t, "2006-01-02 15:04", "2025-12-01 12:00", newYork))
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	want := mustTime(t, "2006-01-02 15:04", "2026-03-08 09:00", newYork)
	if !got.Equal(want) {
		t.Errorf("season opening = %s, want %s", got.In(newYork), want)
	}
}

func TestSkipAfterCompletionMovesTheScheduleOn(t *testing.T) {
	utc := time.UTC
	s := Schedule{
		Kind:         KindAfterCompletion,
		Location:     utc,
		LocalTime:    nineAM,
		IntervalDays: 30,
	}

	// Completed on 1 January, so 31 January came due and was skipped. The
	// skip has to advance the schedule; anchoring on the completion alone
	// would propose 31 January again, for ever.
	h := History{
		LastCompletedAt:  mustTime(t, "2006-01-02 15:04", "2026-01-01 09:00", utc),
		Completed:        true,
		LastSkippedDueAt: mustTime(t, "2006-01-02 15:04", "2026-01-31 09:00", utc),
	}

	got, err := NextDue(s, h, mustTime(t, "2006-01-02 15:04", "2026-01-31 10:00", utc))
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	want := mustTime(t, "2006-01-02 15:04", "2026-03-02 09:00", utc)
	if !got.Equal(want) {
		t.Errorf("after a skip = %s, want %s", got, want)
	}
}

func TestMeterForecastDeclinesWhenTheDateIsCenturiesOut(t *testing.T) {
	utc := time.UTC
	s := Schedule{
		Kind:      KindMeter,
		Location:  utc,
		LocalTime: nineAM,
		MeterConditions: []MeterCondition{
			{MeterID: "m", Threshold: 1e12},
		},
	}
	h := History{Meters: map[string]MeterState{
		// A threshold this far off at this rate is millions of years away, and
		// converting the day count overflows an int.
		"m": {MeterID: "m", Current: 0, BaseValue: 0, RatePerDay: 0.001},
	}}

	_, err := NextDue(s, h, mustTime(t, "2006-01-02 15:04", "2026-01-01 09:00", utc))
	if !errors.Is(err, ErrNoNextDue) {
		t.Errorf("NextDue error = %v, want ErrNoNextDue", err)
	}
}

func TestSkippedOneTimeTaskDoesNotComeBack(t *testing.T) {
	utc := time.UTC
	s := Schedule{
		Kind:      KindOneTime,
		Location:  utc,
		LocalTime: nineAM,
		DueOn:     mustTime(t, "2006-01-02", "2026-02-01", utc),
	}
	h := History{LastSkippedDueAt: mustTime(t, "2006-01-02 15:04", "2026-02-01 09:00", utc)}

	if _, err := NextDue(s, h, mustTime(t, "2006-01-02 15:04", "2026-02-01 10:00", utc)); !errors.Is(err, ErrNoNextDue) {
		t.Errorf("NextDue after a skip = %v, want ErrNoNextDue", err)
	}
}

func TestValidateRefusesRulesItCannotCarry(t *testing.T) {
	for name, rule := range map[string]string{
		"BYHOUR":   "FREQ=DAILY;BYHOUR=0,6,12,18",
		"BYMINUTE": "FREQ=DAILY;BYMINUTE=0,30",
		"BYSECOND": "FREQ=WEEKLY;BYSECOND=0",
		"too long": "FREQ=DAILY;BYMONTHDAY=" + strings.TrimSuffix(strings.Repeat("31,", 200), ","),
		"BYSETPOS": "FREQ=DAILY;BYSETPOS=2,3,4,5,6",
	} {
		t.Run(name, func(t *testing.T) {
			s := Schedule{Kind: KindFixed, Location: time.UTC, RRule: rule}
			if err := s.Validate(); !errors.Is(err, ErrInvalidSchedule) {
				t.Errorf("Validate = %v, want ErrInvalidSchedule", err)
			}
		})
	}
}

// A rule saved before Validate refused the time parts must keep its dates:
// completing an occurrence reprojects the task, and a refusal there rolls the
// completion back.
func TestStoredRuleWithTimePartsKeepsItsDates(t *testing.T) {
	chicago := mustLoad(t, "America/Chicago")
	after := mustTime(t, "2006-01-02 15:04", "2026-10-28 12:00", chicago)

	dues := func(rule string) []string {
		t.Helper()
		s := Schedule{Kind: KindFixed, Location: chicago, LocalTime: nineAM, RRule: rule}
		var out []string
		cursor := after
		for range 12 {
			start := time.Now()
			due, err := NextDue(s, History{}, cursor)
			if err != nil {
				t.Fatalf("NextDue(%q) = %v", rule, err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Fatalf("NextDue(%q) took %s", rule, took)
			}
			out = append(out, due.Format(time.RFC3339))
			cursor = due
		}
		return out
	}

	for name, c := range map[string]struct{ stored, plain string }{
		"daily":           {"FREQ=DAILY;BYHOUR=7", "FREQ=DAILY"},
		"daily, late":     {"FREQ=DAILY;BYHOUR=23;BYMINUTE=59;BYSECOND=59", "FREQ=DAILY"},
		"weekly":          {"FREQ=WEEKLY;BYDAY=TU;BYHOUR=7;BYMINUTE=30", "FREQ=WEEKLY;BYDAY=TU"},
		"every other day": {"FREQ=DAILY;INTERVAL=2;BYHOUR=6", "FREQ=DAILY;INTERVAL=2"},
		"dense": {
			"FREQ=DAILY;BYHOUR=0,1,2,3,4,5,6,7,8,9,10,11;BYMINUTE=0,1,2,3,4,5,6,7,8,9;BYSECOND=0,1,2,3,4,5,6,7,8,9",
			"FREQ=DAILY",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, want := dues(c.stored), dues(c.plain)
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("occurrence %d = %s, want %s", i, got[i], want[i])
				}
			}
		})
	}

	// Across the clock change on November 1, at nine each day.
	daily := dues("FREQ=DAILY;BYHOUR=7")
	if daily[0] != "2026-10-29T09:00:00-05:00" || daily[4] != "2026-11-02T09:00:00-06:00" {
		t.Errorf("daily dues = %v", daily[:5])
	}
	weekly := dues("FREQ=WEEKLY;BYDAY=TU;BYHOUR=7;BYMINUTE=30")
	if weekly[0] != "2026-11-03T09:00:00-06:00" || weekly[1] != "2026-11-10T09:00:00-06:00" {
		t.Errorf("weekly dues = %v", weekly[:2])
	}
}

func TestNextFixedRefusesUnboundedRules(t *testing.T) {
	for name, rule := range map[string]string{
		"too long": "FREQ=DAILY;BYMONTHDAY=" + strings.TrimSuffix(strings.Repeat("31,", 200), ","),
		"BYSETPOS": "FREQ=DAILY;BYSETPOS=2,3,4,5,6",
	} {
		t.Run(name, func(t *testing.T) {
			s := Schedule{Kind: KindFixed, Location: time.UTC, RRule: rule}
			if _, err := nextFixed(s, time.Now()); !errors.Is(err, ErrInvalidSchedule) {
				t.Errorf("nextFixed = %v, want ErrInvalidSchedule", err)
			}
		})
	}
}

// Every rule here passes Validate. Some can never match, and the library then
// walks to the year 9999 before it gives up.
func TestFixedRuleExpansionIsBounded(t *testing.T) {
	after := mustTime(t, "2006-01-02 15:04", "2026-12-06 12:00", time.UTC)
	repeat := func(value string) string {
		n := (maxRRuleLength - 40) / (len(value) + 1)
		return strings.TrimSuffix(strings.Repeat(value+",", n), ",")
	}
	for name, rule := range map[string]string{
		"daily":                  "FREQ=DAILY",
		"huge daily interval":    "FREQ=DAILY;INTERVAL=1000000000",
		"huge weekly interval":   "FREQ=WEEKLY;INTERVAL=300000000",
		"huge monthly interval":  "FREQ=MONTHLY;INTERVAL=2000000000",
		"huge yearly interval":   "FREQ=YEARLY;INTERVAL=2000000000",
		"large count":            "FREQ=DAILY;COUNT=1000000",
		"far DTSTART":            "DTSTART:99990101T000000Z\nRRULE:FREQ=DAILY",
		"February 31 yearly":     "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=31",
		"February 30 daily":      "FREQ=DAILY;BYMONTH=2;BYMONTHDAY=30",
		"February 30 weekly":     "FREQ=WEEKLY;BYMONTH=2;BYMONTHDAY=30",
		"week 53 in June":        "FREQ=YEARLY;BYWEEKNO=53;BYMONTH=6",
		"fifth Monday of Feb 31": "FREQ=MONTHLY;BYDAY=5MO;BYMONTH=2;BYMONTHDAY=31",
		"repeated BYMONTHDAY":    "FREQ=DAILY;BYMONTH=2;BYMONTHDAY=" + repeat("31"),
		"BYSETPOS, never":        "FREQ=DAILY;BYSETPOS=2,3,4,5",
	} {
		t.Run(name, func(t *testing.T) {
			s := Schedule{Kind: KindFixed, Location: time.UTC, RRule: rule}
			if err := s.Validate(); err != nil {
				t.Fatalf("Validate = %v", err)
			}
			start := time.Now()
			due, err := NextDue(s, History{}, after)
			took := time.Since(start)
			if err != nil && !errors.Is(err, ErrNoNextDue) {
				t.Errorf("NextDue = %v", err)
			}
			t.Logf("%s: due %s, err %v", took, due.Format(time.DateOnly), err)
			// The race detector makes the walk about ten times slower. The
			// same rules with no bound on BYSETPOS or on the rule length take
			// minutes under it.
			if took > 10*time.Second {
				t.Errorf("NextDue took %s", took)
			}
		})
	}
}

func TestPreviousBusinessDayShiftAdvancesPastTheShiftedDate(t *testing.T) {
	newYork := mustLoad(t, "America/New_York")
	s := Schedule{
		Kind: KindFixed, Location: newYork, LocalTime: nineAM,
		RRule: "FREQ=WEEKLY;BYDAY=SA", Shift: ShiftPrevBusiness,
	}

	// Wednesday. The Saturday instance moves back to Friday the 11th.
	cursor := mustTime(t, "2006-01-02 15:04", "2026-12-09 12:00", newYork)
	want := mustTime(t, "2006-01-02 15:04", "2026-12-11 09:00", newYork)
	for range 4 {
		next, err := NextDue(s, History{}, cursor)
		if err != nil {
			t.Fatalf("NextDue(%s): %v", cursor, err)
		}
		if !next.Equal(want) {
			t.Fatalf("NextDue(%s) = %s, want %s", cursor, next, want)
		}
		cursor = next
		want = want.AddDate(0, 0, 7)
	}

	// An hour after the shifted Friday, with Saturday still ahead: the
	// instance that Friday stood for is past and must not come back.
	after := mustTime(t, "2006-01-02 15:04", "2026-12-11 10:00", newYork)
	next, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if want := mustTime(t, "2006-01-02 15:04", "2026-12-18 09:00", newYork); !next.Equal(want) {
		t.Errorf("NextDue(%s) = %s, want %s", after, next, want)
	}
}

func TestPreviousBusinessDayShiftCollapsesAWeekendOnce(t *testing.T) {
	newYork := mustLoad(t, "America/New_York")
	s := Schedule{
		Kind: KindFixed, Location: newYork, LocalTime: nineAM,
		RRule: "FREQ=DAILY", Shift: ShiftPrevBusiness,
	}

	// Saturday and Sunday both move back to Friday the 11th, which is also an
	// instance of its own. Friday must appear once and Monday must follow.
	cursor := mustTime(t, "2006-01-02 15:04", "2026-12-10 12:00", newYork)
	for _, want := range []string{"2026-12-11 09:00", "2026-12-14 09:00", "2026-12-15 09:00"} {
		next, err := NextDue(s, History{}, cursor)
		if err != nil {
			t.Fatalf("NextDue(%s): %v", cursor, err)
		}
		if !next.Equal(mustTime(t, "2006-01-02 15:04", want, newYork)) {
			t.Fatalf("NextDue(%s) = %s, want %s", cursor, next, want)
		}
		cursor = next
	}
}

func TestNextBusinessDayShiftSeesTheWeekendInstanceBehindIt(t *testing.T) {
	newYork := mustLoad(t, "America/New_York")
	s := Schedule{
		Kind: KindFixed, Location: newYork, LocalTime: nineAM,
		RRule: "FREQ=WEEKLY;BYDAY=SA", Shift: ShiftNextBusiness,
	}

	// Sunday. Saturday's instance is behind, but it is due on Monday.
	after := mustTime(t, "2006-01-02 15:04", "2026-12-13 12:00", newYork)
	next, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if want := mustTime(t, "2006-01-02 15:04", "2026-12-14 09:00", newYork); !next.Equal(want) {
		t.Errorf("NextDue(%s) = %s, want %s", after, next, want)
	}
}

func TestShiftedFixedScheduleTestsTheSeasonOnTheRuleDate(t *testing.T) {
	s := Schedule{
		Kind: KindFixed, Location: time.UTC, LocalTime: nineAM,
		RRule: "FREQ=WEEKLY;BYDAY=SA", Shift: ShiftPrevBusiness,
		SeasonStart: "08-01", SeasonEnd: "10-31",
	}

	// Saturday 2026-08-01 opens the season and moves back to Friday 07-31,
	// outside it. The instance still counts.
	after := time.Date(2026, time.July, 27, 12, 0, 0, 0, time.UTC)
	next, err := NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if want := time.Date(2026, time.July, 31, 9, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Errorf("opening instance = %s, want %s", next, want)
	}

	// Saturday 2026-10-31 closes the season. The one after it is outside, so
	// the next date is the first Saturday of the following season, shifted.
	after = time.Date(2026, time.October, 30, 12, 0, 0, 0, time.UTC)
	next, err = NextDue(s, History{}, after)
	if err != nil {
		t.Fatalf("NextDue: %v", err)
	}
	if want := time.Date(2027, time.August, 6, 9, 0, 0, 0, time.UTC); !next.Equal(want) {
		t.Errorf("instance after the season = %s, want %s", next, want)
	}
}

func TestFixedScheduleAlwaysAdvances(t *testing.T) {
	newYork := mustLoad(t, "America/New_York")
	rules := []string{
		"FREQ=DAILY",
		"FREQ=WEEKLY;BYDAY=SA",
		"FREQ=WEEKLY;BYDAY=SA,SU,MO",
		"FREQ=MONTHLY;BYMONTHDAY=1",
		"FREQ=MONTHLY;BYDAY=-1SU",
	}
	for _, rule := range rules {
		for _, shift := range []DayShift{ShiftNone, ShiftNextBusiness, ShiftPrevBusiness} {
			for _, allDay := range []bool{false, true} {
				s := Schedule{Kind: KindFixed, Location: newYork, RRule: rule, Shift: shift, AllDay: allDay}
				if !allDay {
					s.LocalTime = nineAM
				}
				cursor := mustTime(t, "2006-01-02 15:04", "2026-12-09 12:00", newYork)
				for step := range 60 {
					next, err := NextDue(s, History{}, cursor)
					if err != nil {
						t.Fatalf("%s %s step %d: NextDue(%s): %v", rule, shift, step, cursor, err)
					}
					if !next.After(cursor) {
						t.Fatalf("%s %s step %d: NextDue(%s) = %s, not after it", rule, shift, step, cursor, next)
					}
					if shift != ShiftNone {
						if day := next.In(newYork).Weekday(); day == time.Saturday || day == time.Sunday {
							t.Fatalf("%s %s step %d: %s is a %s", rule, shift, step, next, day)
						}
					}
					cursor = next
				}
			}
		}
	}
}

func TestMidnightGapKeepsTheCalendarDate(t *testing.T) {
	// Both zones start DST at midnight, so 00:00 on that date does not exist.
	for _, tc := range []struct {
		zone  string
		year  int
		month time.Month
		day   int
	}{
		{"America/Santiago", 2026, time.September, 6},
		{"America/Havana", 2026, time.March, 8},
	} {
		loc := mustLoad(t, tc.zone)
		got := resolveLocal(tc.year, tc.month, tc.day, 0, loc)
		if y, m, d := got.Date(); y != tc.year || m != tc.month || d != tc.day {
			t.Errorf("%s: resolveLocal = %s, want it on %04d-%02d-%02d", tc.zone, got, tc.year, tc.month, tc.day)
		}
		if got.Hour() != 1 || got.Minute() != 0 {
			t.Errorf("%s: resolveLocal = %s, want 01:00, the first instant of the day", tc.zone, got)
		}
		// The day before and the day after are ordinary.
		for _, offset := range []int{-1, 1} {
			near := resolveLocal(tc.year, tc.month, tc.day+offset, 0, loc)
			if near.Day() != tc.day+offset || near.Hour() != 0 {
				t.Errorf("%s: resolveLocal(day %+d) = %s, want midnight on that day", tc.zone, offset, near)
			}
		}
	}
}

func TestAllDaySchedulesLandOnTheMidnightGapDate(t *testing.T) {
	santiago := mustLoad(t, "America/Santiago")
	gapDay := func(t *testing.T, label string, got time.Time) {
		t.Helper()
		if y, m, d := got.In(santiago).Date(); y != 2026 || m != time.September || d != 6 {
			t.Errorf("%s = %s, want it on 2026-09-06", label, got)
		}
	}

	after := Schedule{Kind: KindAfterCompletion, Location: santiago, AllDay: true, IntervalDays: 7}
	done := mustTime(t, "2006-01-02 15:04", "2026-08-30 15:00", santiago)
	due, err := NextDue(after, History{LastCompletedAt: done, Completed: true}, done.Add(time.Hour))
	if err != nil {
		t.Fatalf("NextDue after completion: %v", err)
	}
	gapDay(t, "seven days after 08-30", due)

	fixed := Schedule{Kind: KindFixed, Location: santiago, AllDay: true, RRule: "FREQ=WEEKLY;BYDAY=SU"}
	due, err = NextDue(fixed, History{}, mustTime(t, "2006-01-02 15:04", "2026-09-01 12:00", santiago))
	if err != nil {
		t.Fatalf("NextDue fixed: %v", err)
	}
	gapDay(t, "weekly Sunday", due)
	if end := fixed.WindowEnd(due); end.In(santiago).Day() != 7 {
		t.Errorf("WindowEnd = %s, want the start of 09-07", end)
	}

	previous := mustTime(t, "2006-01-02 15:04", "2026-09-05 00:00", santiago)
	if end := fixed.WindowEnd(previous); !end.After(previous) {
		t.Errorf("WindowEnd(%s) = %s, want the all-day window to end after it starts", previous, end)
	} else {
		gapDay(t, "window end of 09-05", end)
	}

	// A Saturday all-day instance shifted forward passes the gap on Sunday.
	shifted := Schedule{
		Kind: KindFixed, Location: santiago, AllDay: true,
		RRule: "FREQ=WEEKLY;BYDAY=SA", Shift: ShiftNextBusiness,
	}
	due, err = NextDue(shifted, History{}, mustTime(t, "2006-01-02 15:04", "2026-09-01 12:00", santiago))
	if err != nil {
		t.Fatalf("NextDue shifted: %v", err)
	}
	if want := mustTime(t, "2006-01-02 15:04", "2026-09-07 00:00", santiago); !due.Equal(want) {
		t.Errorf("shifted Saturday = %s, want %s", due, want)
	}
}
