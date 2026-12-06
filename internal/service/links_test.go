package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// A household that has never withdrawn its links is at epoch zero, and its
// links are already printed into calendars. The derivation there must not
// move by a byte.
func TestEpochZeroLinkKeepsItsDerivation(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	links := NewLinks(nil, nil, nil, secret)
	occurrence := uuid.MustParse("6f1c2c9e-2f0b-4f43-9b61-0d6f3a1c7e55")

	mac := hmac.New(sha256.New, auth.DeriveKey(secret, "completion-links"))
	mac.Write(occurrence[:])
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	if got := links.secretFor(occurrence, 0); got != want {
		t.Errorf("epoch 0 link = %q, want %q", got, want)
	}
	first, second := links.secretFor(occurrence, 1), links.secretFor(occurrence, 2)
	if first == want || second == want || first == second {
		t.Errorf("links at epochs 0, 1, 2 are not all different: %q %q %q", want, first, second)
	}
}

// A feed render that read the epoch before the links were withdrawn writes its
// tokens after, and the write clears revoked_at. The epoch on the token is
// what still refuses it.
func TestLinkIssuedAtAnOldEpochDoesNotAct(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	links := NewLinks(f.db, f.tasks, f.clock, make([]byte, 32))

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	occ := f.occurrences(t, task.ID)[0]

	issue := func(epoch int32) string {
		t.Helper()
		var secret string
		if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
			var err error
			secret, err = links.IssueFor(ctx, dbgen.New(tx), f.household, epoch,
				occ.ID, occ.ScheduleRevisionID, map[uuid.UUID]string{})
			return err
		}); err != nil {
			t.Fatalf("issue link: %v", err)
		}
		return secret
	}

	old := issue(0)
	if _, err := links.Resolve(ctx, old); err != nil {
		t.Fatalf("resolve before the links were withdrawn: %v", err)
	}

	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).BumpLinkEpoch(ctx, f.household)
	}); err != nil {
		t.Fatalf("BumpLinkEpoch: %v", err)
	}
	if late := issue(0); late != old {
		t.Fatalf("the late render issued %q, want the same link %q", late, old)
	}

	if _, err := links.Resolve(ctx, old); !errors.Is(err, ErrTokenRetired) {
		t.Errorf("resolve at an old epoch = %v, want ErrTokenRetired", err)
	}
	if _, err := links.Complete(ctx, old, nil); !errors.Is(err, ErrTokenRetired) {
		t.Errorf("complete at an old epoch = %v, want ErrTokenRetired", err)
	}
	// The check inside the completing transaction, for a link withdrawn after
	// its lookup.
	stale := int32(0)
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: occ.ID,
		Source: dbgen.CompletionSourceLink, LinkEpoch: &stale,
	}); !errors.Is(err, ErrTokenRetired) {
		t.Errorf("completion carrying an old epoch = %v, want ErrTokenRetired", err)
	}

	current := issue(1)
	if current == old {
		t.Fatal("the link did not change with the epoch")
	}
	if res, err := links.Complete(ctx, current, nil); err != nil || res.AlreadyComplete {
		t.Errorf("complete at the current epoch = %+v, %v", res, err)
	}
}

// Render checks the feed in one transaction and issues links in a second. A
// revoke that commits between the two has already raised the epoch, so a
// render that went on would issue live links for a feed that is gone.
func TestRenderStopsWhenTheFeedIsRevokedUnderIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	links := NewLinks(f.db, f.tasks, f.clock, make([]byte, 32))
	feeds := NewFeeds(f.db, links, f.clock, "https://upkeepd.test")

	if _, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Bins out",
		Schedule: ScheduleInput{
			Kind: domain.KindFixed, Timezone: "America/Chicago",
			LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
		},
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	feed, url, err := feeds.Create(ctx, NewFeedInput{
		HouseholdID: f.household, Name: "Kitchen", Scope: dbgen.FeedScopeHousehold,
		Visibility: dbgen.FeedVisibilityPrivate, ActionLinks: true, CreatedBy: f.user,
	})
	if err != nil {
		t.Fatalf("create feed: %v", err)
	}
	secret := url[len("https://upkeepd.test/feed/") : len(url)-len(".ics")]

	// The revoke holds the feed row while the render starts. The render has
	// already passed its first check when it waits for that lock.
	rendered := make(chan error, 1)
	err = f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.RevokeFeed(ctx, dbgen.RevokeFeedParams{HouseholdID: f.household, ID: feed.ID}); err != nil {
			return err
		}
		if err := q.BumpLinkEpoch(ctx, f.household); err != nil {
			return err
		}
		var xid string
		if err := tx.QueryRow(ctx, `SELECT txid_current()::text`).Scan(&xid); err != nil {
			return err
		}

		go func() {
			_, err := feeds.Render(ctx, secret)
			rendered <- err
		}()

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var waiting int
			if err := f.db.Unscoped(ctx, func(other pgx.Tx) error {
				return other.QueryRow(ctx,
					`SELECT count(*) FROM pg_locks
					 WHERE NOT granted AND locktype = 'transactionid' AND transactionid::text = $1`,
					xid).Scan(&waiting)
			}); err != nil {
				return err
			}
			if waiting > 0 {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return errors.New("the render never waited for the feed row")
	})
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if err := <-rendered; !errors.Is(err, ErrFeedUnknown) {
		t.Fatalf("render across a revoke = %v, want ErrFeedUnknown", err)
	}
	var tokens int
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM completion_tokens WHERE household_id = $1 AND link_epoch = 1`,
			f.household).Scan(&tokens)
	}); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if tokens != 0 {
		t.Errorf("%d links were issued at the new epoch for a revoked feed", tokens)
	}
}
