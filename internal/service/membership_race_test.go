package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/caldav"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// behind runs op while a transaction that has done hold is still open. It
// commits that transaction once op waits for it, and returns op's error. An op
// that never waits takes no lock that orders it against hold, and that is the
// failure these tests look for.
func behind(t *testing.T, f *fixture, hold func(pgx.Tx) error, op func() error) error {
	t.Helper()
	ctx := context.Background()

	done := make(chan error, 1)
	err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		if err := hold(tx); err != nil {
			return err
		}
		var xid string
		if err := tx.QueryRow(ctx, `SELECT txid_current()::text`).Scan(&xid); err != nil {
			return err
		}

		go func() { done <- op() }()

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
		return errors.New("the operation never waited for the open transaction")
	})
	if err != nil {
		t.Fatalf("held transaction: %v", err)
	}
	return <-done
}

func removal(f *fixture, member uuid.UUID) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		return RemoveMemberTx(context.Background(), tx, f.household, member, dbgen.MemberRoleOwner, nil)
	}
}

func countRows(t *testing.T, f *fixture, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.db.InHousehold(context.Background(), []string{f.household.String()}, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// The API checks the membership before it calls the service. A removal that
// commits after that check has already revoked the member's feeds, so a feed
// created then would be one nothing ever revokes.
func TestFeedCreatedAcrossARemovalIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleMember)
	feeds := NewFeeds(f.db, NewLinks(f.db, f.tasks, f.clock, make([]byte, 32)), f.clock, "https://upkeepd.test")

	err := behind(t, f, removal(f, member), func() error {
		_, _, err := feeds.Create(ctx, NewFeedInput{
			HouseholdID: f.household, Name: "Late", Scope: dbgen.FeedScopeHousehold,
			Visibility: dbgen.FeedVisibilityPrivate, ActionLinks: true, CreatedBy: member,
		})
		return err
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("create across a removal = %v, want ErrForbidden", err)
	}
	if n := countRows(t, f, `SELECT count(*) FROM ics_feeds WHERE household_id = $1`, f.household); n != 0 {
		t.Errorf("%d feeds exist for a removed member", n)
	}

	_, _, err = feeds.Create(ctx, NewFeedInput{
		HouseholdID: f.household, Name: "About them", Scope: dbgen.FeedScopeUser, UserID: &member,
		Visibility: dbgen.FeedVisibilityPrivate, CreatedBy: f.user,
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Errorf("feed about a removed member = %v, want ErrInvalidInput", err)
	}
}

// Discovery waits on the provider with no transaction open, so the member can
// be removed while it runs.
func TestCalDAVConnectAcrossARemovalIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	server := newFakeCalDAV(t)
	c := caldavForTest(t, f, true)

	in := ConnectInput{
		HouseholdID: f.household, UserID: member,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	}
	connect := func() error {
		_, err := c.Connect(ctx, in)
		return err
	}

	if err := connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := connect(); err != nil {
		t.Fatalf("Connect again: %v", err)
	}
	var stored dbgen.CalendarAccount
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		accounts, err := dbgen.New(tx).ListCalendarAccounts(ctx, f.household)
		if err == nil && len(accounts) == 1 {
			stored = accounts[0]
		}
		return err
	}); err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	if _, err := c.clientFor(stored); err != nil {
		t.Fatalf("the password of a reconnected account cannot be read: %v", err)
	}

	// The second connect lands on the existing row, so this covers the reseal
	// as well as the upsert.
	if err := behind(t, f, removal(f, member), connect); !errors.Is(err, ErrForbidden) {
		t.Fatalf("connect across a removal = %v, want ErrForbidden", err)
	}
	if n := countRows(t, f,
		`SELECT count(*) FROM calendar_accounts WHERE household_id = $1 AND revoked_at IS NULL`,
		f.household); n != 0 {
		t.Errorf("%d live accounts belong to a removed member", n)
	}

	demoted := f.addMember(t, dbgen.MemberRoleMember)
	in.UserID = demoted
	if err := connect(); !errors.Is(err, ErrForbidden) {
		t.Errorf("connect below the admin role = %v, want ErrForbidden", err)
	}
}

