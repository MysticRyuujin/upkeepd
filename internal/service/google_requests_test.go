package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// fakeGoogle stands in for the Calendar and Tasks APIs and records every
// request, so a test can check the calls a sync makes.
type fakeGoogle struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []string
	// handle answers a request in place of the defaults when it returns true.
	handle func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	f := &fakeGoogle{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGoogle) endpoints() google.Endpoints {
	return google.Endpoints{
		CalendarURL: f.srv.URL + "/calendar",
		TasksURL:    f.srv.URL + "/tasks",
		UserInfoURL: f.srv.URL + "/userinfo",
		TokenURL:    f.srv.URL + "/token",
		RevokeURL:   f.srv.URL + "/revoke",
	}
}

func (f *fakeGoogle) serve(w http.ResponseWriter, r *http.Request) {
	call := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.requests = append(f.requests, call)
	handle := f.handle
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case handle != nil && handle(w, r):
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPatch:
		_, _ = io.Copy(w, r.Body)
	case call == "POST /revoke":
	case call == "GET /tasks/users/@me/lists":
		_, _ = io.WriteString(w, `{"items":[{"id":"list-1","title":"Upkeepd"}]}`)
	case call == "GET /tasks/lists/list-1/tasks":
		_, _ = io.WriteString(w, `{"items":[]}`)
	case call == "POST /tasks/lists/list-1/tasks":
		var task google.Task
		_ = json.NewDecoder(r.Body).Decode(&task)
		task.ID = "gtask-1"
		_ = json.NewEncoder(w).Encode(task)
	default:
		f.t.Errorf("unexpected request to the fake Google: %s", call)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeGoogle) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeGoogle) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

