package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// TestSurfacesFromScopesFollowsWhatGoogleGranted pins the ceiling.
//
// A user can untick either permission on the consent screen, so this reports
// what an account may write. Granting nothing has to report nothing: reading
// it as events would let a grant of no access at all pass for one that can
// write to a calendar.
func TestSurfacesFromScopesFollowsWhatGoogleGranted(t *testing.T) {
	for name, tc := range map[string]struct {
		scopes []string
		want   dbgen.CalendarSurface
	}{
		"both granted":    {[]string{google.ScopeCalendar, google.ScopeTasks}, dbgen.CalendarSurfaceBoth},
		"calendar only":   {[]string{google.ScopeCalendar}, dbgen.CalendarSurfaceEvents},
		"tasks only":      {[]string{google.ScopeTasks}, dbgen.CalendarSurfaceTasks},
		"neither granted": {nil, ""},
		"unrelated only":  {[]string{google.ScopeUserinfoEmail}, ""},
	} {
		if got := SurfacesFromScopes(tc.scopes); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// TestNarrowSurfacesKeepsTheChoice is the half the derivation cannot do.
//
// Both scopes are requested on every connect, so the grant alone cannot tell
// somebody who wanted only tasks from somebody who wanted both. The choice
// decides, and the grant only ever takes away.
func TestNarrowSurfacesKeepsTheChoice(t *testing.T) {
	const (
		events = dbgen.CalendarSurfaceEvents
		tasks  = dbgen.CalendarSurfaceTasks
		both   = dbgen.CalendarSurfaceBoth
	)
	for name, tc := range map[string]struct {
		want, permitted, expect dbgen.CalendarSurface
	}{
		"tasks chosen, both granted":    {tasks, both, tasks},
		"events chosen, both granted":   {events, both, events},
		"both chosen, both granted":     {both, both, both},
		"both chosen, tasks granted":    {both, tasks, tasks},
		"both chosen, events granted":   {both, events, events},
		"tasks chosen, events granted":  {tasks, events, ""},
		"events chosen, tasks granted":  {events, tasks, ""},
		"anything chosen, none granted": {both, "", ""},
	} {
		if got := NarrowSurfaces(tc.want, tc.permitted); got != tc.expect {
			t.Errorf("%s: got %q, want %q", name, got, tc.expect)
		}
	}
}

// seedGoogleAccount plants a connected Google account with mappings on both
// surfaces, which is what a household that has synced once looks like.
func seedGoogleAccount(
	t *testing.T, db *store.Pool, householdID, userID uuid.UUID, scopes []string,
) (dbgen.CalendarAccount, uuid.UUID) {
	t.Helper()
	return seedGoogleAccountAs(t, db, householdID, userID, "primary", scopes)
}

func seedGoogleAccountAs(
	t *testing.T, db *store.Pool, householdID, userID uuid.UUID, externalID string, scopes []string,
) (dbgen.CalendarAccount, uuid.UUID) {
	t.Helper()
	ctx := context.Background()

	var account dbgen.CalendarAccount
	occurrenceID := uuid.New()

	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		var err error
		account, err = q.UpsertCalendarAccount(ctx, dbgen.UpsertCalendarAccountParams{
			ID:          uuid.New(),
			HouseholdID: householdID, UserID: &userID,
			Provider:   dbgen.CalendarProviderGoogle,
			ExternalID: externalID, DisplayName: "test@example.com",
			Scopes:   scopes,
			Surfaces: SurfacesFromScopes(scopes),
		})
		if err != nil {
			return err
		}

		// One mapping per surface. occurrence_id is left null: the foreign key
		// wants a real occurrence, and what is under test is which rows the
		// tombstone touches, not what they point at.
		for _, m := range []struct{ external, calendar string }{
			{"event-1", "primary"},
			{"task-1", taskSurfacePrefix + "list-1"},
		} {
			if _, err := q.UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
				HouseholdID: householdID, AccountID: account.ID,
				ExternalID: m.external, CalendarID: m.calendar,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed google account: %v", err)
	}
	return account, occurrenceID
}

func liveMappings(t *testing.T, db *store.Pool, householdID, accountID uuid.UUID) map[string]bool {
	t.Helper()
	ctx := context.Background()

	out := map[string]bool{}
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT external_id, tombstoned_at IS NULL FROM external_events
			 WHERE household_id = $1 AND account_id = $2`, householdID, accountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var live bool
			if err := rows.Scan(&id, &live); err != nil {
				return err
			}
			out[id] = live
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read mappings: %v", err)
	}
	return out
}

func googleForTest(t *testing.T, db *store.Pool) *Google {
	t.Helper()
	g, err := NewGoogle(db, nil, domain.SystemClock(), make([]byte, 32), "https://upkeepd.test")
	if err != nil {
		t.Fatalf("NewGoogle: %v", err)
	}
	return g
}

// TestNarrowingSurfacesRetiresTheOneDropped is the point of the whole feature.
//
// Turning a surface off has to take back what it already wrote. Upkeepd stops
// touching those rows, and nothing else knows the events or tasks came from
// here, so leaving them abandons them in somebody's calendar for ever.
func TestNarrowingSurfacesRetiresTheOneDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		to        dbgen.CalendarSurface
		stillLive string
		retired   string
	}{
		"tasks only drops the events": {dbgen.CalendarSurfaceTasks, "task-1", "event-1"},
		"events only drops the tasks": {dbgen.CalendarSurfaceEvents, "event-1", "task-1"},
	} {
		t.Run(name, func(t *testing.T) {
			db := testDB(t)
			ctx := context.Background()

			owner := makeUser(t, db, uuid.NewString()+"@example.com")
			hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
				Name: "Surfaces", Timezone: "UTC", OwnerID: owner.ID,
			})
			if err != nil {
				t.Fatalf("create household: %v", err)
			}
			account, _ := seedGoogleAccount(t, db, hh.ID, owner.ID,
				[]string{google.ScopeCalendar, google.ScopeTasks})

			updated, err := googleForTest(t, db).SetSurfaces(ctx, hh.ID, account.ID, tc.to)
			if err != nil {
				t.Fatalf("SetSurfaces: %v", err)
			}
			if updated.Surfaces != tc.to {
				t.Errorf("surfaces = %q, want %q", updated.Surfaces, tc.to)
			}

			live := liveMappings(t, db, hh.ID, account.ID)
			if !live[tc.stillLive] {
				t.Errorf("%s was retired, but its surface is still on", tc.stillLive)
			}
			if live[tc.retired] {
				t.Errorf("%s is still live, so it would be abandoned in the provider", tc.retired)
			}
		})
	}
}

// Widening past what Google granted is refused rather than stored, because the
// consent screen is the only place it can be changed and a stored intent every
// sync ignores is worse than an error.
func TestWideningBeyondTheGrantedScopesIsRefused(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Narrow grant", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	// Calendar only: the user unticked Tasks on the consent screen.
	account, _ := seedGoogleAccount(t, db, hh.ID, owner.ID, []string{google.ScopeCalendar})
	g := googleForTest(t, db)

	if _, err := g.SetSurfaces(ctx, hh.ID, account.ID, dbgen.CalendarSurfaceBoth); !errors.Is(err, ErrSurfaceNotGranted) {
		t.Errorf("widening to both = %v, want ErrSurfaceNotGranted", err)
	}
	if _, err := g.SetSurfaces(ctx, hh.ID, account.ID, dbgen.CalendarSurfaceTasks); !errors.Is(err, ErrSurfaceNotGranted) {
		t.Errorf("switching to tasks = %v, want ErrSurfaceNotGranted", err)
	}
	// Staying inside the grant is fine.
	if _, err := g.SetSurfaces(ctx, hh.ID, account.ID, dbgen.CalendarSurfaceEvents); err != nil {
		t.Errorf("narrowing within the grant: %v", err)
	}
}

// TestWatchIsSkippedWithoutTheEventsSurface guards the reach of a push
// channel, not just its usefulness.
//
// A tasks-only account has no Upkeepd calendar, so the calendar id falls back
// to the account's own primary calendar. Opening a channel there would put a
// webhook over everything in somebody's personal calendar to carry changes to
// events Upkeepd never wrote. Reaching Google at all would be the failure, so
// the account carries no usable token: anything past the gate cannot pass.
func TestWatchIsSkippedWithoutTheEventsSurface(t *testing.T) {
	g := googleForTest(t, nil)
	for name, account := range map[string]dbgen.CalendarAccount{
		"tasks only": {
			Surfaces: dbgen.CalendarSurfaceTasks,
			Scopes:   []string{google.ScopeCalendar, google.ScopeTasks},
		},
		"events chosen but the scope was withheld": {
			Surfaces: dbgen.CalendarSurfaceEvents,
			Scopes:   []string{google.ScopeTasks},
		},
	} {
		if err := g.EnsureWatch(context.Background(), account); !errors.Is(err, ErrPushUnavailable) {
			t.Errorf("%s: EnsureWatch = %v, want ErrPushUnavailable", name, err)
		}
	}
}

// TestCompletionKeepsOnlyTheNewestEntry is the point of keeping them at all.
//
// Completing used to tombstone the provider entry, so the one place the
// household actually looks lost every record that the chore was ever done.
// Keeping them all is the other failure: a weekly chore becomes fifty ticked
// entries a year, which is what made deleting look right in the first place.
func TestCompletionKeepsOnlyTheNewestEntry(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	task, err := f.tasks.Create(ctx, NewTaskInput{
		HouseholdID: f.household,
		Title:       "Replace the water filter",
		Schedule: ScheduleInput{
			Kind:         domain.KindAfterCompletion,
			Timezone:     "UTC",
			LocalTime:    9 * time.Hour,
			IntervalDays: 7,
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	owner := makeUser(t, f.db, uuid.NewString()+"@example.com")
	account, _ := seedGoogleAccount(t, f.db, f.household, owner.ID,
		[]string{google.ScopeCalendar, google.ScopeTasks})

	// Complete twice, mapping a provider entry to each occurrence first, which
	// is what a household that has synced looks like when a chore comes round.
	for i := range 2 {
		open := f.unresolved(t, task.ID)
		if len(open) != 1 {
			t.Fatalf("round %d: want 1 open occurrence, got %d", i, len(open))
		}
		occ := open[0]
		if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).UpsertExternalEvent(ctx, dbgen.UpsertExternalEventParams{
				HouseholdID: f.household, AccountID: account.ID,
				OccurrenceID: &occ.ID,
				ExternalID:   fmt.Sprintf("done-%d", i),
				CalendarID:   "primary",
			})
			return err
		}); err != nil {
			t.Fatalf("round %d: map an entry: %v", i, err)
		}

		if _, err := f.tasks.Complete(ctx, CompleteInput{
			HouseholdID:  f.household,
			OccurrenceID: occ.ID,
			PerformedAt:  f.clock.Now().Add(time.Duration(i) * 24 * time.Hour),
			Source:       dbgen.CompletionSourceWeb,
			ActorUserID:  &f.user,
		}); err != nil {
			t.Fatalf("round %d: Complete: %v", i, err)
		}
	}

	live := liveMappings(t, f.db, f.household, account.ID)
	if !live["done-1"] {
		t.Error("the newest completion was not kept, so the provider loses the record it was done")
	}
	if live["done-0"] {
		t.Error("the older completion is still live, so completions pile up in the provider")
	}

	// Kept means kept as a completion, not merely left alone: the sync pass
	// finds it by completed_at and is what marks it done in the provider.
	var pending int
	if err := f.db.InHousehold(ctx, []string{f.household.String()}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FROM external_events
			 WHERE household_id = $1 AND completed_at IS NOT NULL
			   AND completion_pushed_at IS NULL AND tombstoned_at IS NULL`,
			f.household).Scan(&pending)
	}); err != nil {
		t.Fatalf("count completions to push: %v", err)
	}
	if pending != 1 {
		t.Errorf("completions waiting to be marked done = %d, want 1", pending)
	}
}

