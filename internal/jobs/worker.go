package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Handler runs one job. Returning nil marks it done; returning an error
// schedules a retry until the attempt budget is spent.
type Handler func(ctx context.Context, job Job) error

// Permanent wraps an error that retrying cannot fix, such as a malformed
// payload or a deleted task. It exhausts the attempt budget immediately
// instead of failing identically twenty times over several hours.
type Permanent struct{ Err error }

func (p *Permanent) Error() string { return "permanent: " + p.Err.Error() }
func (p *Permanent) Unwrap() error { return p.Err }

// PermanentError marks err as not worth retrying.
func PermanentError(err error) error { return &Permanent{Err: err} }

// Config tunes the worker pool.
type Config struct {
	// Concurrency is how many jobs run at once.
	Concurrency int
	// BatchSize is how many jobs one claim query takes. Claiming more than
	// Concurrency spends lease time on jobs that are only queued: the lease
	// starts when the batch is claimed, not when a slot frees up.
	BatchSize int32
	// Lease is how long a claim is held. It must comfortably exceed the
	// slowest handler, or a job still running gets reclaimed and run twice.
	Lease time.Duration
	// PollInterval is the fallback when no notification arrives. Notifications
	// are dropped when nobody is listening, so this is what actually
	// guarantees a job runs.
	PollInterval time.Duration
	// ReapInterval is how often abandoned leases are recovered.
	ReapInterval time.Duration
}

func DefaultConfig() Config {
	return Config{
		Concurrency:  4,
		BatchSize:    4,
		Lease:        5 * time.Minute,
		PollInterval: 10 * time.Second,
		ReapInterval: time.Minute,
	}
}

// Worker claims jobs and runs them.
type Worker struct {
	queue    *Queue
	cfg      Config
	log      *slog.Logger
	handlers map[string]Handler

	// listener is a dedicated connection: LISTEN binds to a session, so it
	// cannot share the pooled connections the handlers use.
	listener *pgxpool.Pool
}

func NewWorker(queue *Queue, listener *pgxpool.Pool, cfg Config, log *slog.Logger) *Worker {
	return &Worker{
		queue:    queue,
		cfg:      cfg,
		log:      log,
		handlers: map[string]Handler{},
		listener: listener,
	}
}

// Register attaches a handler to a job kind.
func (w *Worker) Register(kind string, h Handler) { w.handlers[kind] = h }

// Run works the queue until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	wake := make(chan struct{}, 1)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); w.listen(ctx, wake) }()
	go func() { defer wg.Done(); w.reap(ctx) }()

	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()

	for {
		// Drain before waiting: a claim that filled its batch probably means
		// more work is ready, and sleeping first would add needless latency.
		for {
			n, err := w.runBatch(ctx)
			if err != nil {
				if ctx.Err() != nil {
					wg.Wait()
					return nil
				}
				w.log.Error("claim jobs", "error", err)
				break
			}
			if n < max(1, min(int(w.cfg.BatchSize), w.cfg.Concurrency)) {
				break
			}
		}

		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-ticker.C:
		case <-wake:
		}
	}
}

func (w *Worker) runBatch(ctx context.Context) (int, error) {
	// Never claim more than can run at once. A job claimed but waiting for a
	// slot is burning a lease it is not using, and one that waits past it can
	// be reclaimed and run by another worker. At least one either way: a zero
	// here would claim nothing and spin the drain loop for ever.
	batch := max(1, min(w.cfg.BatchSize, int32(w.cfg.Concurrency)))
	claimed, err := w.queue.Claim(ctx, batch, w.cfg.Lease)
	if err != nil {
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}

	// One deadline for the batch, taken when the lease was granted. A batch is
	// larger than the concurrency limit, so the last jobs in it wait for a
	// slot; giving each a fresh lease-length timeout when it finally starts
	// would let it run past the lease it actually holds, and another worker
	// could legitimately claim and run the same job at the same time.
	deadline := time.Now().Add(w.cfg.Lease)

	sem := make(chan struct{}, max(1, w.cfg.Concurrency))
	var wg sync.WaitGroup
	for _, job := range claimed {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			w.runOne(ctx, job, deadline)
		}()
	}
	wg.Wait()
	return len(claimed), nil
}

func (w *Worker) runOne(ctx context.Context, job Job, deadline time.Time) {
	handler, ok := w.handlers[job.Kind]
	if !ok {
		// An unknown kind is usually a downgrade: a newer version enqueued
		// work this binary cannot run. Retrying forever would fill the log, so
		// bury it for an operator to see.
		w.finish(ctx, job, PermanentError(fmt.Errorf("no handler for job kind %q", job.Kind)))
		return
	}

	// Bound the handler by the lease this job actually holds. Running past it
	// means another worker can legitimately claim the same job, so two copies
	// would run at once.
	runCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	start := time.Now()
	err := w.call(runCtx, handler, job)
	w.finish(ctx, job, err)

	level := slog.LevelDebug
	if err != nil {
		level = slog.LevelWarn
	}
	w.log.Log(ctx, level, "job finished",
		"kind", job.Kind,
		"id", job.ID,
		"attempt", job.Attempts,
		"duration", time.Since(start),
		"error", err,
	)
}

// call runs the handler and turns a panic into a failure of that one job. An
// unrecovered panic in a job goroutine ends the process, and the job then
// comes back with each restart.
func (w *Worker) call(ctx context.Context, handler Handler, job Job) (err error) {
	defer func() {
		if p := recover(); p != nil {
			w.log.Error("job panicked",
				"kind", job.Kind,
				"id", job.ID,
				"panic", p,
				"stack", string(debug.Stack()),
			)
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return handler(ctx, job)
}

func (w *Worker) finish(ctx context.Context, job Job, runErr error) {
	// Use a fresh context: shutdown must still record the outcome, or the job
	// looks abandoned and is retried after its lease expires.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	if runErr == nil {
		if err := w.queue.Succeed(ctx, job); err != nil && !errors.Is(err, ErrStaleLease) {
			w.log.Error("mark job succeeded", "id", job.ID, "error", err)
		}
		return
	}

	// Fail inspects the error for Permanent itself. Adjusting job.Attempts
	// here would do nothing: the query compares the row's own attempts column.
	if err := w.queue.Fail(ctx, job, runErr); err != nil && !errors.Is(err, ErrStaleLease) {
		w.log.Error("mark job failed", "id", job.ID, "error", err)
	}
}

// listen wakes the poll loop when work is enqueued.
func (w *Worker) listen(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		if err := w.listenOnce(ctx, wake); err != nil && ctx.Err() == nil {
			// A dropped listener costs latency, never correctness: the poll
			// interval still picks the work up.
			w.log.Warn("job notification listener stopped, falling back to polling", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (w *Worker) listenOnce(ctx context.Context, wake chan<- struct{}) error {
	conn, err := w.listener.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
		return err
	}
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			return err
		}
		select {
		case wake <- struct{}{}:
		default:
			// A wake is already pending; one is as good as many.
		}
	}
}

func (w *Worker) reap(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.ReapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := w.queue.ReapExpired(ctx)
			if err != nil {
				if ctx.Err() == nil {
					w.log.Error("reap expired job leases", "error", err)
				}
				continue
			}
			if n > 0 {
				w.log.Warn("recovered abandoned jobs", "count", n)
			}
		}
	}
}
