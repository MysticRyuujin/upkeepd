package jobs

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// firstInLine is a priority ahead of each job another test left in the queue,
// so one claim takes the jobs of this test.
const firstInLine = -1000

// A batch holds one lease, so each job in it gets the deadline of that lease.
// A deadline taken when a job starts would let the job run past the lease.
func TestJobsOfABatchShareOneDeadline(t *testing.T) {
	q, db := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	cfg := DefaultConfig()
	cfg.Concurrency, cfg.BatchSize = 2, 2
	cfg.Lease = time.Minute

	var mu sync.Mutex
	var deadlines []time.Time
	w := NewWorker(q, db.Raw(), cfg, discard())
	w.Register("test.deadline", func(ctx context.Context, job Job) error {
		var p payload
		if err := job.Decode(&p); err != nil || p.Ref != ref {
			return nil
		}
		deadline, _ := ctx.Deadline()
		mu.Lock()
		deadlines = append(deadlines, deadline)
		mu.Unlock()
		return nil
	})

	for range 2 {
		if err := q.EnqueueNow(ctx, "test.deadline", payload{Ref: ref}, EnqueueOptions{
			Priority: firstInLine,
		}); err != nil {
			t.Fatalf("EnqueueNow: %v", err)
		}
	}
	claimedAt := time.Now()
	if _, err := w.runBatch(ctx); err != nil {
		t.Fatalf("runBatch: %v", err)
	}

	if len(deadlines) != 2 {
		t.Fatalf("jobs of this test in the batch = %d, want 2", len(deadlines))
	}
	if !deadlines[0].Equal(deadlines[1]) {
		t.Errorf("deadlines differ by %s, want one deadline for the batch", deadlines[1].Sub(deadlines[0]).Abs())
	}
	if deadlines[0].IsZero() || deadlines[0].Before(claimedAt.Add(cfg.Lease)) ||
		deadlines[0].After(time.Now().Add(cfg.Lease)) {
		t.Errorf("deadline = %s, want the lease length after the claim", deadlines[0])
	}
}

// Run returns only after a job that is in progress has ended and its outcome
// is stored. The process closes the database pool after Run returns.
func TestRunWaitsForARunningJobAtShutdown(t *testing.T) {
	q, db := newQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ref := uuid.NewString()

	cfg := DefaultConfig()
	cfg.PollInterval = 100 * time.Millisecond
	cfg.ReapInterval = time.Hour

	started := make(chan int64, 1)
	release := make(chan struct{})
	w := NewWorker(q, db.Raw(), cfg, discard())
	w.Register("test.shutdown", func(ctx context.Context, job Job) error {
		var p payload
		if err := job.Decode(&p); err != nil || p.Ref != ref {
			return nil
		}
		started <- job.ID
		<-release
		return nil
	})

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = w.Run(workerCtx)
	}()

	if err := q.EnqueueNow(ctx, "test.shutdown", payload{Ref: ref}, EnqueueOptions{
		Priority: firstInLine,
	}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}
	var jobID int64
	select {
	case jobID = <-started:
	case <-ctx.Done():
		t.Fatal("the job did not start")
	}

	stop()
	select {
	case <-stopped:
		close(release)
		t.Fatal("Run returned while a job was in progress")
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("Run did not return after the job ended")
	}
	var state string
	if err := db.Raw().QueryRow(ctx, `SELECT state::text FROM jobs WHERE id = $1`, jobID).Scan(&state); err != nil {
		t.Fatalf("read the job: %v", err)
	}
	if state != "succeeded" {
		t.Errorf("job state after shutdown = %s, want succeeded", state)
	}
}

// A batch claims no more jobs than can run at once, so no claimed job waits
// for a slot while its lease runs.
func TestBatchClaimsNoMoreThanConcurrency(t *testing.T) {
	q, db := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	cfg := DefaultConfig()
	cfg.Concurrency, cfg.BatchSize = 2, 5

	var mu sync.Mutex
	ran := 0
	w := NewWorker(q, db.Raw(), cfg, discard())
	w.Register("test.batch", func(ctx context.Context, job Job) error {
		var p payload
		if err := job.Decode(&p); err != nil || p.Ref != ref {
			return nil
		}
		mu.Lock()
		ran++
		mu.Unlock()
		return nil
	})

	for range 3 {
		if err := q.EnqueueNow(ctx, "test.batch", payload{Ref: ref}, EnqueueOptions{
			Priority: firstInLine,
		}); err != nil {
			t.Fatalf("EnqueueNow: %v", err)
		}
	}
	n, err := w.runBatch(ctx)
	if err != nil {
		t.Fatalf("runBatch: %v", err)
	}
	if n != cfg.Concurrency || ran != cfg.Concurrency {
		t.Errorf("one batch claimed %d jobs and ran %d of this test, want %d", n, ran, cfg.Concurrency)
	}

	if _, err := w.runBatch(ctx); err != nil {
		t.Fatalf("runBatch: %v", err)
	}
	if ran != 3 {
		t.Errorf("after a second batch, ran %d jobs of this test, want 3", ran)
	}
}