// A reconnect lands on the existing row and seals the tokens a second time.
// That second write used to be an upsert in a transaction of its own, and it
// restored a row that the member's removal had revoked after the first.
func TestGoogleReconnectAcrossARemovalStaysRevoked(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = io.WriteString(w, `{"access_token":"at","refresh_token":"rt","expires_in":3600,"scope":"`+
				google.ScopeTasks+`"}`)
		case "/userinfo":
			_, _ = io.WriteString(w, `{"email":"someone@example.com"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)

	g := googleForTest(t, f.db)
	g.endpoints = google.Endpoints{TokenURL: provider.URL + "/token", UserInfoURL: provider.URL + "/userinfo"}
	if err := g.Configure(ctx, "client-id", "client-secret", f.user); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	callback := func() (dbgen.CalendarAccount, error) {
		state, hash, err := auth.NewToken()
		if err != nil {
			return dbgen.CalendarAccount{}, err
		}
		if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
			return dbgen.New(tx).CreateOAuthState(ctx, dbgen.CreateOAuthStateParams{
				StateHash: hash, HouseholdID: f.household, UserID: member,
				Provider: dbgen.CalendarProviderGoogle, CodeVerifier: "verifier",
				RedirectUri: "https://upkeepd.test/cb", Surfaces: dbgen.CalendarSurfaceTasks,
				ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
			})
		}); err != nil {
			return dbgen.CalendarAccount{}, err
		}
		return g.CompleteAuth(ctx, member, state, "code")
	}

	first, err := callback()
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	again, err := callback()
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if again.ID != first.ID {
		t.Fatalf("reconnect made a new row %s, want %s", again.ID, first.ID)
	}
	if plain, err := g.cipher.Decrypt(again.RefreshToken, again.ID[:]); err != nil || string(plain) != "rt" {
		t.Fatalf("refresh token after a reconnect = %q, %v; want it readable", plain, err)
	}

	err = behind(t, f, removal(f, member), func() error {
		_, err := callback()
		return err
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("reconnect across a removal = %v, want ErrForbidden", err)
	}
	revoked := func() bool {
		t.Helper()
		return countRows(t, f,
			`SELECT count(*) FROM calendar_accounts WHERE id = $1 AND revoked_at IS NOT NULL`, first.ID) == 1
	}
	if !revoked() {
		t.Fatal("the account is live after its member was removed")
	}

	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).ResealCalendarAccount(ctx, dbgen.ResealCalendarAccountParams{
			HouseholdID: f.household, ID: first.ID, RefreshToken: again.RefreshToken,
		})
		return err
	}); err != nil {
		t.Fatalf("reseal: %v", err)
	}
	if !revoked() {
		t.Error("a reseal restored a revoked account")
	}
}

// The POST read the epoch and then waited for the occurrence. A withdrawal
// could raise the epoch and return in that wait, and the link still completed.
func TestLinkCompletionAcrossAWithdrawalIsRefused(t *testing.T) {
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
	var secret string
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		var err error
		secret, err = links.IssueFor(ctx, dbgen.New(tx), f.household, 0,
			occ.ID, occ.ScheduleRevisionID, map[uuid.UUID]string{})
		return err
	}); err != nil {
		t.Fatalf("issue link: %v", err)
	}

	err = behind(t, f, func(tx pgx.Tx) error {
		return dbgen.New(tx).BumpLinkEpoch(ctx, f.household)
	}, func() error {
		_, err := links.Complete(ctx, secret, nil)
		return err
	})
	if !errors.Is(err, ErrTokenRetired) {
		t.Fatalf("complete across a withdrawal = %v, want ErrTokenRetired", err)
	}
	if n := countRows(t, f, `SELECT count(*) FROM completions WHERE occurrence_id = $1`, occ.ID); n != 0 {
		t.Errorf("a withdrawn link recorded %d completions", n)
	}
}

// The cleanup job loads a revoked account and works from that copy. Another
// administrator can connect the account again before the job gets to it.
func TestCleanupWaitsForAReconnectAndLeavesItAlone(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	stale, _ := seedGoogleAccount(t, f.db, f.household, member, []string{google.ScopeCalendar})

	if err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner, nil); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	g := googleForTest(t, f.db)
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()
	stale = withAccessToken(t, g, stale)

	err := behind(t, f, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.UpsertCalendarAccount(ctx, dbgen.UpsertCalendarAccountParams{
			ID: uuid.New(), HouseholdID: f.household, UserID: &f.user,
			Provider: dbgen.CalendarProviderGoogle, ExternalID: stale.ExternalID,
			DisplayName: "test@example.com", Scopes: stale.Scopes, Surfaces: stale.Surfaces,
		}); err != nil {
			return err
		}
		_, err := q.UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: f.household, AccountID: stale.ID,
			ExternalID: "event-2", CalendarID: "primary",
		})
		return err
	}, func() error {
		return g.RemoveRemote(ctx, discardLog(), stale)
	})
	if err != nil {
		t.Fatalf("RemoveRemote across a reconnect: %v", err)
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Errorf("the cleanup of a reconnected account sent %v", calls)
	}
	if !liveMappings(t, f.db, f.household, stale.ID)["event-2"] {
		t.Error("the cleanup retired a mapping the reconnected account wrote")
	}
}

func TestCleanupStopsBetweenBatchesWhenTheAccountIsReconnected(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	server := newFakeCalDAV(t)
	c := caldavForTest(t, f, true)

	stale, err := c.Connect(ctx, ConnectInput{
		HouseholdID: f.household, UserID: member,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		for i := range cleanupBatch + 5 {
			if _, err := q.UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
				HouseholdID: f.household, AccountID: stale.ID,
				ExternalID: fmt.Sprintf("/cal/chores/%d.ics", i), CalendarID: "/cal/chores/",
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed mappings: %v", err)
	}
	if err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner, nil); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	var once sync.Once
	server.onDelete = func() {
		once.Do(func() {
			if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE calendar_accounts SET revoked_at = NULL WHERE id = $1`, stale.ID)
				return err
			}); err != nil {
				t.Errorf("restore the account: %v", err)
			}
		})
	}

	if err := c.RemoveRemote(ctx, discardLog(), stale); err != nil {
		t.Fatalf("RemoveRemote: %v", err)
	}
	if got := len(server.written(http.MethodDelete)); got != cleanupBatch {
		t.Errorf("%d deletions were sent, want the cleanup to stop after the first batch of %d", got, cleanupBatch)
	}
}

