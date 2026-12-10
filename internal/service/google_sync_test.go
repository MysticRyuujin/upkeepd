package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

const testEventCalendar = "upkeepd-calendar"

// googleSyncFixture is a household with one Google account that syncs against
// a fake Google. An account with the Calendar scope writes to
// testEventCalendar.
func googleSyncFixture(t *testing.T, scopes ...string) (*fixture, *Google, *fakeGoogle, dbgen.CalendarAccount) {
	t.Helper()
	f := newFixture(t)
	ctx := context.Background()

	account, _ := seedGoogleAccount(t, f.db, f.household, f.user, scopes)
	if hasScope(scopes, google.ScopeCalendar) {
		target := testEventCalendar
		if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
			return dbgen.New(tx).SetAccountTargetCalendar(ctx, dbgen.SetAccountTargetCalendarParams{
				HouseholdID: f.household, ID: account.ID, TargetCalendarID: &target,
			})
		}); err != nil {
			t.Fatalf("set the target calendar: %v", err)
		}
		account.TargetCalendarID = &target
	}

	secret := make([]byte, 32)
	g, err := NewGoogle(f.db, NewLinks(f.db, f.tasks, f.clock, secret), f.clock, secret, "https://upkeepd.test")
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	fake := newFakeGoogle(t)
	g.endpoints = fake.endpoints()
	return f, g, fake, withAccessToken(t, g, account)
}

func (f *fixture) calendarAccount(t *testing.T, id uuid.UUID) dbgen.CalendarAccount {
	t.Helper()
	ctx := context.Background()
	var row dbgen.CalendarAccount
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: f.household, ID: id,
		})
		return err
	}); err != nil {
		t.Fatalf("read the account: %v", err)
	}
	return row
}

func refuse(status int, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			return false
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
		return true
	}
}

const (
	rateLimitBody = `{"error":{"code":403,"message":"Rate Limit Exceeded",
		"errors":[{"domain":"usageLimits","reason":"rateLimitExceeded"}]}}`
	disabledAPIBody = `{"error":{"code":403,"status":"PERMISSION_DENIED",
		"message":"Google Tasks API has not been used in project 1 before or it is disabled. Enable it by visiting https://console.developers.google.com/apis/api/tasks.googleapis.com/overview?project=1 then retry.",
		"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED"}]}}`
	missingScopeBody = `{"error":{"code":403,"message":"Insufficient Permission",
		"errors":[{"domain":"global","reason":"insufficientPermissions"}]}}`
)

// Google answers 403 for a spent quota. The account is still good, so it
// stays connected, and the error reaches the job so its backoff applies.
func TestGoogleQuotaFailureIsReturnedAndDoesNotDisconnect(t *testing.T) {
	t.Run("tasks", func(t *testing.T) {
		f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
		f.oneTimeTask(t, "Test the sump pump")
		fake.handle = refuse(http.StatusForbidden, rateLimitBody)

		_, err := g.SyncTasks(context.Background(), discardLog(), account, false)
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || !apiErr.QuotaExceeded() {
			t.Fatalf("SyncTasks = %v, want the quota failure", err)
		}
		if f.calendarAccount(t, account.ID).DisconnectedAt.Valid {
			t.Fatal("a quota failure disconnected the account")
		}
	})

	t.Run("events", func(t *testing.T) {
		f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
		f.oneTimeTask(t, "Test the sump pump")
		f.oneTimeTask(t, "Clean the gutters")
		fake.handle = refuse(http.StatusForbidden, rateLimitBody)

		_, err := g.Push(context.Background(), discardLog(), account)
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || !apiErr.QuotaExceeded() {
			t.Fatalf("Push = %v, want the quota failure", err)
		}
		if f.calendarAccount(t, account.ID).DisconnectedAt.Valid {
			t.Fatal("a quota failure disconnected the account")
		}
		if calls := fake.calls(); len(calls) != 1 {
			t.Errorf("requests after the quota was spent = %d, want the push to stop at the first:\n%s",
				len(calls), strings.Join(calls, "\n"))
		}
	})
}

