package domain

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/teambition/rrule-go"
)

// ScheduleKind selects how the next due date is computed. It mirrors the
// schedule_kind enum in the database.
type ScheduleKind string

const (
	KindOneTime         ScheduleKind = "one_time"
	KindUnscheduled     ScheduleKind = "unscheduled"
	KindFixed           ScheduleKind = "fixed"
	KindAfterCompletion ScheduleKind = "after_completion"
	KindMeter           ScheduleKind = "meter"
)

// DayShift moves a computed due date off a non-working day.
type DayShift string

const (
	ShiftNone         DayShift = "none"
	ShiftNextBusiness DayShift = "next_business_day"
	ShiftPrevBusiness DayShift = "previous_business_day"
)

// maxForecastDays bounds a meter forecast. Beyond a century the date is noise,
// and the conversion to int would overflow on a slow enough meter.
const maxForecastDays = 365 * 100

// maxScheduleDays bounds every day count a schedule stores. The columns are
// 32-bit, so anything larger truncates on the way to the database and is
// stored as a different schedule, or as a zero the CHECK constraint then
// rejects with a server error.
const maxScheduleDays = 365 * 100

var (
	ErrNoNextDue       = errors.New("schedule has no next due date")
	ErrInvalidSchedule = errors.New("invalid schedule")
)

// maxRRuleLength bounds the rule text. The expansion scans every BY list once
// per candidate day, so its cost grows with the length of the rule.
const maxRRuleLength = 512

// maxRRuleSetPositions bounds BYSETPOS. The library walks to the year 9999
// when a rule never matches, and each position adds a full pass over every
// period on the way.
const maxRRuleSetPositions = 4

var errSubDaily = fmt.Errorf(
	"%w: a repeat more often than daily needs a time of its own, which a schedule cannot carry",
	ErrInvalidSchedule)

func hasTimeParts(opt rrule.ROption) bool {
	return len(opt.Byhour) > 0 || len(opt.Byminute) > 0 || len(opt.Bysecond) > 0
}

// parseFixedRule parses a fixed schedule's RRULE and refuses the shapes a
// schedule cannot carry or cannot expand at a bounded cost.
func parseFixedRule(raw string) (*rrule.RRule, error) {
	if len(raw) > maxRRuleLength {
		return nil, fmt.Errorf("%w: RRULE must not exceed %d characters", ErrInvalidSchedule, maxRRuleLength)
	}
	rule, err := rrule.StrToRRule(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: bad RRULE: %w", ErrInvalidSchedule, err)
	}
	opt := rule.OrigOptions
	// A rule finer than a day cannot be expressed here. LocalTime is the
	// time of day and the rule supplies the dates, so every instant an
	// hourly rule produces within one day collapses onto the same due
	// moment: the projector then cannot advance, materializes almost
	// nothing, and the tick tries to top it up on every pass for ever.
	// Refusing it says so, rather than accepting a schedule that quietly
	// does not work.
	if opt.Freq > rrule.DAILY {
		return nil, errSubDaily
	}
	if len(opt.Bysetpos) > maxRRuleSetPositions {
		return nil, fmt.Errorf("%w: RRULE BYSETPOS must not list more than %d positions",
			ErrInvalidSchedule, maxRRuleSetPositions)
	}
	return rule, nil
}

// MeterCondition triggers a task when a meter advances past Threshold beyond
// its value at the previous completion.
type MeterCondition struct {
	MeterID   string
	Threshold float64
}

// MeterState is what the engine knows about one meter right now.
type MeterState struct {
	MeterID string
	// Current is the latest reading, by observed time rather than entry time.
	Current float64
	// BaseValue is the reading at the previous completion. Thresholds are
	// measured from here, so a service resets the cycle.
	BaseValue float64
	// RatePerDay is the observed average advance. Zero means unknown, and the
	// engine then declines to forecast rather than inventing a date.
	RatePerDay float64
}

// Due reports whether the meter has already passed its threshold.
func (m MeterState) Due(threshold float64) bool {
	return m.Current-m.BaseValue >= threshold
}

// History is the completion and usage context a schedule needs.
type History struct {
	// LastCompletedAt is the performed_at of the most recent completion, not
	// the time it was recorded. A backdated entry must anchor the next due
	// date to when the work actually happened.
	LastCompletedAt time.Time
	// Completed marks a one-time task as finished.
	Completed bool

	// LastSkippedDueAt is the due date of the most recent occurrence that was
	// closed without being done. Whichever of it and LastCompletedAt is later
	// anchors the next occurrence, so a skip advances the schedule instead of
	// re-proposing the same date forever. It is deliberately separate from
	// LastCompletedAt: a skip must never be recorded as work performed.
	LastSkippedDueAt time.Time

	Meters map[string]MeterState
}