// A calendar home on the configured origin does not rebind the client, and
// the calendar it lists was then stored as the server gave it.
func TestCalDAVCalendarOnAnotherOriginIsRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	server := newFakeCalDAV(t)
	server.calendarHref = "https://elsewhere.example/cal/chores/"
	c := caldavForTest(t, f, true)

	_, err := c.Connect(ctx, ConnectInput{
		HouseholdID: f.household, UserID: f.user,
		ServerURL: server.srv.URL + "/", Username: "u", Password: "p", AllowPrivate: true,
	})
	if !errors.Is(err, ErrInvalidInput) || !errors.Is(err, caldav.ErrForeignOrigin) {
		t.Fatalf("connect to a calendar on another origin = %v, want ErrInvalidInput and ErrForeignOrigin", err)
	}
	if n := countRows(t, f, `SELECT count(*) FROM calendar_accounts WHERE household_id = $1`, f.household); n != 0 {
		t.Errorf("%d accounts were stored", n)
	}

	id := uuid.New()
	sealed, err := c.cipher.Encrypt([]byte("p"), id[:])
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	elsewhere, home := "https://elsewhere.example/cal/chores/", "https://elsewhere.example"
	stored := dbgen.CalendarAccount{
		ID: id, ExternalID: server.srv.URL + "/|u", RefreshToken: sealed, TargetCalendarID: &elsewhere,
	}
	if _, err := c.clientFor(stored); !errors.Is(err, caldav.ErrForeignOrigin) {
		t.Errorf("client for a stored URL on an unrecorded origin = %v, want ErrForeignOrigin", err)
	}
	stored.HomeOrigin = &home
	if _, err := c.clientFor(stored); err != nil {
		t.Errorf("client for a stored URL on the recorded home origin: %v", err)
	}
	other := "https://third.example"
	stored.HomeOrigin = &other
	if _, err := c.clientFor(stored); !errors.Is(err, caldav.ErrForeignOrigin) {
		t.Errorf("client for a stored URL on neither origin = %v, want ErrForeignOrigin", err)
	}
}

