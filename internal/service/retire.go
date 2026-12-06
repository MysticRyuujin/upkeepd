package service

import (
	"context"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// retire revokes the completion links for an occurrence and leaves a tombstone.
//
// Called whenever an occurrence stops being actionable. This is what makes the
// completion capability revocable: the link lives in a third-party calendar
// that Upkeepd cannot reach into, so the only way to take it back is to stop
// honouring it here.
//
// The tombstone matters for the same reason. The stale event stays in somebody's
// calendar for as long as their provider takes to refresh, which for Google is
// hours. Following the link then gives a clear "no longer valid" page instead
// of a bare 404 that reads as a broken application.
func retire(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, occurrenceID uuid.UUID,
	taskTitle, reason string,
) error {
	if _, err := q.RevokeTokensForOccurrence(ctx, occurrenceID); err != nil {
		return err
	}

	// Detach any provider event from the occurrence and mark it for removal.
	// The mapping is kept rather than deleted: until the provider confirms the
	// event is gone, dropping it would let the next reconciliation see an
	// unowned event and recreate it as an orphan.
	if err := q.TombstoneExternalEvent(ctx, dbgen.TombstoneExternalEventParams{
		HouseholdID:  householdID,
		OccurrenceID: &occurrenceID,
	}); err != nil {
		return err
	}

	return q.CreateTombstone(ctx, dbgen.CreateTombstoneParams{
		OccurrenceID: occurrenceID,
		HouseholdID:  householdID,
		TaskTitle:    taskTitle,
		Reason:       reason,
	})
}

// retireCompleted is retire for a chore that was done rather than dropped.
//
// The links are revoked and the tombstone written exactly as for any other
// retirement, because a completion link must stop working the moment it is
// used. What differs is the provider: the entry is kept and marked done
// instead of deleted, so Google carries the record that the chore happened.
// Google Tasks has a real completed state, and a calendar event is what says
// when the work actually took place.
//
// Only the newest completion per task survives. Keeping every one turns a
// weekly chore into fifty ticked entries a year, which is what made deleting
// them look like the right answer in the first place.
func retireCompleted(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, taskID, occurrenceID uuid.UUID,
	taskTitle string,
) error {
	if _, err := q.RevokeTokensForOccurrence(ctx, occurrenceID); err != nil {
		return err
	}

	kept, err := q.RetainCompletedExternalEvent(ctx, dbgen.RetainCompletedExternalEventParams{
		HouseholdID:  householdID,
		OccurrenceID: &occurrenceID,
	})
	if err != nil {
		return err
	}
	// Nothing was written to a provider for this occurrence, so there is
	// nothing to keep and nothing the sweep should measure itself against.
	if kept > 0 {
		if _, err := q.SupersedeOlderCompletions(ctx, dbgen.SupersedeOlderCompletionsParams{
			HouseholdID:    householdID,
			TaskID:         taskID,
			KeepOccurrence: &occurrenceID,
		}); err != nil {
			return err
		}
	}

	return q.CreateTombstone(ctx, dbgen.CreateTombstoneParams{
		OccurrenceID: occurrenceID,
		HouseholdID:  householdID,
		TaskTitle:    taskTitle,
		Reason:       "completed",
	})
}
