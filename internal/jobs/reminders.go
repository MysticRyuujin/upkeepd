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
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Job kinds.
const (
	// KindTick is the heartbeat: it advances occurrence states and finds work
	// to remind about.
	KindTick = "upkeepd.tick"
	// KindRemind delivers one occurrence's reminders.
	KindRemind = "upkeepd.remind"
	// KindPrune removes expired tokens, tombstones, sessions, and finished
	// jobs.
	KindPrune = "upkeepd.prune"
)

// TickPayload carries nothing: the tick reads the world each time rather than
// trusting a snapshot taken when it was scheduled.
type TickPayload struct{}

// RemindPayload names one occurrence to remind about.
type RemindPayload struct {
	OccurrenceID uuid.UUID `json:"occurrence_id"`
	HouseholdID  uuid.UUID `json:"household_id"`
}

// PrunePayload carries nothing.
type PrunePayload struct{}

// Projector tops up schedules that are running out of materialized dates. The
// tick calls it so a task nobody completes keeps a future to show.
type Projector interface {
	ExtendProjections(ctx context.Context, log *slog.Logger, householdID uuid.UUID) error
}

// Reminders turns due occurrences into notifications.
//
// This is the timely channel. A subscribed calendar feed can lag by many
// hours, so the calendar carries visibility and this carries the reminder.
type Reminders struct {
	db      *store.Pool
	queue   *Queue
	clock   domain.Clock
	log     *slog.Logger
	baseURL string

	// Projector is optional, so a worker built without it still reminds.
	Projector Projector

	// Mailer is optional. An instance with no SMTP configured still delivers
	// push and the webhook channels.
	Mailer *notify.SMTPConfig
	// VAPID keys for web push, empty when push is not configured.
	VAPID notify.VAPIDKeys
}

func NewReminders(
	db *store.Pool, queue *Queue, clock domain.Clock, log *slog.Logger, baseURL string,
) *Reminders {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Reminders{db: db, queue: queue, clock: clock, log: log, baseURL: baseURL}
}

// Register attaches the reminder handlers to a worker.
func (r *Reminders) Register(w *Worker) {
	w.Register(KindTick, r.handleTick)
	w.Register(KindRemind, r.handleRemind)
	w.Register(KindPrune, r.handlePrune)
}

// tickBatch bounds one pass, so a backlog is worked through over several ticks
// rather than in one transaction that holds locks for minutes.
const tickBatch = 200

// staleClaimAfter is how long an unconfirmed reminder claim is respected.
// Comfortably longer than a job lease, so a send still in flight is never
// taken over, and short enough that a worker that died holding one does not
// suppress that reminder for good.
const staleClaimAfter = 15 * time.Minute

// handleTick advances occurrence states and fans out reminders.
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
			// One broken household must not stop the rest from being reminded.
			failures = append(failures, fmt.Errorf("household %s: %w", hh.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (r *Reminders) tickHousehold(ctx context.Context, householdID uuid.UUID) error {
	var due []dbgen.DueForReminderRow

	// Top up first, so a schedule that has run out of dates is filled before
	// the promotion below looks for what has come due.
	if r.Projector != nil {
		if err := r.Projector.ExtendProjections(ctx, r.log, householdID); err != nil {
			return fmt.Errorf("extend projections: %w", err)
		}
	}

	err := r.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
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

		var err error
		due, err = q.DueForReminder(ctx, dbgen.DueForReminderParams{
			Cutoff:     pgtype.Timestamptz{Time: r.clock.Now(), Valid: true},
			StaleAfter: intervalOf(staleClaimAfter),
			MaxRows:    tickBatch,
		})
		return err
	})
	if err != nil {
		return err
	}

	// One job per occurrence, deduplicated by occurrence id. A tick that runs
	// twice, or two instances ticking at once, cannot produce two reminders.
	for _, row := range due {
		payload := RemindPayload{
			OccurrenceID: row.ID,
			HouseholdID:  row.HouseholdID,
		}
		if err := r.queue.EnqueueNow(ctx, KindRemind, payload, EnqueueOptions{
			HouseholdID: &row.HouseholdID,
			DedupeKey:   "remind:" + row.ID.String(),
			MaxAttempts: 5,
		}); err != nil {
			r.log.Error("enqueue reminder", "occurrence", row.ID, "error", err)
		}
	}
	return nil
}

