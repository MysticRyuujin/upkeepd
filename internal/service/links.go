package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// tokenLifetime bounds how long a completion link stays usable.
//
// A link lives in a third-party calendar, outside anyone's control, so it must
// not be valid forever. The window is generous because an event can sit in a
// calendar for months before its day arrives, and a link that expires before
// the task is due would be worse than useless.
const tokenLifetime = 400 * 24 * time.Hour

var (
	// ErrTokenUnknown covers a token that never existed, is malformed, or has
	// been revoked. They are deliberately one error: distinguishing them tells
	// a holder which guesses are getting warmer.
	ErrTokenUnknown = errors.New("this link is not valid")
	// ErrTokenRetired reports a link whose occurrence was superseded,
	// cancelled, or deleted. It is separate from ErrTokenUnknown because the
	// user gets a useful explanation rather than a dead end.
	ErrTokenRetired = errors.New("this link is no longer valid")
)

// Links issues and resolves completion capabilities.
type Links struct {
	db    *store.Pool
	tasks *Tasks
	clock domain.Clock
	// linkKey derives an occurrence's secret. See IssueFor for why the secret
	// is derived rather than drawn at random.
	linkKey []byte
}

func NewLinks(db *store.Pool, tasks *Tasks, clock domain.Clock, instanceSecret []byte) *Links {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Links{
		db:      db,
		tasks:   tasks,
		clock:   clock,
		linkKey: auth.DeriveKey(instanceSecret, "completion-links"),
	}
}

// IssueFor returns the completion secret for an occurrence.
//
// The secret is derived from the instance secret and the occurrence, not drawn
// at random, so the same occurrence always yields the same link. That is the
// only way the link can be stable: only the hash is stored, so a fresh random
// secret could never be recovered on the next render. Without it every feed
// poll minted another live capability for the same chore, one row an hour per
// event for as long as it stayed open, and rewrote the DESCRIPTION each time.
//
// The row is written once and refreshed after that. Refreshed rather than left
// alone because an occurrence can be reopened after being completed, which
// revoked its link; issuing again has to make the link work again, and the
// callers only ask for one on an occurrence that is still actionable.
func (l *Links) IssueFor(
	ctx context.Context,
	q *dbgen.Queries,
	householdID, occurrenceID, revisionID uuid.UUID,
	existing map[uuid.UUID]string,
) (string, error) {
	if secret, ok := existing[occurrenceID]; ok {
		return secret, nil
	}

	secret := l.secretFor(occurrenceID)
	if _, err := q.UpsertCompletionToken(ctx, dbgen.UpsertCompletionTokenParams{
		TokenHash:          auth.HashToken(secret),
		HouseholdID:        householdID,
		OccurrenceID:       occurrenceID,
		ScheduleRevisionID: revisionID,
		ExpiresAt:          pgtype.Timestamptz{Time: l.clock.Now().Add(tokenLifetime), Valid: true},
	}); err != nil {
		return "", fmt.Errorf("create completion token: %w", err)
	}
	existing[occurrenceID] = secret
	return secret, nil
}

