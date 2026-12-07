package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Sync job kinds.
const (
	// KindSyncAccount runs one account's push and pull.
	KindSyncAccount = "upkeepd.sync.account"
	// KindSyncAll fans out to every connected account.
	KindSyncAll = "upkeepd.sync.all"
	// KindRenewWatches replaces push channels nearing expiry.
	KindRenewWatches = "upkeepd.sync.renew_watches"
	// KindCleanupAccount removes what was written to a revoked account. Its
	// own kind and dedupe key: enqueued under the sync key it would merge
	// into a sync that is pending or running, and that sync does no cleanup.
	KindCleanupAccount = "upkeepd.sync.cleanup_account"
)

// SyncAccountPayload names one account to sync.
type SyncAccountPayload struct {
	HouseholdID uuid.UUID `json:"household_id"`
	AccountID   uuid.UUID `json:"account_id"`
}

// Sync drives provider synchronisation from the queue.
type Sync struct {
	db     *store.Pool
	queue  *Queue
	google *service.Google
	caldav *service.CalDAV
	clock  domain.Clock
	log    *slog.Logger
}

func NewSync(
	db *store.Pool, queue *Queue,
	g *service.Google, dav *service.CalDAV,
	clock domain.Clock, log *slog.Logger,
) *Sync {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Sync{db: db, queue: queue, google: g, caldav: dav, clock: clock, log: log}
}

// Register attaches the sync handlers to a worker.
func (s *Sync) Register(w *Worker) {
	w.Register(KindSyncAll, s.handleSyncAll)
	w.Register(KindSyncAccount, s.handleSyncAccount)
	w.Register(KindRenewWatches, s.handleRenewWatches)
	w.Register(KindCleanupAccount, s.handleCleanupAccount)
}

// Enqueue asks for one account to be synced soon.
//
// Deduplicated per account, so a burst of edits produces one sync rather than
// one per change.
func (s *Sync) Enqueue(ctx context.Context, householdID, accountID uuid.UUID) error {
	return s.queue.EnqueueNow(ctx, KindSyncAccount, SyncAccountPayload{
		HouseholdID: householdID, AccountID: accountID,
	}, EnqueueOptions{
		HouseholdID: &householdID,
		DedupeKey:   syncKey(accountID),
		MaxAttempts: 8,
	})
}

func syncKey(accountID uuid.UUID) string { return "sync:" + accountID.String() }

// EnqueueCleanup queues the removal of everything written to a revoked
// account, in the transaction that revokes it.
func (s *Sync) EnqueueCleanup(ctx context.Context, tx pgx.Tx, householdID, accountID uuid.UUID) error {
	return s.queue.Enqueue(ctx, tx, KindCleanupAccount, SyncAccountPayload{
		HouseholdID: householdID, AccountID: accountID,
	}, EnqueueOptions{
		HouseholdID: &householdID,
		DedupeKey:   "cleanup:" + accountID.String(),
		MaxAttempts: 8,
	})
}

func (s *Sync) handleSyncAll(ctx context.Context, _ Job) error {
	var households []dbgen.ListHouseholdsForMaintenanceRow
	if err := s.db.Maintenance(ctx, func(tx pgx.Tx) error {
		var err error
		households, err = dbgen.New(tx).ListHouseholdsForMaintenance(ctx)
		return err
	}); err != nil {
		return err
	}

	for _, hh := range households {
		var accounts []dbgen.CalendarAccount
		if err := s.db.InHousehold(ctx, hh.ID, func(tx pgx.Tx) error {
			var err error
			q := dbgen.New(tx)
			all, err := q.ListCalendarAccounts(ctx, hh.ID)
			if err != nil {
				return err
			}
			for _, a := range all {
				if !a.DisconnectedAt.Valid {
					accounts = append(accounts, a)
				}
			}
			return nil
		}); err != nil {
			s.log.Error("list calendar accounts", "household", hh.ID, "error", err)
			continue
		}
		for _, account := range accounts {
			if err := s.Enqueue(ctx, hh.ID, account.ID); err != nil {
				s.log.Error("enqueue account sync", "account", account.ID, "error", err)
			}
		}
	}
	return nil
}

