// Package jobs is a durable work queue backed by Postgres.
//
// No Redis and no extra container: the queue is a table, claimed with
// SELECT ... FOR UPDATE SKIP LOCKED. That keeps a self-hosted deployment to
// one application process and one database.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// NotifyChannel wakes idle workers the moment work is enqueued.
//
// This is a latency optimisation, not delivery. Postgres drops notifications
// for a session that is not listening, and a worker that reconnects misses
// everything sent meanwhile, so the poll loop remains the thing that
// guarantees a job eventually runs.
const NotifyChannel = "upkeepd_jobs"

var ErrStaleLease = errors.New("job lease expired and was taken by another worker")

// Job is one unit of claimed work.
type Job struct {
	ID           int64
	Kind         string
	HouseholdID  *uuid.UUID
	Payload      []byte
	Version      int32
	Attempts     int32
	MaxAttempts  int32
	FencingToken int64
}

// Decode unmarshals the payload into v.
func (j Job) Decode(v any) error {
	if err := json.Unmarshal(j.Payload, v); err != nil {
		return fmt.Errorf("decode %s payload: %w", j.Kind, err)
	}
	return nil
}

// Queue enqueues and claims work.
type Queue struct {
	db *store.Pool
}

func NewQueue(db *store.Pool) *Queue { return &Queue{db: db} }

// EnqueueOptions tunes one enqueue.
type EnqueueOptions struct {
	HouseholdID *uuid.UUID
	// DedupeKey collapses repeated enqueues of the same logical work while an
	// earlier copy is still pending or running.
	DedupeKey string
	RunAt     time.Time
	// Priority is ascending: lower numbers run first.
	Priority    int16
	MaxAttempts int32
}

// Enqueue adds work inside an existing transaction.
//
// Taking a transaction rather than opening one is the point: the job commits
// with the change that caused it. A task saved but a calendar never told is
// exactly the divergence the outbox pattern exists to prevent.
func (q *Queue) Enqueue(ctx context.Context, tx pgx.Tx, kind string, payload any, opts EnqueueOptions) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode %s payload: %w", kind, err)
	}

	runAt := opts.RunAt
	if runAt.IsZero() {
		runAt = time.Now()
	}
	priority := opts.Priority
	if priority == 0 {
		priority = 100
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = 20
	}
	var dedupe *string
	if opts.DedupeKey != "" {
		dedupe = &opts.DedupeKey
	}

	if _, err := dbgen.New(tx).EnqueueJob(ctx, dbgen.EnqueueJobParams{
		Kind:           kind,
		HouseholdID:    opts.HouseholdID,
		Payload:        encoded,
		PayloadVersion: 1,
		DedupeKey:      dedupe,
		Priority:       priority,
		RunAt:          pgtype.Timestamptz{Time: runAt, Valid: true},
		MaxAttempts:    maxAttempts,
	}); err != nil {
		return fmt.Errorf("enqueue %s: %w", kind, err)
	}

	// Sent inside the transaction, so it is delivered only if the work is
	// actually committed. Postgres holds it until commit for exactly this.
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, '')", NotifyChannel); err != nil {
		return fmt.Errorf("notify workers: %w", err)
	}
	return nil
}

// EnqueueNow adds work in its own transaction, for callers with nothing else
// to commit alongside it.
func (q *Queue) EnqueueNow(ctx context.Context, kind string, payload any, opts EnqueueOptions) error {
	return q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		return q.Enqueue(ctx, tx, kind, payload, opts)
	})
}

