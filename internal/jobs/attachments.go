package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Attachment job kinds.
const (
	// KindRemoveFiles deletes stored files whose rows a cascade already took.
	KindRemoveFiles = "upkeepd.attachments.remove_files"
	// KindSweepOrphans finds files with no row, which is what a failed upload
	// or an interrupted removal leaves behind.
	KindSweepOrphans = "upkeepd.attachments.sweep_orphans"
)

// RemoveFilesPayload names files the database no longer has rows for.
type RemoveFilesPayload struct {
	HouseholdID uuid.UUID `json:"household_id"`
	StorageKeys []string  `json:"storage_keys"`
}

// Attachments removes attachment files that a database cascade orphaned.
//
// Deleting an asset cascades its attachment rows inside Postgres, which never
// reaches the service that owns the files. Enqueuing the removal in the same
// transaction as the delete is what keeps the two in step: the job commits
// with the delete, so a crash straight after the commit still loses no bytes.
type Attachments struct {
	db    *store.Pool
	queue *Queue
	files *service.Attachments
	log   *slog.Logger
}

func NewAttachments(db *store.Pool, queue *Queue, files *service.Attachments, log *slog.Logger) *Attachments {
	return &Attachments{db: db, queue: queue, files: files, log: log}
}

// Register attaches the attachment handlers to a worker.
func (a *Attachments) Register(w *Worker) {
	w.Register(KindRemoveFiles, a.handleRemoveFiles)
	w.Register(KindSweepOrphans, a.handleSweepOrphans)
}

// EnqueueRemoval is the hook the asset service calls inside its delete
// transaction.
func (a *Attachments) EnqueueRemoval(
	ctx context.Context, tx pgx.Tx, householdID uuid.UUID, storageKeys []string,
) error {
	if len(storageKeys) == 0 {
		return nil
	}
	// Deliberately not tagged with the household on the job row. This job is
	// enqueued in the transaction that deletes rows the household owns, and
	// deleting the household itself is one of those cases: the foreign key
	// would have nothing to point at, and its cascade would take the cleanup
	// job with the very household whose files it was written to remove. The
	// payload carries the id for the handler, which is all it needs.
	return a.queue.Enqueue(ctx, tx, KindRemoveFiles, RemoveFilesPayload{
		HouseholdID: householdID, StorageKeys: storageKeys,
	}, EnqueueOptions{MaxAttempts: 5})
}

func (a *Attachments) handleRemoveFiles(ctx context.Context, job Job) error {
	var payload RemoveFilesPayload
	if err := job.Decode(&payload); err != nil {
		return PermanentError(err)
	}
	if err := a.files.RemoveFiles(payload.StorageKeys); err != nil {
		return err
	}
	a.log.Info("removed orphaned attachment files",
		"household_id", payload.HouseholdID, "count", len(payload.StorageKeys))
	return nil
}

// handleSweepOrphans is the backstop, not the recovery path. Removal runs from
// the queued job above; this catches what a failed upload left behind.
func (a *Attachments) handleSweepOrphans(ctx context.Context, job Job) error {
	// Directories first, so a household created while this runs is never
	// judged missing. See SweepDeletedHouseholds.
	var failed error
	dirSweep, err := a.sweepDeletedHouseholds(ctx)
	if err != nil {
		a.log.Error("sweep deleted household directories", "error", err)
		failed = err
	} else if dirSweep > 0 {
		a.log.Info("removed directories of deleted households", "count", dirSweep)
	}

	ids, err := a.householdIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		n, err := a.files.SweepOrphans(ctx, id)
		if err != nil {
			a.log.Error("sweep attachment orphans", "household_id", id, "error", err)
			// One household's failure must not stop the rest, but it must not
			// pass for success either: reporting nil retires the job until
			// tomorrow, so a transient fault costs a day of uncollected bytes.
			failed = err
			continue
		}
		if n > 0 {
			a.log.Info("swept orphaned attachment files", "household_id", id, "count", n)
		}
	}
	return failed
}

func (a *Attachments) sweepDeletedHouseholds(ctx context.Context) (int, error) {
	// Passed as a function rather than a set, so the sweep decides when to
	// read it: after listing the directories, never before.
	return a.files.SweepDeletedHouseholds(ctx, func(ctx context.Context) (map[uuid.UUID]struct{}, error) {
		ids, err := a.householdIDs(ctx)
		if err != nil {
			return nil, err
		}
		live := make(map[uuid.UUID]struct{}, len(ids))
		for _, id := range ids {
			live[id] = struct{}{}
		}
		return live, nil
	})
}

func (a *Attachments) householdIDs(ctx context.Context) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := a.db.Maintenance(ctx, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListHouseholdsForMaintenance(ctx)
		if err != nil {
			return err
		}
		for _, h := range rows {
			ids = append(ids, h.ID)
		}
		return nil
	})
	return ids, err
}

// Scheduler enqueues the periodic orphan sweep.
func (a *Attachments) Scheduler(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			key := fmt.Sprintf("%s:%d", KindSweepOrphans, now.Truncate(every).Unix())
			if err := a.queue.EnqueueNow(ctx, KindSweepOrphans, struct{}{}, EnqueueOptions{
				DedupeKey: key, MaxAttempts: 3,
			}); err != nil && ctx.Err() == nil {
				a.log.Error("enqueue attachment sweep", "error", err)
			}
		}
	}
}
