package service

import (
	"context"
	"encoding/json"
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
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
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

	first, err := g.SyncTasks(ctx, discardLog(), account)
	if err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}
	if first.Created != 1 {
		t.Fatalf("first sync Created = %d, want 1; requests:\n%s",
			first.Created, strings.Join(fake.calls(), "\n"))
	}

	fake.reset()
	second, err := g.SyncTasks(ctx, discardLog(), account)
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
