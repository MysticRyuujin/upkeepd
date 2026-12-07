package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// refuseOccurrenceWrites makes the database refuse each update of one
// occurrence, with an error that is not a constraint violation, until the
// returned function is called.
func refuseOccurrenceWrites(t *testing.T, f *fixture, occurrenceID uuid.UUID) (allow func()) {
	t.Helper()
	ctx := context.Background()
	name := "test_refuse_" + strings.ReplaceAll(occurrenceID.String(), "-", "")
	for _, ddl := range []string{
		`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS
		 $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`,
		`CREATE TRIGGER ` + name + ` BEFORE UPDATE ON task_occurrences FOR EACH ROW
		 WHEN (OLD.id = '` + occurrenceID.String() + `') EXECUTE FUNCTION ` + name + `()`,
	} {
		if _, err := f.db.Raw().Exec(ctx, ddl); err != nil {
			t.Fatalf("refuse occurrence writes: %v", err)
		}
	}
	allow = func() {
		for _, ddl := range []string{
			`DROP TRIGGER IF EXISTS ` + name + ` ON task_occurrences`,
			`DROP FUNCTION IF EXISTS ` + name + `()`,
		} {
			if _, err := f.db.Raw().Exec(ctx, ddl); err != nil {
				t.Errorf("allow occurrence writes: %v", err)
			}
		}
	}
	t.Cleanup(allow)
	return allow
}

// syncCursor reads the cursor of one calendar or task list. found is false
// when the account has none.
func (f *fixture) syncCursor(t *testing.T, accountID uuid.UUID, calendarID string) (cursor dbgen.SyncCursor, found bool) {
	t.Helper()
	ctx := context.Background()
	err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		var err error
		cursor, err = dbgen.New(tx).GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
			AccountID: accountID, CalendarID: calendarID,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return cursor, false
	}
	if err != nil {
		t.Fatalf("read the cursor: %v", err)
	}
	return cursor, true
}

// Google reports a change once for each sync token. A pull that cannot apply
// an event must fail and keep its token, so the job reads the event again.
func TestGoogleCalendarPullKeepsItsTokenWhenAnEventIsNotApplied(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeCalendar)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Test the sump pump")
	occ := f.unresolved(t, task.ID)[0]

	eventID := eventIDFor(occ.ID)
	if err := f.db.InHousehold(ctx, f.household, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
			HouseholdID: f.household, AccountID: account.ID, OccurrenceID: &occ.ID,
			ExternalID: eventID, CalendarID: testEventCalendar,
		})
		return err
	}); err != nil {
		t.Fatalf("map the event: %v", err)
	}
	movedTo := occ.DueAt.Time.Add(48 * time.Hour)
	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		_ = json.NewEncoder(w).Encode(google.EventPage{
			Items: []google.Event{{
				ID:     eventID,
				Status: "confirmed",
				Start:  google.EventTime{DateTime: movedTo.Format(time.RFC3339)},
				ExtendedProperties: &google.ExtendedProperties{Private: map[string]string{
					google.MarkerKey: "1", google.MarkerOccurrence: occ.ID.String(),
				}},
			}},
			NextSyncToken: "token-2",
		})
		return true
	}

	allow := refuseOccurrenceWrites(t, f, occ.ID)
	if _, err := g.Pull(ctx, discardLog(), account, false); err == nil {
		t.Fatal("a pull that could not apply an event reported success")
	}
	if cursor, found := f.syncCursor(t, account.ID, testEventCalendar); found && cursor.SyncToken != nil {
		t.Fatalf("sync token = %q, want none stored while the event is retried", *cursor.SyncToken)
	}

	allow()
	if _, err := g.Pull(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("Pull after the fault = %v, want nil", err)
	}
	if cursor, _ := f.syncCursor(t, account.ID, testEventCalendar); cursor.SyncToken == nil || *cursor.SyncToken != "token-2" {
		t.Errorf("sync token = %v, want token-2", cursor.SyncToken)
	}
	if got := f.unresolved(t, task.ID)[0].DueAt.Time; !got.Equal(movedTo) {
		t.Errorf("due = %s, want the move applied on the retry: %s", got, movedTo)
	}
}

// The Tasks cursor is a time, and a later pull asks only for tasks updated
// after it. A pull that cannot apply a task must fail and keep its cursor.
func TestGoogleTasksPullKeepsItsCursorWhenATaskIsNotApplied(t *testing.T) {
	f, g, fake, account := googleSyncFixture(t, google.ScopeTasks)
	ctx := context.Background()
	task := f.oneTimeTask(t, "Test the sump pump")
	occ := f.unresolved(t, task.ID)[0]

	fake.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/tasks/lists/list-1/tasks" {
			return false
		}
		_ = json.NewEncoder(w).Encode(google.TaskPage{Items: []google.Task{{
			ID:        "gtask-1",
			Notes:     google.TaskMarker + occ.ID.String(),
			Status:    "completed",
			Completed: f.clock.Now().Format(time.RFC3339),
		}}})
		return true
	}
	cursorKey := taskSurfacePrefix + "list-1"

	allow := refuseOccurrenceWrites(t, f, occ.ID)
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err == nil {
		t.Fatal("a sync that could not apply a task reported success")
	}
	if cursor, found := f.syncCursor(t, account.ID, cursorKey); found {
		t.Fatalf("cursor stored at %s, want none while the task is retried", cursor.LastSyncedAt.Time)
	}

	allow()
	if _, err := g.SyncTasks(ctx, discardLog(), account, false); err != nil {
		t.Fatalf("SyncTasks after the fault = %v, want nil", err)
	}
	if _, found := f.syncCursor(t, account.ID, cursorKey); !found {
		t.Error("no cursor stored after a pull that applied every task")
	}
	for _, o := range f.occurrences(t, task.ID) {
		if o.ID == occ.ID && domain.OccurrenceState(o.State) != domain.StateCompleted {
			t.Errorf("state = %s, want the completion applied on the retry", o.State)
		}
	}
}