func (s *Sync) handleSyncAccount(ctx context.Context, job Job) error {
	var payload SyncAccountPayload
	if err := job.Decode(&payload); err != nil {
		return PermanentError(err)
	}

	var account dbgen.CalendarAccount
	var ownerDisabled bool
	if err := s.db.InHousehold(ctx, payload.HouseholdID, func(tx pgx.Tx) error {
		var err error
		q := dbgen.New(tx)
		account, err = q.GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: payload.HouseholdID, ID: payload.AccountID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return PermanentError(errors.New("calendar account no longer exists"))
		}
		if err != nil || account.UserID == nil {
			return err
		}
		owner, err := q.GetUserByID(ctx, *account.UserID)
		if err != nil {
			return err
		}
		ownerDisabled = owner.DisabledAt.Valid
		return nil
	}); err != nil {
		return err
	}

	if account.RevokedAt.Valid {
		// The cleanup job owns the account from here.
		return PermanentError(service.ErrAccountDisconnected)
	}
	if account.DisconnectedAt.Valid {
		// Waiting for the user to reconnect. Retrying would fail identically
		// until the attempt budget ran out.
		return PermanentError(service.ErrAccountDisconnected)
	}

	if ownerDisabled {
		// Not an error and nothing is stored: the scheduled sync runs again
		// when the user is enabled.
		s.log.Info("skipped the sync of a disabled user's calendar account", "account", account.ID)
		return nil
	}

	// A change from the provider that cannot be applied holds the sync
	// position, so the job fails and is retried. On the last attempt the sync
	// drops such a change instead: one that failed every attempt would
	// otherwise stop this account's sync for good.
	giveUp := job.Attempts >= job.MaxAttempts

	// CalDAV reaches the servers Google's API cannot: Nextcloud, Fastmail,
	// Baikal, Radicale, and iCloud.
	if account.Provider == dbgen.CalendarProviderCaldav {
		res, err := s.caldav.Sync(ctx, s.log, account, giveUp)
		if err != nil {
			if errors.Is(err, service.ErrAccountDisconnected) {
				return PermanentError(err)
			}
			return err
		}
		s.log.Info("synced caldav account",
			"account", account.ID,
			"created", res.Created, "updated", res.Updated,
			"deleted", res.Deleted, "pulled", res.Pulled)
		return nil
	}

	// A failure here is logged rather than returned: tasks still sync, and
	// events wait for a calendar instead of landing in the primary one.
	if ensured, err := s.google.EnsureEventCalendar(ctx, account); err != nil {
		if errors.Is(err, service.ErrAccountDisconnected) {
			return PermanentError(err)
		}
		s.log.Warn("ensure Upkeepd calendar", "account", account.ID, "error", err)
	} else {
		account = ensured
	}

	// Pull before push. Reading first means a local change is written on top
	// of the current remote state rather than over an edit made since the last
	// sync, which is what makes the conflict rules meaningful.
	pulled, pullErr := s.google.Pull(ctx, s.log, account, giveUp)
	if pullErr != nil {
		if errors.Is(pullErr, service.ErrAccountDisconnected) {
			return PermanentError(pullErr)
		}
		return pullErr
	}

	pushed, pushErr := s.google.Push(ctx, s.log, account)
	if pushErr != nil {
		if errors.Is(pushErr, service.ErrAccountDisconnected) {
			return PermanentError(pushErr)
		}
		return pushErr
	}

	// Tasks is a separate API with no push, so it is polled on the same pass.
	// It is what supplies a real completion state, which Calendar has none of.
	tasks, tasksErr := s.google.SyncTasks(ctx, s.log, account, giveUp)
	if tasksErr != nil {
		if errors.Is(tasksErr, service.ErrAccountDisconnected) {
			return PermanentError(tasksErr)
		}
		return tasksErr
	}

	if account.LastError != nil {
		if err := s.google.ClearError(ctx, account); err != nil {
			s.log.Warn("clear calendar account error", "account", account.ID, "error", err)
		}
	}

	s.log.Info("synced calendar account",
		"account", account.ID,
		"pulled", pulled.Pulled,
		"created", pushed.Created,
		"updated", pushed.Updated,
		"deleted", pushed.Deleted,
		"full_resync", pulled.FullResync,
		"tasks_pulled", tasks.Pulled,
		"tasks_written", tasks.Created+tasks.Updated,
	)
	return nil
}