// An API that is not enabled in the Cloud project is the administrator's to
// fix. The account keeps its grant and shows why its sync fails.
func TestGoogleDisabledAPIIsShownAndDoesNotDisconnect(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
	ctx := context.Background()
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, disabledAPIBody)
		return true
	}

	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err == nil || errors.Is(err, ErrAccountDisconnected) {
		t.Fatalf("SyncTasks = %v, want an error that is not a disconnect", err)
	}
	row := f.calendarAccount(t, account.ID)
	if row.DisconnectedAt.Valid {
		t.Fatal("a disabled API disconnected the account")
	}
	if row.LastError == nil || !strings.Contains(*row.LastError, "not enabled") ||
		!strings.Contains(*row.LastError, "tasks.googleapis.com") {
		t.Fatalf("last_error = %v, want a message that names the API to enable", row.LastError)
	}

	if err := g.ClearError(ctx, row); err != nil {
		t.Fatalf("ClearError: %v", err)
	}
	if row = f.calendarAccount(t, account.ID); row.LastError != nil {
		t.Errorf("last_error after a sync that worked = %q, want none", *row.LastError)
	}
}

func TestGoogleMissingScopeDisconnects(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
	f.oneTimeTask(t, "Test the sump pump")
	fake.handle = refuse(http.StatusForbidden, missingScopeBody)

	if _, err := g.SyncTasks(context.Background(), discardLog(), account, false); !errors.Is(err, ErrAccountDisconnected) {
		t.Fatalf("SyncTasks = %v, want ErrAccountDisconnected", err)
	}
	if !f.calendarAccount(t, account.ID).DisconnectedAt.Valid {
		t.Fatal("a missing scope did not disconnect the account")
	}
}

// Somebody drags Tuesday's event onto the slot next week's occurrence already
// holds. The move cannot be stored, and it must not fail the pull: the sync
// token would stay where it is and every later sync would stop at this event.
func TestRemoteRescheduleOntoATakenSlotDoesNotHoldTheCursor(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	ctx := context.Background()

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
	open := f.unresolved(t, task.ID)
	if len(open) < 2 {
		t.Fatalf("open occurrences = %d, want at least 2", len(open))
	}
	moved, taken := open[0], open[1]
	if !moved.DueAt.Time.Before(taken.DueAt.Time) {
		moved, taken = taken, moved
	}

	eventID := eventIDFor(moved.ID)
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: f.household, AccountID: account.ID, OccurrenceID: &moved.ID,
			ExternalID: eventID, CalendarID: testEventCalendar, PayloadHash: []byte("as last pushed"),
		})
		return err
	}); err != nil {
		t.Fatalf("map the event: %v", err)
	}

	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		_ = json.NewEncoder(w).Encode(google.EventPage{
			Items: []google.Event{{
				ID:     eventID,
				Status: "confirmed",
				Start:  google.EventTime{DateTime: taken.DueAt.Time.Format(time.RFC3339)},
				ExtendedProperties: &google.ExtendedProperties{Private: map[string]string{
					google.MarkerKey: "1", google.MarkerOccurrence: moved.ID.String(),
				}},
			}},
			NextSyncToken: "token-2",
		})
		return true
	}

	if _, err := g.Pull(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("Pull = %v, want nil", err)
	}

	var cursor dbgen.SyncCursor
	var mapping dbgen.ExternalEvent
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		var err error
		if cursor, err = q.GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
			AccountID: account.ID, CalendarID: testEventCalendar,
		}); err != nil {
			return err
		}
		mapping, err = q.GetExternalEventByID(ctx, dbgen.GetExternalEventByIDParams{
			AccountID: account.ID, ExternalID: eventID,
		})
		return err
	}); err != nil {
		t.Fatalf("read the cursor and the mapping: %v", err)
	}
	if cursor.SyncToken == nil || *cursor.SyncToken != "token-2" {
		t.Errorf("sync token = %v, want token-2", cursor.SyncToken)
	}
	// An unchanged hash would make the next push skip the event, and it would
	// stay on the day the occurrence is not on.
	if mapping.PayloadHash != nil {
		t.Error("the payload hash was kept, so the next push would not put the event back")
	}
	for _, occ := range f.unresolved(t, task.ID) {
		if occ.ID == moved.ID && !occ.DueAt.Time.Equal(moved.DueAt.Time) {
			t.Errorf("the occurrence moved to %s", occ.DueAt.Time)
		}
	}
}