// Schedule is one revision of a task's recurrence rule.
type Schedule struct {
	Kind     ScheduleKind
	Location *time.Location

	AllDay bool
	// LocalTime is the wall-clock time of day, ignored when AllDay.
	LocalTime time.Duration

	RRule        string    // KindFixed
	DueOn        time.Time // KindOneTime, or the first KindAfterCompletion date
	IntervalDays int       // KindAfterCompletion

	// WindowDays widens a due instant into a range: "sometime in October".
	WindowDays int
	Shift      DayShift

	// SeasonStart and SeasonEnd bound the active part of the year as "MM-DD".
	// A range that wraps the new year is read as start..Dec then Jan..end.
	SeasonStart string
	SeasonEnd   string

	MeterConditions []MeterCondition
	// MeterIntervalDays adds a time limit alongside the meter thresholds:
	// "5000 km or 180 days, whichever comes first".
	MeterIntervalDays int
}

// Validate reports whether a new or edited schedule is acceptable.
func (s Schedule) Validate() error {
	if err := s.validateStored(); err != nil {
		return err
	}
	if s.Kind == KindFixed {
		rule, err := parseFixedRule(s.RRule)
		if err != nil {
			return err
		}
		// BYHOUR, BYMINUTE, and BYSECOND are a sub-daily repeat spelled on a
		// daily frequency. Refused only here: a rule stored before this check
		// must keep projecting, so nextFixed drops the parts.
		if hasTimeParts(rule.OrigOptions) {
			return errSubDaily
		}
	}
	return nil
}

// validateStored reports whether the schedule is internally consistent.
func (s Schedule) validateStored() error {
	if s.Location == nil {
		return fmt.Errorf("%w: missing timezone", ErrInvalidSchedule)
	}
	if s.LocalTime < 0 || s.LocalTime >= 24*time.Hour {
		return fmt.Errorf("%w: local time must be within one day", ErrInvalidSchedule)
	}
	if s.WindowDays < 0 {
		return fmt.Errorf("%w: window days cannot be negative", ErrInvalidSchedule)
	}
	if s.WindowDays > maxScheduleDays {
		return fmt.Errorf("%w: window days must not exceed %d", ErrInvalidSchedule, maxScheduleDays)
	}
	// Checked for every kind, not only the two that read them. The revision
	// row stores whichever interval is positive whatever the kind is, so an
	// out-of-range value on an unrelated kind still reaches a 32-bit column.
	if s.IntervalDays > maxScheduleDays {
		return fmt.Errorf("%w: interval must not exceed %d days", ErrInvalidSchedule, maxScheduleDays)
	}
	if s.MeterIntervalDays > maxScheduleDays {
		return fmt.Errorf("%w: meter interval must not exceed %d days", ErrInvalidSchedule, maxScheduleDays)
	}
	switch s.Shift {
	case "", ShiftNone, ShiftNextBusiness, ShiftPrevBusiness:
	default:
		return fmt.Errorf("%w: unknown day shift %q", ErrInvalidSchedule, s.Shift)
	}
	switch s.Kind {
	case KindFixed:
		if s.RRule == "" {
			return fmt.Errorf("%w: fixed schedule needs an RRULE", ErrInvalidSchedule)
		}
		if _, err := parseFixedRule(s.RRule); err != nil {
			return err
		}
	case KindOneTime:
		if s.DueOn.IsZero() {
			return fmt.Errorf("%w: one-time schedule needs a date", ErrInvalidSchedule)
		}
	case KindAfterCompletion:
		if s.IntervalDays <= 0 {
			return fmt.Errorf("%w: interval must be positive", ErrInvalidSchedule)
		}
	case KindMeter:
		if len(s.MeterConditions) == 0 {
			return fmt.Errorf("%w: meter schedule needs a threshold", ErrInvalidSchedule)
		}
		if s.MeterIntervalDays < 0 {
			return fmt.Errorf("%w: meter interval cannot be negative", ErrInvalidSchedule)
		}
		seen := make(map[string]struct{}, len(s.MeterConditions))
		for _, condition := range s.MeterConditions {
			if strings.TrimSpace(condition.MeterID) == "" {
				return fmt.Errorf("%w: meter condition needs a meter", ErrInvalidSchedule)
			}
			if condition.Threshold <= 0 || math.IsNaN(condition.Threshold) || math.IsInf(condition.Threshold, 0) {
				return fmt.Errorf("%w: meter threshold must be positive and finite", ErrInvalidSchedule)
			}
			if _, ok := seen[condition.MeterID]; ok {
				return fmt.Errorf("%w: meter condition is duplicated", ErrInvalidSchedule)
			}
			seen[condition.MeterID] = struct{}{}
		}
	case KindUnscheduled:
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidSchedule, s.Kind)
	}
	if (s.SeasonStart == "") != (s.SeasonEnd == "") {
		return fmt.Errorf("%w: season needs both ends", ErrInvalidSchedule)
	}
	if s.SeasonStart != "" {
		if _, err := parseMonthDay(s.SeasonStart); err != nil {
			return err
		}
		if _, err := parseMonthDay(s.SeasonEnd); err != nil {
			return err
		}
	}
	return nil
}

