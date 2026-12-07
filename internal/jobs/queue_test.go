package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func newQueue(t *testing.T) (*Queue, *store.Pool) {
	t.Helper()
	db := store.OpenTestPool(t)
	return NewQueue(db), db
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type payload struct {
	Ref string `json:"ref"`
}

func TestEnqueueAndClaim(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	if err := q.EnqueueNow(ctx, "test.echo", payload{Ref: ref}, EnqueueOptions{}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	claimed := claimRef(t, q, ref)
	if claimed.Kind != "test.echo" {
		t.Errorf("kind = %q, want test.echo", claimed.Kind)
	}
	if claimed.Attempts != 1 {
		t.Errorf("attempts = %d, want 1 on first claim", claimed.Attempts)
	}
	if claimed.FencingToken == 0 {
		t.Error("fencing token was not issued")
	}
	if err := q.Succeed(ctx, claimed); err != nil {
		t.Errorf("Succeed: %v", err)
	}
}

// claimRef drains the queue until it finds the job carrying ref. Tests share a
// database, so other jobs may be present.
func claimRef(t *testing.T, q *Queue, ref string) Job {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		claimed, err := q.Claim(ctx, 50, time.Minute)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		for _, j := range claimed {
			var p payload
			if err := j.Decode(&p); err == nil && p.Ref == ref {
				return j
			}
			// Release anything that is not ours so it stays available.
			_ = q.Fail(ctx, j, errors.New("not this test's job"))
		}
		if len(claimed) == 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Fatalf("job %s was never claimed", ref)
	return Job{}
}

// TestClaimIsExclusive is the property the whole queue rests on: two workers
// pulling at once must never get the same row.
func TestClaimIsExclusive(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()

	const jobs = 40
	ref := uuid.NewString()
	for range jobs {
		if err := q.EnqueueNow(ctx, "test.exclusive", payload{Ref: ref}, EnqueueOptions{}); err != nil {
			t.Fatalf("EnqueueNow: %v", err)
		}
	}

	var mu sync.Mutex
	seen := map[int64]int{}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				claimed, err := q.Claim(ctx, 5, time.Minute)
				if err != nil {
					return
				}
				mu.Lock()
				for _, j := range claimed {
					seen[j.ID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	for id, count := range seen {
		if count > 1 {
			t.Errorf("job %d was claimed %d times; SKIP LOCKED did not hold", id, count)
		}
	}
}

func TestDedupeKeyCollapsesPendingWork(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	key := "sync:" + uuid.NewString()
	ref := uuid.NewString()

	for range 5 {
		if err := q.EnqueueNow(ctx, "test.dedupe", payload{Ref: ref}, EnqueueOptions{
			DedupeKey: key,
		}); err != nil {
			t.Fatalf("EnqueueNow: %v", err)
		}
	}

	var found int
	claimed, err := q.Claim(ctx, 100, time.Minute)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	for _, j := range claimed {
		var p payload
		if err := j.Decode(&p); err == nil && p.Ref == ref {
			found++
		}
	}
	// Five enqueues of the same logical work must leave one job, or a busy
	// sync loop floods the queue with duplicates of itself.
	if found != 1 {
		t.Errorf("claimed %d jobs for one dedupe key, want 1", found)
	}
}

func TestStaleLeaseIsRejected(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	if err := q.EnqueueNow(ctx, "test.stale", payload{Ref: ref}, EnqueueOptions{}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}
	job := claimRef(t, q, ref)

	// Simulate a worker that stalled past its lease: the row was reclaimed and
	// its fencing token moved on, so this worker's late result must not land.
	stale := job
	stale.FencingToken = job.FencingToken - 1

	if err := q.Succeed(ctx, stale); !errors.Is(err, ErrStaleLease) {
		t.Errorf("Succeed with a stale token returned %v, want ErrStaleLease", err)
	}
	if err := q.Fail(ctx, stale, errors.New("late")); !errors.Is(err, ErrStaleLease) {
		t.Errorf("Fail with a stale token returned %v, want ErrStaleLease", err)
	}
}

func TestAbandonedLeaseIsReclaimed(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	if err := q.EnqueueNow(ctx, "test.abandoned", payload{Ref: ref}, EnqueueOptions{}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	// A one-nanosecond lease stands in for a worker that died holding the job.
	var claimed Job
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && claimed.ID == 0 {
		batch, err := q.Claim(ctx, 50, time.Nanosecond)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		for _, j := range batch {
			var p payload
			if err := j.Decode(&p); err == nil && p.Ref == ref {
				claimed = j
			}
		}
	}
	if claimed.ID == 0 {
		t.Fatal("job was never claimed")
	}

	if _, err := q.ReapExpired(ctx); err != nil {
		t.Fatalf("ReapExpired: %v", err)
	}

	// It must come back, or a crashed worker loses the job silently.
	again := claimRef(t, q, ref)
	if again.ID != claimed.ID {
		t.Errorf("reclaimed job %d, want the abandoned %d", again.ID, claimed.ID)
	}
	if again.FencingToken <= claimed.FencingToken {
		t.Error("fencing token did not advance on reclaim, so the dead worker could still commit")
	}
}

// A job that kills its worker never reports a failure, so the reaper is the
// only place its attempts can run out.
func TestAbandonedLeaseOutOfAttemptsIsBuried(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	if err := q.EnqueueNow(ctx, "test.abandoned", payload{Ref: ref}, EnqueueOptions{
		MaxAttempts: 1,
	}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	var claimed Job
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && claimed.ID == 0 {
		batch, err := q.Claim(ctx, 50, time.Nanosecond)
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		for _, j := range batch {
			var p payload
			if err := j.Decode(&p); err == nil && p.Ref == ref {
				claimed = j
			}
		}
	}
	if claimed.ID == 0 {
		t.Fatal("job was never claimed")
	}

	if _, err := q.ReapExpired(ctx); err != nil {
		t.Fatalf("ReapExpired: %v", err)
	}

	dead := false
	for _, j := range listDead(t, q) {
		if j.ID == claimed.ID {
			dead = true
		}
	}
	if !dead {
		t.Error("a job abandoned on its last attempt went back to the queue")
	}
}

func TestPanickingJobFailsAndIsRetried(t *testing.T) {
	q, db := newQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ref := uuid.NewString()
	var attempts atomic.Int32
	done := make(chan struct{})
	var once sync.Once

	cfg := DefaultConfig()
	cfg.PollInterval = 100 * time.Millisecond
	cfg.ReapInterval = time.Hour

	w := NewWorker(q, db.Raw(), cfg, discard())
	w.Register("test.panic", func(ctx context.Context, job Job) error {
		var p payload
		if err := job.Decode(&p); err != nil || p.Ref != ref {
			return nil
		}
		if attempts.Add(1) < 2 {
			panic("handler bug")
		}
		once.Do(func() { close(done) })
		return nil
	})

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	go w.Run(workerCtx)

	if err := q.EnqueueNow(ctx, "test.panic", payload{Ref: ref}, EnqueueOptions{}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	// The panic is on a worker goroutine. Unrecovered, it ends the test
	// binary, so reaching the second run is the assertion.
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("the job was not retried after it panicked; ran %d times", attempts.Load())
	}
}

func TestWorkerRunsAndRetries(t *testing.T) {
	q, db := newQueue(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ref := uuid.NewString()
	var attempts atomic.Int32
	done := make(chan struct{})
	var once sync.Once

	cfg := DefaultConfig()
	cfg.PollInterval = 100 * time.Millisecond
	cfg.ReapInterval = time.Hour

	w := NewWorker(q, db.Raw(), cfg, discard())
	w.Register("test.retry", func(ctx context.Context, job Job) error {
		var p payload
		if err := job.Decode(&p); err != nil || p.Ref != ref {
			return nil
		}
		if attempts.Add(1) < 2 {
			return errors.New("transient")
		}
		once.Do(func() { close(done) })
		return nil
	})

	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	go w.Run(workerCtx)

	if err := q.EnqueueNow(ctx, "test.retry", payload{Ref: ref}, EnqueueOptions{}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("handler never succeeded; ran %d times", attempts.Load())
	}
	if got := attempts.Load(); got < 2 {
		t.Errorf("handler ran %d times, want a retry after the first failure", got)
	}
}

func TestBackoffGrowsAndIsJittered(t *testing.T) {
	// Growth: a persistent failure must back off rather than hammer.
	early := Backoff(1)
	late := Backoff(10)
	if late <= early {
		t.Errorf("backoff did not grow: attempt 1 = %s, attempt 10 = %s", early, late)
	}

	// Ceiling: it must not grow without bound, or a job effectively stops.
	if capped := Backoff(1000); capped > 2*time.Hour {
		t.Errorf("backoff = %s at attempt 1000, want it capped", capped)
	}

	// Jitter: without it, a provider outage that fails many jobs at once has
	// them all retry in the same instant, forever.
	seen := map[time.Duration]bool{}
	for range 50 {
		seen[Backoff(5)] = true
	}
	if len(seen) < 10 {
		t.Errorf("only %d distinct backoffs in 50 draws; jitter is not working", len(seen))
	}
}

func TestPermanentErrorIsNotRetried(t *testing.T) {
	q, _ := newQueue(t)
	ctx := context.Background()
	ref := uuid.NewString()

	if err := q.EnqueueNow(ctx, "test.permanent", payload{Ref: ref}, EnqueueOptions{
		MaxAttempts: 20,
	}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}
	job := claimRef(t, q, ref)

	// A malformed payload cannot become valid by waiting, so it must be buried
	// at once rather than fail identically twenty times over several hours.
	if err := q.Fail(ctx, job, PermanentError(errors.New("bad payload"))); err != nil {
		t.Fatalf("Fail: %v", err)
	}

	dead := false
	for _, j := range listDead(t, q) {
		if j.ID == job.ID {
			dead = true
		}
	}
	if !dead {
		t.Error("a job out of attempts was not buried as dead")
	}
}

func listDead(t *testing.T, q *Queue) []Job {
	t.Helper()
	rows, err := q.DeadJobs(context.Background(), 200)
	if err != nil {
		t.Fatalf("DeadJobs: %v", err)
	}
	return rows
}

// TestHouseholdScopedJobsAreClaimable pins a bug that was silent and severe.
//
// The queue was originally under household row-level security. A worker claims
// jobs without a household scope, because it cannot know which tenant a job
// belongs to until it reads one, so every job carrying a household_id was
// invisible and would have sat pending forever. Nothing surfaced it because
// the first jobs written were instance-wide, with a null household; the first
// tenant-scoped job, a reminder, would simply never have run.
func TestHouseholdScopedJobsAreClaimable(t *testing.T) {
	q, db := newQueue(t)
	ctx := context.Background()

	householdID := uuid.New()
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID: householdID, Name: "Scoped", Timezone: "UTC",
			Locale: "en-US", UnitSystem: "metric",
		})
		return err
	}); err != nil {
		t.Fatalf("create household: %v", err)
	}

	ref := uuid.NewString()
	if err := q.EnqueueNow(ctx, "test.scoped", payload{Ref: ref}, EnqueueOptions{
		HouseholdID: &householdID,
	}); err != nil {
		t.Fatalf("EnqueueNow: %v", err)
	}

	// The worker claims unscoped. This must find it.
	job := claimRef(t, q, ref)
	if job.HouseholdID == nil || *job.HouseholdID != householdID {
		t.Errorf("claimed job household = %v, want %s", job.HouseholdID, householdID)
	}
	if err := q.Succeed(ctx, job); err != nil {
		t.Errorf("Succeed: %v", err)
	}
}