// A completed chore's event is kept and marked done. The push must not cancel
// it on the same pass, or on any later one.
func TestCompletedEventIsMarkedDoneAndNotCancelled(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Descale the kettle")

	var mu sync.Mutex
	var patches []google.Event
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost && r.Method != http.MethodPatch {
			return false
		}
		raw, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPatch {
			var event google.Event
			_ = json.Unmarshal(raw, &event)
			mu.Lock()
			patches = append(patches, event)
			mu.Unlock()
		}
		_, _ = w.Write(raw)
		return true
	}

	if res, err := g.Push(ctx, discardLog(), account); err != nil || res.Created != 1 {
		t.Fatalf("first Push = %+v, %v; want one event created", res, err)
	}
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: f.unresolved(t, task.ID)[0].ID,
		Source: dbgen.CompletionSourceWeb, ActorUserID: &f.user,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	for pass := 1; pass <= 2; pass++ {
		if _, err := g.Push(ctx, discardLog(), account); err != nil {
			t.Fatalf("Push %d after the completion: %v", pass, err)
		}
	}

	if len(patches) != 1 || patches[0].Summary != completedSummary("Descale the kettle") ||
		patches[0].ColorID != completedColorID {
		t.Fatalf("patches = %+v, want one that marks the event done", patches)
	}
	for _, call := range fake.calls() {
		if strings.HasPrefix(call, "DELETE ") {
			t.Errorf("the completed event was deleted: %s", call)
		}
	}
	if live := liveMappings(t, f.db, f.household, account.ID); !live[eventIDFor(f.occurrences(t, task.ID)[0].ID)] {
		t.Error("the completed event's mapping was retired")
	}
}

// Deleting a task cascades its occurrences away, which only clears the
// mapping's occurrence. The kept completion has to be retired first, or
// nothing ever deletes it at the provider.
func TestDeletingATaskRetiresItsKeptCompletion(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Descale the kettle")
	account, _ := seedGoogleAccount(t, f.db, f.household, f.user, []string{google.ScopeCalendar})

	occ := f.unresolved(t, task.ID)[0]
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: f.household, AccountID: account.ID, OccurrenceID: &occ.ID,
			ExternalID: "kept", CalendarID: testEventCalendar,
		})
		return err
	}); err != nil {
		t.Fatalf("map the event: %v", err)
	}
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: occ.ID,
		Source: dbgen.CompletionSourceWeb, ActorUserID: &f.user,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !liveMappings(t, f.db, f.household, account.ID)["kept"] {
		t.Fatal("the completion was not kept")
	}

	if err := f.tasks.Delete(ctx, f.household, task.ID, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	live, found := liveMappings(t, f.db, f.household, account.ID)["kept"]
	if !found || live {
		t.Errorf("after the delete, mapping found = %v, live = %v; want it kept and retired", found, live)
	}
}

func (f *fixture) weeklyTask(t *testing.T) dbgen.Task {
	t.Helper()
	task, err := f.tasks.Create(context.Background(), NewTaskInput{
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
	return task
}

// pullMove is a pull in which the user has put the event of occ at start.
func pullMove(
	t *testing.T, f *fixture, g *Google, fake *fakeGoogle,
	account dbgen.CalendarAccount, occ dbgen.TaskOccurrence, start time.Time,
) {
	t.Helper()
	ctx := context.Background()
	eventID := eventIDFor(occ.ID)
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: f.household, AccountID: account.ID, OccurrenceID: &occ.ID,
			ExternalID: eventID, CalendarID: testEventCalendar, PayloadHash: []byte("as last pushed"),
		})
		return err
	}); err != nil {
		t.Fatalf("map the event: %v", err)
	}
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		_ = json.NewEncoder(w).Encode(google.EventPage{
			Items: []google.Event{{
				ID:     eventID,
				Status: "confirmed",
				Start:  google.EventTime{DateTime: start.Format(time.RFC3339)},
				ExtendedProperties: &google.ExtendedProperties{Private: map[string]string{
					google.MarkerKey: "1", google.MarkerOccurrence: occ.ID.String(),
				}},
			}},
			NextSyncToken: "token",
		})
		return true
	}
	if _, err := g.Pull(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("Pull = %v, want nil", err)
	}
}

func (f *fixture) occurrence(t *testing.T, taskID, id uuid.UUID) dbgen.TaskOccurrence {
	t.Helper()
	for _, o := range f.occurrences(t, taskID) {
		if o.ID == id {
			return o
		}
	}
	t.Fatalf("occurrence %s not found", id)
	return dbgen.TaskOccurrence{}
}

func liveAt(occs []dbgen.TaskOccurrence, at time.Time) int {
	n := 0
	for _, o := range occs {
		if o.DueAt.Time.Equal(at) {
			n++
		}
	}
	return n
}