// withAccessToken stores a live access token on the account, so the sync uses
// it instead of calling the token endpoint.
func withAccessToken(t *testing.T, g *Google, account dbgen.CalendarAccount) dbgen.CalendarAccount {
	t.Helper()
	sealed, err := g.cipher.Encrypt([]byte("test-access-token"), account.ID[:])
	if err != nil {
		t.Fatalf("seal access token: %v", err)
	}
	account.AccessToken = sealed
	account.TokenExpiresAt = pgtype.Timestamptz{Time: g.clock.Now().Add(time.Hour), Valid: true}
	return account
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestTombstonedItemsAreDeletedThroughTheirOwnAPI checks the request each
// deletion sends, not only the surface decision. A Tasks deletion sent to the
// Calendar API fails, and the failure leaves the mapping in place for ever.
func TestTombstonedItemsAreDeletedThroughTheirOwnAPI(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Deletions", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	account, _ := seedGoogleAccount(t, db, hh.ID, owner.ID,
		[]string{google.ScopeCalendar, google.ScopeTasks})

	fake := newFakeGoogle(t)
	g := googleForTest(t, db)
	g.endpoints = fake.endpoints()

	// Tasks only retires event-1 and stops Push before it writes new events.
	account, err = g.SetSurfaces(ctx, hh.ID, account.ID, dbgen.CalendarSurfaceTasks)
	if err != nil {
		t.Fatalf("SetSurfaces: %v", err)
	}
	if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE external_events SET tombstoned_at = now()
			 WHERE account_id = $1 AND external_id = 'task-1'`, account.ID)
		return err
	}); err != nil {
		t.Fatalf("tombstone task-1: %v", err)
	}

	res, err := g.Push(ctx, discardLog(), withAccessToken(t, g, account))
	if err != nil {
		t.Fatalf("Push: %v", err)
	}

	calls := strings.Join(fake.calls(), "\n")
	for _, want := range []string{
		"DELETE /calendar/calendars/primary/events/event-1",
		"DELETE /tasks/lists/list-1/tasks/task-1",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing request %q; got:\n%s", want, calls)
		}
	}
	if res.Deleted != 2 {
		t.Errorf("Deleted = %d, want 2", res.Deleted)
	}
	if left := liveMappings(t, db, hh.ID, account.ID); len(left) != 0 {
		t.Errorf("mappings left after a confirmed delete: %v", left)
	}
}

// TestUnchangedTaskIsNotSentAgain checks the payload-hash skip at the request
// it saves. Without it every sync patched every open task.
func TestUnchangedTaskIsNotSentAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if _, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Test the sump pump",
		Schedule: ScheduleInput{
			Kind:     domain.KindOneTime,
			Timezone: "America/Chicago",
			AllDay:   true,
			DueOn:    time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
		},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	owner := makeUser(t, f.db, uuid.NewString()+"@example.com")
	account, _ := seedGoogleAccount(t, f.db, f.household, owner.ID, []string{google.ScopeTasks})

	secret := make([]byte, 32)
	g, err := NewGoogle(f.db, NewLinks(f.db, f.tasks, f.clock, secret), f.clock, secret, "https://upkeepd.test")
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()
	account = withAccessToken(t, g, account)

	first, err := g.SyncTasks(ctx, discardLog(), account, false)
	if err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}
	if first.Created != 1 {
		t.Fatalf("first sync Created = %d, want 1; requests:\n%s",
			first.Created, strings.Join(fake.calls(), "\n"))
	}

	fake.reset()
	second, err := g.SyncTasks(ctx, discardLog(), account, false)
	if err != nil {
		t.Fatalf("second SyncTasks: %v", err)
	}
	if second.Created != 0 || second.Updated != 0 {
		t.Errorf("second sync Created = %d, Updated = %d, want 0 and 0",
			second.Created, second.Updated)
	}
	for _, call := range fake.calls() {
		if strings.HasPrefix(call, "POST /tasks/lists/") || strings.HasPrefix(call, "PATCH ") {
			t.Errorf("an unchanged task was sent again: %s", call)
		}
	}
}

// The role is checked when the flow starts, and the user then sits on Google's
// consent screen for as long as they like. Somebody demoted in that time must
// not come back and connect an account.
func TestGoogleConnectRechecksTheRoleAtTheCallback(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	admin := makeUser(t, db, uuid.NewString()+"@example.com")
	households := NewHouseholds(db)
	hh, err := households.Create(ctx, NewHouseholdInput{
		Name: "Reconnect", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	setRole := func(role dbgen.MemberRole) {
		t.Helper()
		if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).AddMember(ctx, dbgen.AddMemberParams{
				HouseholdID: hh.ID, UserID: admin.ID, Role: role,
			})
			return err
		}); err != nil {
			t.Fatalf("set role %s: %v", role, err)
		}
	}
	setRole(dbgen.MemberRoleAdmin)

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

	g := googleForTest(t, db)
	g.endpoints = google.Endpoints{TokenURL: provider.URL + "/token", UserInfoURL: provider.URL + "/userinfo"}
	if err := g.Configure(ctx, "client-id", "client-secret", owner.ID); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	// A state planted directly, because BeginAuth returns it only inside a URL.
	begin := func() string {
		t.Helper()
		state, hash, err := auth.NewToken()
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
			return dbgen.New(tx).CreateOAuthState(ctx, dbgen.CreateOAuthStateParams{
				StateHash: hash, HouseholdID: hh.ID, UserID: admin.ID,
				Provider: dbgen.CalendarProviderGoogle, CodeVerifier: "verifier",
				RedirectUri: "https://upkeepd.test/cb", Surfaces: dbgen.CalendarSurfaceTasks,
				ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
			})
		}); err != nil {
			t.Fatalf("CreateOAuthState: %v", err)
		}
		return state
	}

	state := begin()
	if _, err := g.CompleteAuth(ctx, owner.ID, state, "code"); !errors.Is(err, google.ErrStateInvalid) {
		t.Fatalf("callback as another user = %v, want ErrStateInvalid", err)
	}

	setRole(dbgen.MemberRoleMember)
	if _, err := g.CompleteAuth(ctx, admin.ID, state, "code"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("callback after a demotion = %v, want ErrForbidden", err)
	}

	setRole(dbgen.MemberRoleAdmin)
	account, err := g.CompleteAuth(ctx, admin.ID, begin(), "code")
	if err != nil {
		t.Fatalf("callback as the admin who started: %v", err)
	}
	if account.UserID == nil || *account.UserID != admin.ID || account.HouseholdID != hh.ID {
		t.Errorf("connected for user %s in %s, want %s in %s",
			account.UserID, account.HouseholdID, admin.ID, hh.ID)
	}
}

// A completion link is part of what a task carries, so withdrawing the
// household's links has to reach Google on the next sync. The payload hash
// covers the notes, and the link is in them.
func TestWithdrawnLinksAreRewrittenOnTheNextSync(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if _, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Test the sump pump",
		Schedule: ScheduleInput{
			Kind: domain.KindOneTime, Timezone: "America/Chicago", AllDay: true,
			DueOn: time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC),
		},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	account, _ := seedGoogleAccount(t, f.db, f.household, f.user, []string{google.ScopeTasks})
	secret := make([]byte, 32)
	g, err := NewGoogle(f.db, NewLinks(f.db, f.tasks, f.clock, secret), f.clock, secret, "https://upkeepd.test")
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()
	account = withAccessToken(t, g, account)

	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		return dbgen.New(tx).BumpLinkEpoch(ctx, f.household)
	}); err != nil {
		t.Fatalf("BumpLinkEpoch: %v", err)
	}

	fake.reset()
	second, err := g.SyncTasks(ctx, discardLog(), account, false)
	if err != nil {
		t.Fatalf("second SyncTasks: %v", err)
	}
	if second.Updated != 1 {
		t.Errorf("Updated = %d after the links were withdrawn, want 1; requests:\n%s",
			second.Updated, strings.Join(fake.calls(), "\n"))
	}
}

func TestRevokedGoogleAccountIsEmptiedAndForgotten(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)

	account, _ := seedGoogleAccount(t, f.db, f.household, member,
		[]string{google.ScopeCalendar, google.ScopeTasks})
	kept, _ := seedGoogleAccountAs(t, f.db, f.household, f.user, "owner@example.com",
		[]string{google.ScopeCalendar})

	g := googleForTest(t, f.db)
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()

	if err := g.ForgetRevoked(ctx, account); err != nil {
		t.Fatalf("ForgetRevoked before the removal: %v", err)
	}
	if got, _ := g.ListAccounts(ctx, f.household); len(got) != 2 {
		t.Fatalf("accounts = %d after forgetting one that was never revoked, want 2", len(got))
	}

	var queued []uuid.UUID
	err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner,
		func(_ context.Context, _ pgx.Tx, _, accountID uuid.UUID) error {
			queued = append(queued, accountID)
			return nil
		})
	if err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if len(queued) != 1 || queued[0] != account.ID {
		t.Fatalf("cleanup queued for %v, want only %s", queued, account.ID)
	}

	// Hidden at once, before the cleanup has run, and written to by nothing.
	listed, err := g.ListAccounts(ctx, f.household)
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != kept.ID {
		t.Errorf("accounts listed after the removal = %v, want only the owner's", listed)
	}
	for id, live := range liveMappings(t, f.db, f.household, account.ID) {
		if live {
			t.Errorf("mapping %s is still live on a revoked account", id)
		}
	}
	for id, live := range liveMappings(t, f.db, f.household, kept.ID) {
		if !live {
			t.Errorf("mapping %s on another member's account was retired", id)
		}
	}

	if err := g.RemoveRemote(ctx, discardLog(), withAccessToken(t, g, account)); err != nil {
		t.Fatalf("RemoveRemote: %v", err)
	}
	calls := strings.Join(fake.calls(), "\n")
	for _, want := range []string{
		"DELETE /calendar/calendars/primary/events/event-1",
		"DELETE /tasks/lists/list-1/tasks/task-1",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing request %q; got:\n%s", want, calls)
		}
	}

	if err := g.ForgetRevoked(ctx, account); err != nil {
		t.Fatalf("ForgetRevoked: %v", err)
	}
	err = f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: f.household, ID: account.ID,
		})
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("revoked account after cleanup: %v, want it gone", err)
	}
}

// Whoever reconnects an account holds it from then on, so the cleanup that
// was queued for its first owner must leave it alone.
func TestReconnectingARevokedAccountRestoresIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	member := f.addMember(t, dbgen.MemberRoleAdmin)
	account, _ := seedGoogleAccount(t, f.db, f.household, member, []string{google.ScopeCalendar})

	if err := NewHouseholds(f.db).RemoveMember(ctx, f.household, member, dbgen.MemberRoleOwner, nil); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	again, _ := seedGoogleAccount(t, f.db, f.household, f.user, []string{google.ScopeCalendar})
	if again.ID != account.ID {
		t.Fatalf("reconnect made a new row %s, want %s", again.ID, account.ID)
	}
	if again.RevokedAt.Valid || again.UserID == nil || *again.UserID != f.user {
		t.Errorf("after reconnect revoked = %v, user = %s, want live and %s",
			again.RevokedAt.Valid, again.UserID, f.user)
	}

	g := googleForTest(t, f.db)
	if err := g.ForgetRevoked(ctx, account); err != nil {
		t.Fatalf("ForgetRevoked: %v", err)
	}
	if got, _ := g.ListAccounts(ctx, f.household); len(got) != 1 {
		t.Errorf("accounts = %d after a late cleanup, want the reconnected one", len(got))
	}
}