// TestWideningToEventsGetsItsOwnCalendar covers an account connected for tasks
// and widened to events later. It had no Upkeepd calendar, so its events went
// to the primary calendar, among the user's own, where the household could
// not be shown them without being shown everything else.
func TestWideningToEventsGetsItsOwnCalendar(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Widened", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	account, _ := seedGoogleAccount(t, db, hh.ID, owner.ID,
		[]string{google.ScopeCalendar, google.ScopeTasks})
	if _, has := eventCalendarID(account); has {
		t.Fatal("seeded account already has a calendar, so this tests nothing")
	}
	g := googleForTest(t, db)

	created := 0
	create := func(context.Context) (string, error) {
		created++
		return "upkeepd-calendar@group.calendar.google.com", nil
	}

	adopted, err := g.adoptEventCalendar(ctx, account, create)
	if err != nil {
		t.Fatalf("adoptEventCalendar: %v", err)
	}
	if id, _ := eventCalendarID(adopted); id != "upkeepd-calendar@group.calendar.google.com" {
		t.Errorf("target = %q, want the created calendar", id)
	}

	live := liveMappings(t, db, hh.ID, account.ID)
	if live["event-1"] {
		t.Error("the event in the primary calendar is still live, so it would stay there")
	}
	if !live["task-1"] {
		t.Error("the task was retired, but tasks do not move")
	}

	// The calendar is stored, so the next sync does not make a second one.
	var stored dbgen.CalendarAccount
	if err := db.InHousehold(ctx, []string{hh.ID.String()}, func(tx pgx.Tx) error {
		var err error
		stored, err = dbgen.New(tx).GetCalendarAccount(ctx, dbgen.GetCalendarAccountParams{
			HouseholdID: hh.ID, ID: account.ID,
		})
		return err
	}); err != nil {
		t.Fatalf("reload account: %v", err)
	}
	if _, err := g.adoptEventCalendar(ctx, stored, create); err != nil {
		t.Fatalf("second adoptEventCalendar: %v", err)
	}
	if created != 1 {
		t.Errorf("created %d calendars, want 1", created)
	}
}

// A failed create stores nothing, so the next sync tries again rather than
// falling back to the primary calendar.
func TestFailedCalendarCreateLeavesNoTarget(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Create fails", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	account, _ := seedGoogleAccount(t, db, hh.ID, owner.ID,
		[]string{google.ScopeCalendar, google.ScopeTasks})

	_, err = googleForTest(t, db).adoptEventCalendar(ctx, account,
		func(context.Context) (string, error) { return "", errors.New("quota exceeded") })
	if err == nil {
		t.Fatal("a failed create reported success")
	}
	if !liveMappings(t, db, hh.ID, account.ID)["event-1"] {
		t.Error("events were retired although there is nowhere to write them again")
	}
}