// The user drags one event to the next day. That occurrence stays there, and
// a later projection must not put a second one on the rule's date.
func TestOccurrenceMovedInGoogleIsNotProjectedAgain(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	ctx := context.Background()
	task := f.weeklyTask(t)

	open := f.unresolved(t, task.ID)
	first, second := open[len(open)-1], open[len(open)-2]
	chosen := first.DueAt.Time.Add(24 * time.Hour)
	pullMove(t, f, g, fake, account, first, chosen)

	moved := f.occurrence(t, task.ID, first.ID)
	if !moved.DueAt.Time.Equal(chosen) {
		t.Fatalf("due %s, want the date the user chose, %s", moved.DueAt.Time, chosen)
	}
	if !moved.MovedFromLocal.Valid || !moved.MovedFromLocal.Time.Equal(first.DueLocal.Time) {
		t.Fatalf("moved_from_local = %v, want the rule's date %s", moved.MovedFromLocal, first.DueLocal.Time)
	}

	// A completion projects the schedule again.
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: second.ID, Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	live := f.unresolved(t, task.ID)
	if n := liveAt(live, first.DueAt.Time); n != 0 {
		t.Fatalf("%d occurrences on the rule's date, want none: the chore shows twice", n)
	}
	if len(live) != len(open)-1 {
		t.Errorf("%d live occurrences, want %d", len(live), len(open)-1)
	}
	if n := liveAt(live, second.DueAt.Time.Add(7*24*time.Hour)); n != 1 {
		t.Errorf("%d occurrences on the week after next, want 1: a later date moved", n)
	}

	// The moved occurrence snoozes and completes like any other.
	if _, err := f.tasks.Snooze(ctx, f.household, first.ID, f.clock.Now().Add(time.Hour)); err != nil {
		t.Fatalf("Snooze: %v", err)
	}
	if _, err := f.tasks.Complete(ctx, CompleteInput{
		HouseholdID: f.household, OccurrenceID: first.ID, Source: dbgen.CompletionSourceWeb,
	}); err != nil {
		t.Fatalf("Complete the moved occurrence: %v", err)
	}
	live = f.unresolved(t, task.ID)
	if liveAt(live, first.DueAt.Time)+liveAt(live, chosen) != 0 {
		t.Error("the completed occurrence was projected again")
	}
}

// A second move keeps the rule's date. A move back to it clears the mark.
func TestOccurrenceMovedBackInGoogleIsAnOrdinaryOccurrence(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	task := f.weeklyTask(t)

	open := f.unresolved(t, task.ID)
	first := open[len(open)-1]
	pullMove(t, f, g, fake, account, first, first.DueAt.Time.Add(24*time.Hour))
	pullMove(t, f, g, fake, account, first, first.DueAt.Time.Add(48*time.Hour))
	moved := f.occurrence(t, task.ID, first.ID)
	if !moved.MovedFromLocal.Valid || !moved.MovedFromLocal.Time.Equal(first.DueLocal.Time) {
		t.Fatalf("moved_from_local = %v after a second move, want the rule's date %s",
			moved.MovedFromLocal, first.DueLocal.Time)
	}

	pullMove(t, f, g, fake, account, first, first.DueAt.Time)
	back := f.occurrence(t, task.ID, first.ID)
	if !back.DueAt.Time.Equal(first.DueAt.Time) {
		t.Errorf("due %s, want the rule's date %s", back.DueAt.Time, first.DueAt.Time)
	}
	if back.MovedFromLocal.Valid {
		t.Errorf("moved_from_local = %s after the move back, want none", back.MovedFromLocal.Time)
	}
}

// A skipped moved occurrence still closes the rule's date. A schedule edit
// makes a new revision, and that one projects every date.
func TestScheduleEditProjectsTheDateOfAMovedOccurrence(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	ctx := context.Background()
	task := f.weeklyTask(t)

	open := f.unresolved(t, task.ID)
	first := open[len(open)-1]
	pullMove(t, f, g, fake, account, first, first.DueAt.Time.Add(24*time.Hour))
	if _, err := f.tasks.Skip(ctx, f.household, first.ID, ""); err != nil {
		t.Fatalf("Skip: %v", err)
	}
	if n := liveAt(f.unresolved(t, task.ID), first.DueAt.Time); n != 0 {
		t.Fatalf("%d occurrences on the rule's date after the skip, want none", n)
	}

	if err := f.tasks.Reschedule(ctx, f.household, task.ID, ScheduleInput{
		Kind: domain.KindFixed, Timezone: "America/Chicago",
		LocalTime: 9 * time.Hour, RRule: "FREQ=WEEKLY;BYDAY=TU",
	}); err != nil {
		t.Fatalf("Reschedule: %v", err)
	}
	if n := liveAt(f.unresolved(t, task.ID), first.DueAt.Time); n != 1 {
		t.Errorf("%d occurrences on the rule's date in the new revision, want 1", n)
	}
}

