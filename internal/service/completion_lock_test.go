package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Complete, skip, and snooze each read the state, decide, and write. The row
// lock makes each of them wait for a change that is not committed yet and
// decide from its result. Without the lock they decide from the old state and
// write over the change.
func TestOccurrenceChangesWaitForAChangeInProgress(t *testing.T) {
	for name, change := range map[string]func(f *fixture, id uuid.UUID) error{
		"complete": func(f *fixture, id uuid.UUID) error {
			_, err := f.tasks.Complete(context.Background(), CompleteInput{
				HouseholdID: f.household, OccurrenceID: id, ActorUserID: &f.user,
				Source: dbgen.CompletionSourceWeb,
			})
			return err
		},
		"skip": func(f *fixture, id uuid.UUID) error {
			_, err := f.tasks.Skip(context.Background(), f.household, id, "")
			return err
		},
		"snooze": func(f *fixture, id uuid.UUID) error {
			_, err := f.tasks.Snooze(context.Background(), f.household, id, f.clock.Now().Add(24*time.Hour))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			task := f.oneTimeTask(t, "Test the sump pump")
			occ := f.unresolved(t, task.ID)[0]

			// Another transaction skips the occurrence and does not commit yet.
			written := make(chan struct{})
			commit := make(chan struct{})
			release := sync.OnceFunc(func() { close(commit) })
			defer release()
			other := make(chan error, 1)
			go func() {
				other <- f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx,
						`UPDATE task_occurrences SET state = 'skipped', terminal_reason = 'skipped' WHERE id = $1`,
						occ.ID); err != nil {
						return err
					}
					close(written)
					<-commit
					return nil
				})
			}()
			select {
			case <-written:
			case err := <-other:
				t.Fatalf("the other transaction ended early: %v", err)
			}

			result := make(chan error, 1)
			go func() { result <- change(f, occ.ID) }()

			// The operation waits for a row lock with or without its own lock:
			// at the read with it, at the write without it.
			var changeErr error
			returned := false
			for waiting := 0; waiting == 0 && !returned; {
				select {
				case changeErr = <-result:
					returned = true
				case <-time.After(10 * time.Millisecond):
				}
				if err := f.db.Raw().QueryRow(ctx,
					`SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&waiting); err != nil {
					t.Fatalf("read pg_locks: %v", err)
				}
			}
			release()
			if err := <-other; err != nil {
				t.Fatalf("the other transaction: %v", err)
			}
			if !returned {
				changeErr = <-result
			}

			var transition *domain.TransitionError
			if !errors.As(changeErr, &transition) || transition.From != domain.StateSkipped {
				t.Fatalf("%s of an occurrence skipped meanwhile = %v, want a refused transition from skipped",
					name, changeErr)
			}
			for _, o := range f.occurrences(t, task.ID) {
				if o.ID == occ.ID && domain.OccurrenceState(o.State) != domain.StateSkipped {
					t.Errorf("state = %s, want skipped", o.State)
				}
			}
		})
	}
}
