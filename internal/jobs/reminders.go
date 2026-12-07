package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Job kinds.
const (
	// KindTick is the heartbeat: it tops up projections and advances
	// occurrence states.
	KindTick = "upkeepd.tick"
	// KindPrune removes expired tokens, tombstones, sessions, and finished
	// jobs.
	KindPrune = "upkeepd.prune"
)

// TickPayload carries nothing: the tick reads the world each time rather than
// trusting a snapshot taken when it was scheduled.
type TickPayload struct{}

// PrunePayload carries nothing.
type PrunePayload struct{}

// Projector tops up schedules that are running out of materialized dates. The
// tick calls it so a task nobody completes keeps a future to show. It also
// corrects occurrences after the time zone database changed.
type Projector interface {
	CorrectZoneDrift(ctx context.Context, log *slog.Logger, householdID uuid.UUID) error
	ExtendProjections(ctx context.Context, log *slog.Logger, householdID uuid.UUID) error
}

// Reminders runs the recurring maintenance: the tick that keeps occurrence
// states current, and the prune.
type Reminders struct {
	db    *store.Pool
	queue *Queue
	clock domain.Clock
	log   *slog.Logger

	// Projector is optional, so a worker built without it still ticks.
	Projector Projector
}

func NewReminders(db *store.Pool, queue *Queue, clock domain.Clock, log *slog.Logger) *Reminders {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Reminders{db: db, queue: queue, clock: clock, log: log}
}

// Register attaches the tick and prune handlers to a worker.
func (r *Reminders) Register(w *Worker) {
	w.Register(KindTick, r.handleTick)
	w.Register(KindPrune, r.handlePrune)
}