// handleRemind delivers one occurrence's reminders.
func (r *Reminders) handleRemind(ctx context.Context, job Job) error {
	var payload RemindPayload
	if err := job.Decode(&payload); err != nil {
		// A payload this binary cannot read will not become readable later.
		return PermanentError(err)
	}

	var (
		occ     dbgen.TaskOccurrence
		task    dbgen.Task
		targets []dbgen.ListHouseholdNotificationTargetsRow
	)

	err := r.db.InHousehold(ctx, []string{payload.HouseholdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		var err error
		occ, err = q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{
			HouseholdID: payload.HouseholdID, ID: payload.OccurrenceID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// Deleted between the tick and now. Nothing to remind about.
			return PermanentError(errors.New("occurrence no longer exists"))
		}
		if err != nil {
			return err
		}

		task, err = q.GetTask(ctx, dbgen.GetTaskParams{
			HouseholdID: payload.HouseholdID, ID: occ.TaskID,
		})
		if err != nil {
			return err
		}

		targets, err = q.ListHouseholdNotificationTargets(ctx, payload.HouseholdID)
		return err
	})
	if err != nil {
		return err
	}

	// Completed, skipped, or superseded between the tick and now. Sending
	// anyway would remind somebody about work they have already done.
	if domain.OccurrenceState(occ.State).IsResolved() {
		return nil
	}
	// Snoozed between the tick and now. A snooze is a request to be left
	// alone, and it is not a resolved state, so it needs its own check here.
	if occ.SnoozedUntil.Valid && occ.SnoozedUntil.Time.After(r.clock.Now()) {
		return nil
	}
	// Moved out between the tick and now. The job was queued because the
	// occurrence was due; rescheduling it is the user saying it is not.
	if occ.DueAt.Time.After(r.clock.Now()) {
		return nil
	}

	msg := notify.Message{
		Title: task.Title,
		Body:  r.bodyFor(occ),
		URL:   r.baseURL + "/",
		// Tagged by occurrence so a phone replaces an earlier reminder for the
		// same chore rather than stacking a new one every hour.
		Tag:    "occ-" + occ.ID.String(),
		Urgent: occ.DueAt.Time.Before(r.clock.Now().Add(-24 * time.Hour)),
	}

	var failures []error
	for _, target := range targets {
		// Only the person a task is assigned to, when it is assigned at all.
		// A household of four should not all be told about one person's chore.
		if task.AssignedTo != nil && *task.AssignedTo != target.User.ID {
			continue
		}
		if err := r.deliver(ctx, target, occ, msg); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", target.User.Email, err))
		}
	}
	return errors.Join(failures...)
}