// NextDue computes the next due instant after the given point.
//
// The three kinds differ in what they can know. A fixed schedule is a pure
// function of the calendar. An after-completion schedule depends on when the
// work was actually done, so only one occurrence ahead is knowable. A meter
// schedule additionally depends on usage nobody has recorded yet, so its
// result is a forecast and callers must label it as such.
func NextDue(s Schedule, h History, after time.Time) (time.Time, error) {
	if err := s.validateStored(); err != nil {
		return time.Time{}, err
	}

	var due time.Time
	var err error
	switch s.Kind {
	case KindUnscheduled:
		return time.Time{}, ErrNoNextDue
	case KindOneTime:
		due, err = nextOneTime(s, h)
	case KindFixed:
		due, err = nextFixed(s, after)
	case KindAfterCompletion:
		due, err = nextAfterCompletion(s, h, after)
	case KindMeter:
		due, err = nextMeter(s, h, after)
	}
	if err != nil {
		return time.Time{}, err
	}

	if s.Kind != KindFixed {
		if due, err = applySeason(s, due); err != nil {
			return time.Time{}, err
		}
	}
	return applyShift(s, due), nil
}

func nextOneTime(s Schedule, h History) (time.Time, error) {
	// Skipped counts as closed here, not only completed. A one-time task has
	// exactly one date, so re-proposing it after a dismissal would make the
	// skip do nothing at all.
	if h.Completed || !h.LastSkippedDueAt.IsZero() {
		return time.Time{}, ErrNoNextDue
	}
	y, m, d := s.DueOn.Date()
	return resolveLocal(y, m, d, s.LocalTime, s.Location), nil
}

func nextFixed(s Schedule, after time.Time) (time.Time, error) {
	rule, err := parseFixedRule(s.RRule)
	if err != nil {
		return time.Time{}, err
	}
	// Expand in the schedule's zone: "every Tuesday at 09:00" is wall-clock,
	// so expanding in UTC would drift by an hour across a DST boundary.
	dtstart := rule.OrigOptions.Dtstart
	if dtstart.IsZero() {
		dtstart = time.Date(1970, time.January, 1, 0, 0, 0, 0, s.Location)
	}
	// LocalTime is the time of day and the rule supplies only dates, so the
	// time parts of a stored rule change no due date. Left in, the expansion
	// walks every instant they name from DTSTART.
	rule.OrigOptions.Byhour = nil
	rule.OrigOptions.Byminute = nil
	rule.OrigOptions.Bysecond = nil
	rule.DTStart(dtstart)

	localAfter := after.In(s.Location)
	y, m, d := localAfter.Date()
	probe := time.Date(y, m, d, 0, 0, 0, 0, s.Location).Add(-time.Nanosecond)

	for range 3 {
		next := rule.After(probe, false)
		if next.IsZero() {
			return time.Time{}, ErrNoNextDue
		}
		y, m, d := next.In(s.Location).Date()
		due := resolveLocal(y, m, d, s.LocalTime, s.Location)
		if !due.After(after) {
			probe = next
			continue
		}
		active, err := inActiveSeason(s, due)
		if err != nil {
			return time.Time{}, err
		}
		if active {
			return due, nil
		}
		opening, err := applySeason(s, due)
		if err != nil {
			return time.Time{}, err
		}
		oy, om, od := opening.In(s.Location).Date()
		probe = time.Date(oy, om, od, 0, 0, 0, 0, s.Location).Add(-time.Nanosecond)
	}
	return time.Time{}, ErrNoNextDue
}