// A chore ticked off in Google Tasks is pulled after the calendar push of the
// same pass. Its event must still be marked done on that pass, not left
// outstanding until the next one.
func TestTasksCompletionMarksTheEventOnTheSamePass(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar, google.ScopeTasks)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Flush the water heater")
	occ := f.unresolved(t, task.ID)[0]

	var mu sync.Mutex
	var eventPatches []google.Event
	completedInTasks := false
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/lists/list-1/tasks" && completedInTasks:
			_ = json.NewEncoder(w).Encode(google.TaskPage{Items: []google.Task{{
				ID:        "gtask-1",
				Notes:     google.TaskMarker + occ.ID.String(),
				Status:    "completed",
				Completed: f.clock.Now().Format(time.RFC3339),
			}}})
			return true
		case r.Method == http.MethodPatch && !strings.HasPrefix(r.URL.Path, "/tasks/"):
			raw, _ := io.ReadAll(r.Body)
			var event google.Event
			_ = json.Unmarshal(raw, &event)
			eventPatches = append(eventPatches, event)
			_, _ = w.Write(raw)
			return true
		case r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/tasks/"):
			_, _ = io.Copy(w, r.Body)
			return true
		}
		return false
	}

	if _, err := g.Push(ctx, discardLog(), account); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}

	mu.Lock()
	completedInTasks = true
	mu.Unlock()
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("SyncTasks with the completion: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(eventPatches) != 1 || eventPatches[0].Summary != completedSummary("Flush the water heater") ||
		eventPatches[0].ColorID != completedColorID {
		t.Fatalf("event patches = %+v, want the event marked done on this pass", eventPatches)
	}
}

// tasksFake serves the Tasks list with whatever task the test sets, and keeps
// the last task Upkeepd wrote so a test can hand it back changed or unchanged.
type tasksFake struct {
	mu      sync.Mutex
	written google.Task
	listed  *google.Task
}

func (tf *tasksFake) handle(w http.ResponseWriter, r *http.Request) bool {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/tasks/lists/list-1/tasks" && tf.listed != nil:
		_ = json.NewEncoder(w).Encode(google.TaskPage{Items: []google.Task{*tf.listed}})
		return true
	case (r.Method == http.MethodPost || r.Method == http.MethodPatch) && strings.HasPrefix(r.URL.Path, "/tasks/lists/list-1/tasks"):
		var task google.Task
		_ = json.NewDecoder(r.Body).Decode(&task)
		task.ID = "gtask-1"
		tf.written = task
		_ = json.NewEncoder(w).Encode(task)
		return true
	}
	return false
}

func (tf *tasksFake) list(task google.Task) {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	tf.listed = &task
}

func (tf *tasksFake) lastWritten() google.Task {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	return tf.written
}

// A due date the user changes in Google Tasks reschedules that occurrence, as
// a moved calendar event does, and keeps its time of day.
func TestMovedGoogleTaskReschedulesTheOccurrence(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Replace the air filter")
	occ := f.unresolved(t, task.ID)[0]

	tf := &tasksFake{}
	fake.handle = tf.handle
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}

	moved := tf.lastWritten()
	moved.Due = google.DueDate(dueDateIn(occ).AddDate(0, 0, 1))
	tf.list(moved)
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("SyncTasks with the move: %v", err)
	}

	got := f.unresolved(t, task.ID)[0]
	if want := occ.DueAt.Time.AddDate(0, 0, 1); !got.DueAt.Time.Equal(want) {
		t.Errorf("due = %s, want the day after, at the same time: %s", got.DueAt.Time, want)
	}
	if tf.lastWritten().Due != moved.Due {
		t.Errorf("task written back with due %s, want the moved date %s", tf.lastWritten().Due, moved.Due)
	}
}

// The task as Upkeepd last wrote it is not a move. A reschedule made in
// Upkeepd reaches Tasks only after the pull, and the pull must not read the
// old date back as the user's choice.
func TestUnchangedGoogleTaskDoesNotUndoALocalReschedule(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Replace the air filter")
	occ := f.unresolved(t, task.ID)[0]

	tf := &tasksFake{}
	fake.handle = tf.handle
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("first SyncTasks: %v", err)
	}

	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE task_occurrences
			SET due_at = due_at + interval '2 days', due_local = due_local + interval '2 days'
			WHERE id = $1`, occ.ID)
		return err
	}); err != nil {
		t.Fatalf("reschedule locally: %v", err)
	}

	tf.list(tf.lastWritten())
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("SyncTasks: %v", err)
	}

	if got, want := f.unresolved(t, task.ID)[0].DueAt.Time, occ.DueAt.Time.AddDate(0, 0, 2); !got.Equal(want) {
		t.Errorf("due = %s, want the local reschedule kept: %s", got, want)
	}
}