func (r *Reminders) bodyFor(occ dbgen.TaskOccurrence) string {
	due := occ.DueAt.Time
	now := r.clock.Now()
	if due.Before(now) {
		days := int(now.Sub(due).Hours() / 24)
		switch {
		case days >= 1:
			return fmt.Sprintf("Overdue by %d day%s.", days, plural(days))
		default:
			return "Due now."
		}
	}
	// In the occurrence's own zone. Formatting the raw timestamp renders it in
	// UTC, so a chore set for nine in the morning is announced at a clock
	// reading nobody recognises, and either side of midnight on the wrong day.
	if loc, err := time.LoadLocation(occ.DueTimezone); err == nil {
		due = due.In(loc)
	}
	if occ.AllDay {
		return "Due " + due.Format("Monday 2 January") + "."
	}
	return "Due " + due.Format("Monday 2 January at 15:04") + "."
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// deliver sends to one user across their configured channels. A successful
// claim prevents duplicate workers. A failed send releases the claim.
func (r *Reminders) deliver(
	ctx context.Context,
	target dbgen.ListHouseholdNotificationTargetsRow,
	occ dbgen.TaskOccurrence,
	msg notify.Message,
) error {
	settings := target.NotificationSetting

	// Claim the send before doing it. The insert is the lock: if another
	// worker already claimed this occurrence for this user, it affects no rows
	// and this one stops. A claim nobody confirmed within the grace period is
	// a worker that died holding it, and can be taken over.
	claimed := false
	if err := r.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).RecordReminder(ctx, dbgen.RecordReminderParams{
			OccurrenceID: occ.ID,
			UserID:       target.User.ID,
			Kind:         "due",
			StaleAfter:   intervalOf(staleClaimAfter),
		})
		claimed = n > 0
		return err
	}); err != nil {
		return err
	}
	if !claimed {
		return nil
	}

	// Records that the send finished, so the claim is not taken over later.
	confirm := func() {
		confirmCtx := context.WithoutCancel(ctx)
		if err := r.db.Unscoped(confirmCtx, func(tx pgx.Tx) error {
			return dbgen.New(tx).ConfirmReminder(confirmCtx, dbgen.ConfirmReminderParams{
				OccurrenceID: occ.ID,
				UserID:       target.User.ID,
				Kind:         "due",
			})
		}); err != nil {
			r.log.Warn("confirm reminder", "user", target.User.ID, "error", err)
		}
	}

	var channels notify.Multi

	if settings.EmailEnabled && r.Mailer != nil {
		if n, err := notify.NewEmail(*r.Mailer, target.User.Email); err == nil {
			channels = append(channels, n)
		}
	}
	if settings.NtfyTopic != nil && *settings.NtfyTopic != "" {
		if n, err := notify.NewNtfy(*settings.NtfyTopic, "", settings.AllowPrivate); err == nil {
			channels = append(channels, n)
		} else {
			r.log.Warn("ntfy target rejected", "user", target.User.ID, "error", err)
		}
	}
	if settings.WebhookUrl != nil && *settings.WebhookUrl != "" {
		if n, err := notify.NewWebhook(*settings.WebhookUrl, nil, settings.AllowPrivate); err == nil {
			channels = append(channels, n)
		} else {
			r.log.Warn("webhook target rejected", "user", target.User.ID, "error", err)
		}
	}
	if settings.PushEnabled && r.VAPID.Public != "" {
		channels = append(channels, r.pushChannels(ctx, target.User.ID)...)
	}

	// The release outlives a cancelled ctx. A send that failed because the
	// process is shutting down would otherwise leave the claim standing, and
	// the reminder would never be sent.
	release := func() error {
		releaseCtx := context.WithoutCancel(ctx)
		return r.db.Unscoped(releaseCtx, func(tx pgx.Tx) error {
			return dbgen.New(tx).ReleaseReminder(releaseCtx, dbgen.ReleaseReminderParams{
				OccurrenceID: occ.ID,
				UserID:       target.User.ID,
				Kind:         "due",
			})
		})
	}
	if len(channels) == 0 {
		// Confirmed rather than released. Nothing was sent, but nothing is
		// going to be either: this user has no channel configured, and the
		// eligibility query asks whether anybody is still waiting to hear.
		// Releasing left them waiting for ever, so the tick re-enqueued this
		// occurrence every time round and the job did nothing each time.
		//
		// The cost is that adding a channel does not reach back to work that
		// was already due. That is the same answer the occurrence-level check
		// gave before, and the alternative is a permanent loop.
		confirm()
		return nil
	}
	delivered, err := channels.SendAll(ctx, msg)
	if err == nil {
		confirm()
		return nil
	}
	if delivered == 0 {
		return errors.Join(err, release())
	}
	// Keep the claim if one channel succeeded. A retry would send the same
	// message to that channel again.
	confirm()
	r.log.Warn("some reminder channels failed", "user", target.User.ID, "error", err)
	return nil
}

// pushChannels builds a notifier per live browser subscription, dropping any
// the push service has reported gone.
func (r *Reminders) pushChannels(ctx context.Context, userID uuid.UUID) notify.Multi {
	var subs []dbgen.PushSubscription
	if err := r.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		subs, err = dbgen.New(tx).ListPushSubscriptions(ctx, userID)
		return err
	}); err != nil {
		r.log.Error("list push subscriptions", "user", userID, "error", err)
		return nil
	}

	var out notify.Multi
	for _, s := range subs {
		sub := notify.Subscription{Endpoint: s.Endpoint}
		sub.Keys.P256dh = s.P256dh
		sub.Keys.Auth = s.Auth

		n, err := notify.NewWebPush(r.VAPID, sub)
		if err != nil {
			continue
		}
		out = append(out, &expiringPush{
			Notifier: n,
			endpoint: s.Endpoint,
			onGone: func(endpoint string) {
				// The browser revoked it. Retrying forever would fail on every
				// reminder from here on.
				if err := r.db.Unscoped(ctx, func(tx pgx.Tx) error {
					return dbgen.New(tx).ExpirePushSubscription(ctx, endpoint)
				}); err != nil {
					r.log.Warn("expire push subscription", "error", err)
				}
			},
		})
	}
	return out
}

// expiringPush retires a subscription the push service says is gone.
type expiringPush struct {
	notify.Notifier
	endpoint string
	onGone   func(endpoint string)
}

func (e *expiringPush) Send(ctx context.Context, msg notify.Message) error {
	err := e.Notifier.Send(ctx, msg)
	if errors.Is(err, notify.ErrExpiredSubscription) {
		e.onGone(e.endpoint)
		// Not a failure worth retrying: the endpoint is gone for good.
		return nil
	}
	return err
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
			{"reminder log", func() (int64, error) { return q.DeleteOldReminderLog(ctx) }},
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
		err := r.db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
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