func nextAfterCompletion(s Schedule, h History, after time.Time) (time.Time, error) {
	// The later of the two, not the completion alone. A skip closes an
	// occurrence without recording work, so it still has to move the schedule
	// on; anchoring on the completion alone would re-propose the date just
	// skipped for as long as the task has ever been completed once. The skip
	// anchors on the due date the user already saw rather than on the moment
	// they happened to press the button.
	anchor := h.LastCompletedAt
	if h.LastSkippedDueAt.After(anchor) {
		anchor = h.LastSkippedDueAt
	}
	if anchor.IsZero() {
		if !s.DueOn.IsZero() {
			y, m, d := s.DueOn.Date()
			return resolveLocal(y, m, d, s.LocalTime, s.Location), nil
		}
		return after, nil
	}
	local := anchor.In(s.Location)
	y, m, d := local.Date()
	// AddDate on the calendar date, not 24h arithmetic, so an interval that
	// crosses a DST boundary still lands at the same wall-clock time.
	target := time.Date(y, m, d, 0, 0, 0, 0, s.Location).AddDate(0, 0, s.IntervalDays)
	ty, tm, td := target.Date()
	return resolveLocal(ty, tm, td, s.LocalTime, s.Location), nil
}

func nextMeter(s Schedule, h History, after time.Time) (time.Time, error) {
	// Already past a threshold: due now, no forecasting needed.
	for _, c := range s.MeterConditions {
		if state, ok := h.Meters[c.MeterID]; ok && state.Due(c.Threshold) {
			return after, nil
		}
	}

	var best time.Time
	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if best.IsZero() || t.Before(best) {
			best = t
		}
	}

	if s.MeterIntervalDays > 0 {
		fallbackHistory := h
		if fallbackHistory.LastCompletedAt.IsZero() && fallbackHistory.LastSkippedDueAt.IsZero() {
			fallbackHistory.LastCompletedAt = after
		}
		timed, err := nextAfterCompletion(Schedule{
			Kind:         KindAfterCompletion,
			Location:     s.Location,
			LocalTime:    s.LocalTime,
			IntervalDays: s.MeterIntervalDays,
		}, fallbackHistory, after)
		if err != nil {
			return time.Time{}, err
		}
		consider(timed)
	}

	for _, c := range s.MeterConditions {
		state, ok := h.Meters[c.MeterID]
		if !ok || state.RatePerDay <= 0 {
			// No usage history means no honest forecast. Skip rather than
			// guess; the threshold still fires the moment a reading crosses.
			continue
		}
		remaining := c.Threshold - (state.Current - state.BaseValue)
		days := math.Ceil(remaining / state.RatePerDay)
		if days < 0 {
			days = 0
		}
		if days > maxForecastDays {
			// Slow enough that the date carries no information, and the
			// conversion to int below would overflow and land on an arbitrary
			// calendar date. Decline to forecast; the threshold still fires
			// the moment a reading crosses it.
			continue
		}
		local := after.In(s.Location)
		y, m, d := local.Date()
		target := time.Date(y, m, d, 0, 0, 0, 0, s.Location).AddDate(0, 0, int(days))
		ty, tm, td := target.Date()
		consider(resolveLocal(ty, tm, td, s.LocalTime, s.Location))
	}

	if best.IsZero() {
		return time.Time{}, ErrNoNextDue
	}
	return best, nil
}

// resolveLocal builds an instant from a wall-clock date and time in loc.
//
// DST policy, fixed here so every caller behaves the same:
//   - A time inside a spring-forward gap does not exist. It shifts forward by
//     the length of the gap, which is what RFC 5545 implementations do.
//   - A time repeated by a fall-back overlap resolves to the first, earlier
//     occurrence.
//
// Both follow from Go's normalization in time.Date; the tests pin them so a
// future refactor cannot change the behavior silently.
// resolveLocal places a wall-clock time on a calendar date.
//
// It builds the clock reading directly rather than adding to local midnight.
// Add is absolute-duration arithmetic: on the day the clocks go back that day
// has 25 hours, so midnight plus nine lands at 08:00, and on the day they go
// forward it lands at 10:00. A chore set for nine o'clock has to fire at nine
// o'clock on every day of the year.
//
// time.Date normalizes the two awkward cases the same way the standard library
// does everywhere else: a reading inside the spring-forward gap resolves
// forward, and an ambiguous autumn reading takes the first of its two
// instants. LocalTime is validated below one day, so the offset always splits
// into a real clock reading.
func resolveLocal(y int, m time.Month, d int, offset time.Duration, loc *time.Location) time.Time {
	hour := int(offset / time.Hour)
	minute := int(offset % time.Hour / time.Minute)
	second := int(offset % time.Minute / time.Second)
	at := time.Date(y, m, d, hour, minute, second, 0, loc)

	// An ambiguous autumn reading happens twice, and time.Date returns the
	// first, which is the earlier of the two and the one to use.
	//
	// A spring reading inside the gap never happens at all, and time.Date
	// resolves it backwards: asking for 02:30 on a day that jumps 02:00 to
	// 03:00 gives 01:30, an hour before the intended time. Push it forward by
	// however much it fell short, which lands on the first instant after the
	// gap. A chore is late rather than early, and it stays on its own day.
	got := time.Duration(at.Hour())*time.Hour +
		time.Duration(at.Minute())*time.Minute +
		time.Duration(at.Second())*time.Second
	if got < offset {
		at = at.Add(offset - got)
	}
	return at
}