// Deleting an account cascades its membership rows away. What the member held
// through them has to go the way it does when a member is removed.
func TestDeletingAnAccountTakesWhatItHeld(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	admin := makeUser(t, f.db, uuid.NewString()+"@example.com")
	makeAdmin(t, f.db, admin.ID)

	other, err := NewHouseholds(f.db).Create(ctx, NewHouseholdInput{
		Name: "Second", Timezone: "UTC", OwnerID: f.user,
	})
	if err != nil {
		t.Fatalf("create second household: %v", err)
	}
	if err := f.db.InHousehold(ctx, []string{other.ID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: other.ID, UserID: member, Role: dbgen.MemberRoleMember,
		})
		return err
	}); err != nil {
		t.Fatalf("join second household: %v", err)
	}

	feeds := NewFeeds(f.db, NewLinks(f.db, f.tasks, f.clock, make([]byte, 32)), f.clock, "https://upkeepd.test")
	for _, householdID := range []uuid.UUID{f.household, other.ID} {
		if _, _, err := feeds.Create(ctx, NewFeedInput{
			HouseholdID: householdID, Name: "Theirs", Scope: dbgen.FeedScopeHousehold,
			Visibility: dbgen.FeedVisibilityPrivate, ActionLinks: true, CreatedBy: member,
		}); err != nil {
			t.Fatalf("create feed: %v", err)
		}
	}
	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household, Title: "Theirs", AssignedTo: &member,
		Schedule: ScheduleInput{
			Kind: domain.KindOneTime, Timezone: "UTC", AllDay: true,
			DueOn: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	account, _ := seedGoogleAccount(t, f.db, f.household, member,
		[]string{google.ScopeCalendar, google.ScopeTasks})

	g := googleForTest(t, f.db)
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()
	refresh, err := g.cipher.Encrypt([]byte("rt"), account.ID[:])
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).ResealCalendarAccount(ctx, dbgen.ResealCalendarAccountParams{
			HouseholdID: f.household, ID: account.ID, RefreshToken: refresh,
		})
		return err
	}); err != nil {
		t.Fatalf("store refresh token: %v", err)
	}

	var queued []uuid.UUID
	err = NewAdmin(f.db, nil).DeleteAccount(ctx, admin.ID, member,
		func(_ context.Context, _ pgx.Tx, householdID, accountID uuid.UUID) error {
			if householdID != f.household {
				t.Errorf("cleanup queued in household %s, want %s", householdID, f.household)
			}
			queued = append(queued, accountID)
			return nil
		})
	if err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if len(queued) != 1 || queued[0] != account.ID {
		t.Fatalf("cleanup queued for %v, want only %s", queued, account.ID)
	}

	var stored dbgen.CalendarAccount
	for _, householdID := range []uuid.UUID{f.household, other.ID} {
		if err := f.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
			q := dbgen.New(tx)
			left, err := q.ListFeeds(ctx, householdID)
			if err != nil {
				return err
			}
			if len(left) != 0 {
				t.Errorf("%d feeds of the deleted account are live in %s", len(left), householdID)
			}
			household, err := q.GetHousehold(ctx, householdID)
			if err != nil {
				return err
			}
			if household.LinkEpoch != 1 {
				t.Errorf("link epoch = %d in %s after the deletion, want 1", household.LinkEpoch, householdID)
			}
			if householdID != f.household {
				return nil
			}
			got, err := q.GetTask(ctx, dbgen.GetTaskParams{HouseholdID: householdID, ID: task.ID})
			if err != nil {
				return err
			}
			if got.AssignedTo != nil {
				t.Errorf("task is still assigned to %s", got.AssignedTo)
			}
			stored, err = q.GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
				HouseholdID: householdID, ID: account.ID,
			})
			return err
		}); err != nil {
			t.Fatalf("read back %s: %v", householdID, err)
		}
	}
	if !stored.RevokedAt.Valid || stored.UserID != nil || stored.RefreshToken == nil {
		t.Fatalf("account after the deletion: revoked = %v, user = %v, has credentials = %v; "+
			"want revoked, no user, and credentials for the cleanup",
			stored.RevokedAt.Valid, stored.UserID, stored.RefreshToken != nil)
	}
	for id, live := range liveMappings(t, f.db, f.household, account.ID) {
		if live {
			t.Errorf("mapping %s is still live", id)
		}
	}

	if err := g.RemoveRemote(ctx, discardLog(), withAccessToken(t, g, stored)); err != nil {
		t.Fatalf("RemoveRemote: %v", err)
	}
	if err := g.ForgetRevoked(ctx, stored); err != nil {
		t.Fatalf("ForgetRevoked: %v", err)
	}
	var deletes, revokes int
	for _, call := range fake.calls() {
		switch {
		case call == "POST /revoke":
			revokes++
		case len(call) > 7 && call[:7] == "DELETE ":
			deletes++
		}
	}
	if deletes != 2 || revokes != 1 {
		t.Errorf("cleanup sent %d deletions and %d grant revocations, want 2 and 1; requests: %v",
			deletes, revokes, fake.calls())
	}
	if n := countRows(t, f, `SELECT count(*) FROM calendar_accounts WHERE id = $1`, account.ID); n != 0 {
		t.Error("the account row is left after its cleanup")
	}
}
