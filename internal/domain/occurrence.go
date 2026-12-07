package domain

import (
	"errors"
	"fmt"
	"time"
)

// OccurrenceState is the lifecycle position of one scheduled instance of a
// task. It mirrors the occurrence_state enum in the database.
type OccurrenceState string

const (
	// StatePlanned is projected but not yet actionable.
	StatePlanned OccurrenceState = "planned"
	// StateOpen is due and awaiting action.
	StateOpen OccurrenceState = "open"
	// StateSnoozed suppresses reminders without moving the recurrence anchor.
	StateSnoozed OccurrenceState = "snoozed"

	StateCompleted OccurrenceState = "completed"
	StateSkipped   OccurrenceState = "skipped"
	// StateCancelled is set when the task itself is deleted.
	StateCancelled OccurrenceState = "cancelled"
	// StateSuperseded is set when a schedule edit replaced this projection.
	StateSuperseded OccurrenceState = "superseded"
)

// There is deliberately no StateOverdue. Overdue is a function of due_at and
// the clock, so storing it would need a sweeper to keep rows truthful and
// would let the column drift out of agreement with the timestamp beside it.

// transitions lists the states reachable from each state.
var transitions = map[OccurrenceState][]OccurrenceState{
	StatePlanned: {StateOpen, StateSnoozed, StateCompleted, StateSkipped, StateCancelled, StateSuperseded},
	StateOpen:    {StateSnoozed, StateCompleted, StateSkipped, StateCancelled, StateSuperseded},
	StateSnoozed: {StateOpen, StateCompleted, StateSkipped, StateCancelled, StateSuperseded},

	// Reopening is allowed but audited: a mistaken completion must be
	// correctable, and refusing would push users to delete history instead.
	StateCompleted: {StateOpen},
	StateSkipped:   {StateOpen},

	// Cancelled and superseded are final. A task that comes back gets a fresh
	// occurrence, because an old completion token still points at this row.
	StateCancelled:  nil,
	StateSuperseded: nil,
}

// IsTerminal reports whether s admits no further transitions.
func (s OccurrenceState) IsTerminal() bool { return len(transitions[s]) == 0 }

// IsResolved reports whether the occurrence no longer needs user action.
// Reminders, agenda queries, and calendar projection all use it.
func (s OccurrenceState) IsResolved() bool {
	switch s {
	case StateCompleted, StateSkipped, StateCancelled, StateSuperseded:
		return true
	}
	return false
}

// Valid reports whether s is a known state.
func (s OccurrenceState) Valid() bool {
	_, ok := transitions[s]
	return ok
}

func (s OccurrenceState) String() string { return string(s) }

// TransitionError reports a rejected state change.
type TransitionError struct {
	From, To OccurrenceState
}

func (e *TransitionError) Error() string {
	if !e.From.Valid() {
		return fmt.Sprintf("unknown occurrence state %q", e.From)
	}
	if !e.To.Valid() {
		return fmt.Sprintf("unknown occurrence state %q", e.To)
	}
	return fmt.Sprintf("cannot move occurrence from %s to %s", e.From, e.To)
}

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to OccurrenceState) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Occurrence is one scheduled instance of a task.
type Occurrence struct {
	State        OccurrenceState
	DueAt        time.Time
	WindowEndAt  time.Time // zero when the task is due at an instant
	SnoozedUntil time.Time
}

// Transition moves o to the given state, reporting why if it cannot.
func (o *Occurrence) Transition(to OccurrenceState) error {
	if !CanTransition(o.State, to) {
		return &TransitionError{From: o.State, To: to}
	}
	o.State = to
	if to != StateSnoozed {
		o.SnoozedUntil = time.Time{}
	}
	return nil
}

// ErrSnoozeNotFuture rejects a snooze that would end at once.
var ErrSnoozeNotFuture = errors.New("invalid snooze")

// Snooze suppresses reminders until until. It never changes DueAt, because
// the recurrence anchor must stay where it is: snoozing a bin-day reminder
// does not move bin day. Rescheduling is a separate, explicit operation.
func (o *Occurrence) Snooze(until time.Time, now time.Time) error {
	if !until.After(now) {
		return fmt.Errorf("%w: snooze until %s is not in the future", ErrSnoozeNotFuture, until.Format(time.RFC3339))
	}
	if err := o.Transition(StateSnoozed); err != nil {
		return err
	}
	o.SnoozedUntil = until
	return nil
}

// Due reports whether the occurrence has reached its due instant.
func (o *Occurrence) Due(now time.Time) bool { return !now.Before(o.DueAt) }

// Overdue reports whether the occurrence is past due and still unresolved.
// A snoozed occurrence is not overdue until its snooze expires: the user has
// already acknowledged it and asked to be left alone.
func (o *Occurrence) Overdue(now time.Time) bool {
	if o.State.IsResolved() {
		return false
	}
	if o.State == StateSnoozed && now.Before(o.SnoozedUntil) {
		return false
	}
	deadline := o.DueAt
	if !o.WindowEndAt.IsZero() {
		// "Sometime in October" is not late on the 2nd.
		deadline = o.WindowEndAt
	}
	return now.After(deadline)
}

// Actionable reports whether the occurrence should appear in the agenda now.
func (o *Occurrence) Actionable(now time.Time) bool {
	if o.State.IsResolved() {
		return false
	}
	if o.State == StateSnoozed && now.Before(o.SnoozedUntil) {
		return false
	}
	return o.Due(now)
}