// handleTick advances occurrence states.
//
// It works household by household rather than in one sweep. Occurrences are
// tenant-scoped under row-level security, so an unscoped UPDATE would match
// nothing at all; and reading the tenant list is the only thing maintenance
// mode is allowed to do.
func (r *Reminders) handleTick(ctx context.Context, _ Job) error {
	var households []dbgen.ListHouseholdsForMaintenanceRow
	if err := r.db.Maintenance(ctx, func(tx pgx.Tx) error {
		var err error
		households, err = dbgen.New(tx).ListHouseholdsForMaintenance(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("list households: %w", err)
	}

	var failures []error
	for _, hh := range households {
		if err := r.tickHousehold(ctx, hh.ID); err != nil {
			// One broken household must not stop the rest from being ticked.
			failures = append(failures, fmt.Errorf("household %s: %w", hh.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (r *Reminders) tickHousehold(ctx context.Context, householdID uuid.UUID) error {
	// Top up first, so a schedule that has run out of dates is filled before
	// the promotion below looks for what has come due.
	if r.Projector != nil {
		// Before the top-up. A projection under the new rules beside
		// occurrences still on the old ones gives each date two rows.
		if err := r.Projector.CorrectZoneDrift(ctx, r.log, householdID); err != nil {
			return fmt.Errorf("correct zone drift: %w", err)
		}
		if err := r.Projector.ExtendProjections(ctx, r.log, householdID); err != nil {
			return fmt.Errorf("extend projections: %w", err)
		}
	}

	return r.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Promote occurrences that have reached their due instant, and wake
		// any whose snooze has lapsed. Overdue stays derived rather than
		// stored, so there is nothing to sweep for that.
		if _, err := q.PromoteDueOccurrences(ctx); err != nil {
			return fmt.Errorf("promote due occurrences: %w", err)
		}
		if _, err := q.WakeSnoozedOccurrences(ctx); err != nil {
			return fmt.Errorf("wake snoozed occurrences: %w", err)
		}
		return nil
	})
}

// handlePrune clears out what has aged past usefulness.
func (r *Reminders) handlePrune(ctx context.Context, _ Job) error {
	if err := r.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// A slice, not a map: a failure part-way through would otherwise leave a
		// different set of tables swept on every run.
		sweeps := []struct {
			name string
			run  func() (int64, error)
		}{
			{"sessions", func() (int64, error) { return q.DeleteExpiredSessions(ctx) }},
			{"login attempts", func() (int64, error) { return q.DeleteOldLoginAttempts(ctx) }},
			{"auth tokens", func() (int64, error) { return q.DeleteExpiredAuthTokens(ctx) }},
			{"auth challenges", func() (int64, error) { return q.DeleteExpiredAuthChallenges(ctx) }},
			{"admin household grants", func() (int64, error) {
				return q.DeleteExpiredAdminGrants(ctx, pgtype.Timestamptz{Time: r.clock.Now(), Valid: true})
			}},
			{"finished jobs", func() (int64, error) {
				return q.DeleteFinishedJobs(ctx, pgtype.Interval{
					Microseconds: int64(7 * 24 * time.Hour / time.Microsecond), Valid: true,
				})
			}},
		}
		for _, sweep := range sweeps {
			name, run := sweep.name, sweep.run
			n, err := run()
			if err != nil {
				return fmt.Errorf("prune %s: %w", name, err)
			}
			if n > 0 {
				r.log.Debug("pruned", "what", name, "rows", n)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.pruneHouseholds(ctx); err != nil {
		return err
	}
	// OAuth states are under row-level security. With no household scope, the
	// only mode whose policies admit deleting one is the lookup mode the
	// callback consumes them in.
	return r.db.ByToken(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).DeleteExpiredOAuthStates(ctx)
		if err != nil {
			return fmt.Errorf("prune oauth states: %w", err)
		}
		if n > 0 {
			r.log.Debug("pruned", "what", "oauth states", "rows", n)
		}
		return nil
	})
}

// pruneHouseholds sweeps the tables whose policies admit a delete only inside
// a household scope. With no scope the same statements match no row and
// report success.
func (r *Reminders) pruneHouseholds(ctx context.Context) error {
	var households []dbgen.ListHouseholdsForMaintenanceRow
	if err := r.db.Maintenance(ctx, func(tx pgx.Tx) error {
		var err error
		households, err = dbgen.New(tx).ListHouseholdsForMaintenance(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("list households: %w", err)
	}

	var failures []error
	for _, hh := range households {
		err := r.db.InHousehold(ctx, hh.ID, func(tx pgx.Tx) error {
			q := dbgen.New(tx)
			if _, err := q.DeleteExpiredTombstones(ctx); err != nil {
				return fmt.Errorf("prune tombstones: %w", err)
			}
			if _, err := q.DeleteExpiredTokens(ctx); err != nil {
				return fmt.Errorf("prune completion tokens: %w", err)
			}
			return nil
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("household %s: %w", hh.ID, err))
		}
	}
	return errors.Join(failures...)
}

// Scheduler enqueues the recurring maintenance work.
//
// A ticker rather than cron: the interval is short, the work is idempotent,
// and an instance that was down simply picks up where it left off, because
// every tick reads the current state rather than a schedule.
func (r *Reminders) Scheduler(ctx context.Context, tick, prune time.Duration) {
	tickT := time.NewTicker(tick)
	pruneT := time.NewTicker(prune)
	defer tickT.Stop()
	defer pruneT.Stop()

	enqueue := func(kind string, payload any, window time.Duration) {
		// The dedupe key collapses to one job per window, so several instances
		// ticking together produce one unit of work rather than one each.
		key := fmt.Sprintf("%s:%d", kind, r.clock.Now().Truncate(window).Unix())
		if err := r.queue.EnqueueNow(ctx, kind, payload, EnqueueOptions{
			DedupeKey: key, MaxAttempts: 3,
		}); err != nil && ctx.Err() == nil {
			r.log.Error("enqueue scheduled job", "kind", kind, "error", err)
		}
	}

	// Run once at startup so a restart does not wait a full interval before
	// noticing anything is due.
	enqueue(KindTick, TickPayload{}, tick)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tickT.C:
			enqueue(KindTick, TickPayload{}, tick)
		case <-pruneT.C:
			enqueue(KindPrune, PrunePayload{}, prune)
		}
	}
}
