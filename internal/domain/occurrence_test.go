package domain

import (
	"errors"
	"testing"
	"time"
)

var now = time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)

func TestTransitionTable(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to OccurrenceState
		allowed  bool
	}{
		"planned becomes open":       {StatePlanned, StateOpen, true},
		"open completes":             {StateOpen, StateCompleted, true},
		"open skips":                 {StateOpen, StateSkipped, true},
		"open snoozes":               {StateOpen, StateSnoozed, true},
		"snooze wakes":               {StateSnoozed, StateOpen, true},
		"edit supersedes open":       {StateOpen, StateSuperseded, true},
		"delete cancels planned":     {StatePlanned, StateCancelled, true},
		"completed reopens":          {StateCompleted, StateOpen, true},
		"skipped reopens":            {StateSkipped, StateOpen, true},
		"cancelled is final":         {StateCancelled, StateOpen, false},
		"superseded is final":        {StateSuperseded, StateOpen, false},
		"superseded cannot complete": {StateSuperseded, StateCompleted, false},
		"completed cannot skip":      {StateCompleted, StateSkipped, false},
		"planned snoozes":            {StatePlanned, StateSnoozed, true},
		"unknown source state":       {"nonsense", StateOpen, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := CanTransition(tc.from, tc.to); got != tc.allowed {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", tc.from, tc.to, got, tc.allowed)
			}
		})
	}
}

func TestSupersededIsFinalSoStaleTokensCannotComplete(t *testing.T) {
	// A schedule edit supersedes this occurrence. A completion link printed
	// into a calendar event before the edit must not still resolve to it.
	o := &Occurrence{State: StateSuperseded, DueAt: now}

	err := o.Transition(StateCompleted)
	if err == nil {
		t.Fatal("a superseded occurrence accepted a completion")
	}
	var te *TransitionError
	if !asTransitionError(err, &te) {
		t.Fatalf("error = %T, want *TransitionError", err)
	}
	if o.State != StateSuperseded {
		t.Errorf("state = %s, want it unchanged", o.State)
	}
}

func asTransitionError(err error, target **TransitionError) bool {
	return errors.As(err, target)
}

// A projected occurrence must be snoozeable before it comes due. Occurrences
// are created as planned, so requiring open first would make snooze reachable
// only for things already late.
func TestSnoozeWorksBeforeDue(t *testing.T) {
	o := &Occurrence{State: StatePlanned, DueAt: now.Add(72 * time.Hour)}
	if err := o.Snooze(now.Add(24*time.Hour), now); err != nil {
		t.Errorf("Snooze on a planned occurrence: %v", err)
	}
}

func TestSnoozeDoesNotMoveDueDate(t *testing.T) {
	due := now.Add(-time.Hour)
	o := &Occurrence{State: StateOpen, DueAt: due}

	if err := o.Snooze(now.Add(24*time.Hour), now); err != nil {
		t.Fatalf("Snooze: %v", err)
	}
	// The recurrence anchor must not move: snoozing bin day is not moving it.
	if !o.DueAt.Equal(due) {
		t.Errorf("DueAt = %s, want it unchanged at %s", o.DueAt, due)
	}
	if o.State != StateSnoozed {
		t.Errorf("state = %s, want snoozed", o.State)
	}
}

func TestSnoozeRejectsPastTime(t *testing.T) {
	o := &Occurrence{State: StateOpen, DueAt: now}
	if err := o.Snooze(now.Add(-time.Minute), now); err == nil {
		t.Error("Snooze accepted a time in the past")
	}
}

func TestSnoozedIsNotOverdueUntilSnoozeExpires(t *testing.T) {
	o := &Occurrence{State: StateOpen, DueAt: now.Add(-48 * time.Hour)}
	if err := o.Snooze(now.Add(24*time.Hour), now); err != nil {
		t.Fatalf("Snooze: %v", err)
	}

	if o.Overdue(now) {
		t.Error("a snoozed occurrence is overdue; the user already asked for quiet")
	}
	if o.Actionable(now) {
		t.Error("a snoozed occurrence is in the agenda")
	}
	// Once the snooze lapses it becomes overdue again.
	later := now.Add(25 * time.Hour)
	if !o.Overdue(later) {
		t.Error("an expired snooze did not become overdue again")
	}
}

func TestTransitionClearsSnooze(t *testing.T) {
	o := &Occurrence{State: StateOpen, DueAt: now}
	if err := o.Snooze(now.Add(time.Hour), now); err != nil {
		t.Fatalf("Snooze: %v", err)
	}
	if err := o.Transition(StateCompleted); err != nil {
		t.Fatalf("Transition: %v", err)
	}
	if !o.SnoozedUntil.IsZero() {
		t.Errorf("SnoozedUntil = %s, want cleared on leaving snooze", o.SnoozedUntil)
	}
}

func TestWindowDelaysOverdue(t *testing.T) {
	// "Clean the gutters sometime in October" is not late on the 2nd.
	due := time.Date(2026, time.October, 1, 9, 0, 0, 0, time.UTC)
	o := &Occurrence{
		State:       StateOpen,
		DueAt:       due,
		WindowEndAt: due.AddDate(0, 0, 30),
	}

	if o.Overdue(due.AddDate(0, 0, 2)) {
		t.Error("occurrence is overdue two days into a 30 day window")
	}
	if !o.Overdue(due.AddDate(0, 0, 31)) {
		t.Error("occurrence is not overdue past the end of its window")
	}
}

func TestResolvedStatesAreNeverOverdue(t *testing.T) {
	past := now.Add(-30 * 24 * time.Hour)
	for _, state := range []OccurrenceState{
		StateCompleted, StateSkipped, StateCancelled, StateSuperseded,
	} {
		o := &Occurrence{State: state, DueAt: past}
		if o.Overdue(now) {
			t.Errorf("%s occurrence reported overdue", state)
		}
		if o.Actionable(now) {
			t.Errorf("%s occurrence reported actionable", state)
		}
	}
}

func TestTerminalAndResolved(t *testing.T) {
	// Terminal means no way out. Resolved means no action needed. Completed is
	// resolved but not terminal, because a mistake must be correctable.
	if StateCompleted.IsTerminal() {
		t.Error("completed is terminal; a mistaken completion could not be undone")
	}
	if !StateCompleted.IsResolved() {
		t.Error("completed is not resolved")
	}
	if !StateCancelled.IsTerminal() || !StateSuperseded.IsTerminal() {
		t.Error("cancelled and superseded must be terminal")
	}
	if StateOpen.IsResolved() || StatePlanned.IsResolved() {
		t.Error("open and planned must not be resolved")
	}
}

func TestNotDueBeforeItsTime(t *testing.T) {
	o := &Occurrence{State: StatePlanned, DueAt: now.Add(time.Hour)}
	if o.Due(now) {
		t.Error("occurrence is due an hour early")
	}
	if o.Actionable(now) {
		t.Error("occurrence is actionable an hour early")
	}
	if !o.Due(now.Add(time.Hour)) {
		t.Error("occurrence is not due at its due instant")
	}
}