// secretFor derives an occurrence's completion secret.
//
// Keyed on the instance secret through DeriveKey, so the value is unguessable
// without it and cannot be carried into any other use of that secret. The
// occurrence id is the only input, which is what makes the link stable across
// renders and across a schedule revision the occurrence survives.
func (l *Links) secretFor(occurrenceID uuid.UUID) string {
	mac := hmac.New(sha256.New, l.linkKey)
	mac.Write(occurrenceID[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Target is what a completion link points at, resolved for display.
type Target struct {
	HouseholdID  uuid.UUID
	OccurrenceID uuid.UUID
	// TaskID is the chore this occurrence belongs to, so the page that says
	// "already done" can also say when it comes round again.
	TaskID    uuid.UUID
	TaskTitle string
	DueAt     time.Time
	// Timezone is the occurrence's own zone. Without it the confirmation page
	// would render the due time in UTC and tell somebody their evening chore
	// is due in the small hours.
	Timezone string
	AllDay   bool
	// AlreadyComplete is true when the occurrence is done. The confirm page
	// says so rather than offering a button that would change nothing.
	AlreadyComplete bool
	// Revoked marks a token that has been withdrawn. Completing an occurrence
	// revokes its link, so a second tap arrives here; that case is reported as
	// "already done" rather than as an error. A revoked token may never
	// actually complete anything.
	Revoked bool
}

// Resolve looks up a completion link without changing anything.
//
// This is what a GET serves. It has to be side-effect free: link prefetchers,
// mail gateways, calendar preview crawlers, and antivirus scanners all follow
// URLs they find, and any of them completing a chore would be a bug users
// could never explain.
func (l *Links) Resolve(ctx context.Context, secret string) (Target, error) {
	hash := auth.HashToken(secret)
	var out Target

	err := l.db.ByToken(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Credential lookup: the token is what identifies the household,
		// so no scope can be set before this lookup. It matches on the hash of
		// a 256-bit secret, so it cannot be used to enumerate anything.
		token, err := q.GetCompletionToken(ctx, hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenUnknown
		}
		if err != nil {
			return err
		}
		// A revoked token is not rejected outright here. Completing an
		// occurrence revokes its own link, so the most common revoked token in
		// existence is one whose task was just finished, and telling that user
		// their link is broken would be both wrong and alarming. The occurrence
		// below decides which it is.
		out.Revoked = token.RevokedAt.Valid
		if !token.ExpiresAt.Valid || token.ExpiresAt.Time.Before(l.clock.Now()) {
			return ErrTokenRetired
		}
		out.HouseholdID = token.HouseholdID
		out.OccurrenceID = token.OccurrenceID
		return nil
	})
	if err != nil {
		return Target{}, err
	}

	// The occurrence itself is read inside the household the token named, so
	// the rest of the request runs under normal tenant isolation.
	err = l.db.InHousehold(ctx, []string{out.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		occ, err := q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{
			HouseholdID: out.HouseholdID, ID: out.OccurrenceID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenRetired
		}
		if err != nil {
			return err
		}

		state := domain.OccurrenceState(occ.State)
		switch {
		case state == domain.StateCompleted:
			out.AlreadyComplete = true
		case state == domain.StateCancelled || state == domain.StateSuperseded:
			// A schedule edit or a deletion retired this. Completing it would
			// resurrect work the user has already changed their mind about.
			return ErrTokenRetired
		case out.Revoked:
			// Revoked for some reason other than being finished: skipped, or
			// deliberately withdrawn. It must not act.
			return ErrTokenRetired
		}

		task, err := q.GetTask(ctx, dbgen.GetTaskParams{
			HouseholdID: out.HouseholdID, ID: occ.TaskID,
		})
		if err != nil {
			return err
		}
		out.TaskID = occ.TaskID
		out.TaskTitle = task.Title
		out.DueAt = occ.DueAt.Time
		out.Timezone = occ.DueTimezone
		out.AllDay = occ.AllDay
		return nil
	})
	if err != nil {
		return Target{}, err
	}
	return out, nil
}

// Complete acts on a completion link.
//
// Only ever called from a POST. Replaying is harmless, because the underlying
// completion is idempotent, so a user who taps twice or a client that retries
// gets one completion.
func (l *Links) Complete(ctx context.Context, secret string, actor *uuid.UUID) (CompleteResult, error) {
	target, err := l.Resolve(ctx, secret)
	if err != nil {
		return CompleteResult{}, err
	}

	// Defense in depth. Resolve already refuses a revoked token unless its
	// occurrence is finished, but if an occurrence were ever reopened, a
	// withdrawn link must still not be able to act on it.
	if target.Revoked && !target.AlreadyComplete {
		return CompleteResult{}, ErrTokenRetired
	}
	if target.AlreadyComplete {
		// The next due date as well. This is the branch a completion link
		// actually reaches on a second tap: Tasks.Complete is never called, so
		// reporting it there alone left the page saying the chore was done and
		// then going quiet about when it comes round again.
		next, err := l.tasks.NextDueFor(ctx, target.HouseholdID, target.TaskID)
		if err != nil {
			return CompleteResult{}, err
		}
		return CompleteResult{
			Occurrence:      dbgen.TaskOccurrence{ID: target.OccurrenceID},
			AlreadyComplete: true,
			NextDue:         next,
			Timezone:        target.Timezone,
		}, nil
	}

	res, err := l.tasks.Complete(ctx, CompleteInput{
		HouseholdID:  target.HouseholdID,
		OccurrenceID: target.OccurrenceID,
		ActorUserID:  actor,
		Source:       dbgen.CompletionSourceLink,
	})
	if err != nil {
		return CompleteResult{}, err
	}

	// Recording the use is bookkeeping. The completion already happened, and
	// failing here would tell the user their tap did not work.
	_ = l.db.ByToken(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).MarkTokenUsed(ctx, auth.HashToken(secret))
	})
	return res, nil
}