// Claim leases up to batchSize jobs for lease duration.
func (q *Queue) Claim(ctx context.Context, batchSize int32, lease time.Duration) ([]Job, error) {
	var out []Job
	err := q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ClaimJobs(ctx, dbgen.ClaimJobsParams{
			Lease:     intervalOf(lease),
			BatchSize: batchSize,
		})
		if err != nil {
			return err
		}
		out = make([]Job, 0, len(rows))
		for _, r := range rows {
			out = append(out, Job{
				ID:           r.ID,
				Kind:         r.Kind,
				HouseholdID:  r.HouseholdID,
				Payload:      r.Payload,
				Version:      r.PayloadVersion,
				Attempts:     r.Attempts,
				MaxAttempts:  r.MaxAttempts,
				FencingToken: r.FencingToken,
			})
		}
		return nil
	})
	return out, err
}

// Succeed marks a job done, refusing if the lease was lost.
func (q *Queue) Succeed(ctx context.Context, job Job) error {
	return q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).CompleteJob(ctx, dbgen.CompleteJobParams{
			ID: job.ID, FencingToken: job.FencingToken,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			// Another worker reclaimed it after this lease expired. Reporting
			// success would overwrite whatever that worker is doing.
			return ErrStaleLease
		}
		return nil
	})
}

// Fail returns a job to the queue with backoff, or buries it when out of
// attempts. An error marked Permanent is buried at once.
func (q *Queue) Fail(ctx context.Context, job Job, cause error) error {
	var permanent *Permanent
	bury := errors.As(cause, &permanent)

	message := cause.Error()
	// Bounded so a provider echoing a large body cannot bloat the row.
	if len(message) > 2000 {
		message = message[:2000]
	}

	return q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).FailJob(ctx, dbgen.FailJobParams{
			ID:           job.ID,
			FencingToken: job.FencingToken,
			Backoff:      intervalOf(Backoff(int(job.Attempts))),
			ErrorText:    &message,
			Bury:         bury,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrStaleLease
		}
		return nil
	})
}

// ReapExpired returns jobs whose worker died to the queue, or buries the ones
// with no attempts left.
func (q *Queue) ReapExpired(ctx context.Context) (int64, error) {
	var n int64
	err := q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		n, err = dbgen.New(tx).ReapExpiredLeases(ctx)
		return err
	})
	return n, err
}

// Backoff is the delay before retrying after n failed attempts.
//
// Exponential with full jitter. The jitter matters more than the exponent
// here: without it a provider outage that fails fifty jobs at once has them
// all retry in the same instant, repeatedly, and the recovering provider is
// hit by the whole batch each time.
func Backoff(attempts int) time.Duration {
	const base = 5 * time.Second
	const ceiling = time.Hour

	if attempts < 1 {
		attempts = 1
	}
	// Cap the exponent before shifting: 1<<64 is undefined, and a job with
	// many attempts would otherwise wrap to a tiny delay.
	exp := min(attempts-1, 20)
	delay := time.Duration(math.Min(float64(base)*math.Pow(2, float64(exp)), float64(ceiling)))
	// Jitter only, so crypto-grade randomness would buy nothing here.
	return time.Duration(rand.Int64N(int64(delay)) + int64(base)) //nolint:gosec // G404
}

func intervalOf(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: int64(d / time.Microsecond), Valid: true}
}

// DeadJobs lists jobs that exhausted their attempts. They are kept rather than
// deleted so an operator can see what failed and retry it.
func (q *Queue) DeadJobs(ctx context.Context, limit int32) ([]Job, error) {
	var out []Job
	err := q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListDeadJobs(ctx, limit)
		if err != nil {
			return err
		}
		out = make([]Job, 0, len(rows))
		for _, r := range rows {
			out = append(out, Job{
				ID: r.ID, Kind: r.Kind, HouseholdID: r.HouseholdID,
				Payload: r.Payload, Version: r.PayloadVersion,
				Attempts: r.Attempts, MaxAttempts: r.MaxAttempts,
				FencingToken: r.FencingToken,
			})
		}
		return nil
	})
	return out, err
}

// Retry returns a dead job to the queue with a fresh attempt budget.
func (q *Queue) Retry(ctx context.Context, id int64) error {
	return q.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).RetryDeadJob(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("job %d is not dead", id)
		}
		return nil
	})
}