// WindowEnd returns the end of the due window. An all-day task stays on time
// through its full due date.
func (s Schedule) WindowEnd(due time.Time) time.Time {
	windowDays := s.WindowDays
	if s.AllDay {
		windowDays++
	}
	if windowDays <= 0 {
		return time.Time{}
	}
	local := due.In(s.Location)
	y, m, d := local.Date()
	end := time.Date(y, m, d, 0, 0, 0, 0, s.Location).AddDate(0, 0, windowDays)
	ey, em, ed := end.Date()
	return resolveLocal(ey, em, ed, s.LocalTime, s.Location)
}

func applyShift(s Schedule, due time.Time) time.Time {
	// Match on the shifting values rather than on ShiftNone: the zero value of
	// DayShift is the empty string, so testing for "none" would treat every
	// schedule that never set the field as one that shifts off weekends.
	var step int
	switch s.Shift {
	case ShiftNextBusiness:
		step = 1
	case ShiftPrevBusiness:
		step = -1
	default:
		return due
	}
	if due.IsZero() {
		return due
	}
	// Bounded: a run of non-working days cannot exceed a week here, and a
	// loop with no bound would hang on a malformed calendar.
	for range 7 {
		switch due.In(s.Location).Weekday() {
		case time.Saturday, time.Sunday:
			due = due.AddDate(0, 0, step)
		default:
			return due
		}
	}
	return due
}

// applySeason pushes a due date to the start of the next active season when
// it lands outside the configured range.
func applySeason(s Schedule, due time.Time) (time.Time, error) {
	if s.SeasonStart == "" || due.IsZero() {
		return due, nil
	}
	start, err := parseMonthDay(s.SeasonStart)
	if err != nil {
		return time.Time{}, err
	}
	end, err := parseMonthDay(s.SeasonEnd)
	if err != nil {
		return time.Time{}, err
	}

	local := due.In(s.Location)
	cur := monthDay{local.Month(), local.Day()}
	if inSeason(cur, start, end) {
		return due, nil
	}

	// Move to the season opening, this year or next. resolveLocal rather than
	// adding to midnight: the opening can land on a clock-change day, and a
	// nine o'clock chore has to stay at nine o'clock.
	year := local.Year()
	opening := resolveLocal(year, start.month, start.day, s.LocalTime, s.Location)
	if opening.Before(local) {
		opening = resolveLocal(year+1, start.month, start.day, s.LocalTime, s.Location)
	}
	return opening, nil
}

func inActiveSeason(s Schedule, due time.Time) (bool, error) {
	if s.SeasonStart == "" {
		return true, nil
	}
	start, err := parseMonthDay(s.SeasonStart)
	if err != nil {
		return false, err
	}
	end, err := parseMonthDay(s.SeasonEnd)
	if err != nil {
		return false, err
	}
	local := due.In(s.Location)
	return inSeason(monthDay{local.Month(), local.Day()}, start, end), nil
}

type monthDay struct {
	month time.Month
	day   int
}

func (m monthDay) before(o monthDay) bool {
	if m.month != o.month {
		return m.month < o.month
	}
	return m.day < o.day
}

func inSeason(cur, start, end monthDay) bool {
	if start.before(end) || start == end {
		return !cur.before(start) && !end.before(cur)
	}
	// Wraps the new year: active from start to December, and January to end.
	return !cur.before(start) || !end.before(cur)
}

func parseMonthDay(s string) (monthDay, error) {
	t, err := time.Parse("01-02", s)
	if err != nil {
		return monthDay{}, fmt.Errorf("%w: bad season bound %q", ErrInvalidSchedule, s)
	}
	return monthDay{t.Month(), t.Day()}, nil
}