// handleCleanupAccount empties a revoked account at its provider and then
// forgets it.
func (s *Sync) handleCleanupAccount(ctx context.Context, job Job) error {
	var payload SyncAccountPayload
	if err := job.Decode(&payload); err != nil {
		return PermanentError(err)
	}

	// A sync that was running when the account was revoked stops at its next
	// write, and records what it wrote last. Deleting before it has stopped
	// would miss that object, and it would stay in the provider with nothing
	// left that knows it came from here.
	var syncing bool
	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		key := syncKey(payload.AccountID)
		var err error
		syncing, err = dbgen.New(tx).JobRunning(ctx, &key)
		return err
	}); err != nil {
		return err
	}
	if syncing && job.Attempts < job.MaxAttempts {
		return errors.New("a sync of this account is still running")
	}

	var account dbgen.CalendarAccount
	err := s.db.InHousehold(ctx, payload.HouseholdID, func(tx pgx.Tx) error {
		var err error
		account, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: payload.HouseholdID, ID: payload.AccountID,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !account.RevokedAt.Valid {
		// Reconnected since. The mappings stay tombstoned, and the sync of the
		// restored account deletes them and writes the events again.
		return nil
	}

	if account.Provider == dbgen.CalendarProviderCaldav {
		err = s.caldav.RemoveRemote(ctx, s.log, account)
	} else {
		err = s.google.RemoveRemote(ctx, s.log, account)
	}
	switch {
	case err == nil:
	case errors.Is(err, service.ErrAccountDisconnected):
		// The credential no longer works, so nothing more can be removed.
		s.log.Warn("revoked account cannot be reached, forgetting it",
			"account", account.ID, "error", err)
	case job.Attempts < job.MaxAttempts:
		return err
	default:
		// Out of attempts. The credentials must not outlive the membership
		// for the sake of events that will not delete.
		s.log.Error("giving up on removing a revoked account's events",
			"account", account.ID, "error", err)
	}
	return s.google.ForgetRevoked(ctx, account)
}

func (s *Sync) handleRenewWatches(ctx context.Context, _ Job) error {
	return s.google.RenewWatches(ctx, s.log)
}

// Scheduler enqueues periodic synchronisation.
//
// Polling runs regardless of whether push is working. Google drops
// notifications for a channel nobody is listening on, and a LAN-only instance
// cannot receive them at all, so polling is what actually guarantees the two
// sides agree. Push only makes it quicker.
func (s *Sync) Scheduler(ctx context.Context, every, renewEvery time.Duration) {
	syncT := time.NewTicker(every)
	renewT := time.NewTicker(renewEvery)
	defer syncT.Stop()
	defer renewT.Stop()

	enqueue := func(kind string, window time.Duration) {
		key := fmt.Sprintf("%s:%d", kind, s.clock.Now().Truncate(window).Unix())
		if err := s.queue.EnqueueNow(ctx, kind, struct{}{}, EnqueueOptions{
			DedupeKey: key, MaxAttempts: 3,
		}); err != nil && ctx.Err() == nil {
			s.log.Error("enqueue scheduled sync", "kind", kind, "error", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-syncT.C:
			enqueue(KindSyncAll, every)
		case <-renewT.C:
			enqueue(KindRenewWatches, renewEvery)
		}
	}
}
