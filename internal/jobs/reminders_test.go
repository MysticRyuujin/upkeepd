package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// seedOccurrence creates a household with one task already due, and returns
// the household and occurrence ids.
func seedOccurrence(t *testing.T, db *store.Pool, due time.Time) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()

	householdID := uuid.New()
	var occurrenceID uuid.UUID

	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.CreateHousehold(ctx, dbgen.CreateHouseholdParams{
			ID: householdID, Name: "Reminders", Timezone: "UTC",
			Locale: "en-US", UnitSystem: "metric",
		}); err != nil {
			return err
		}
		task, err := q.CreateTask(ctx, dbgen.CreateTaskParams{
			HouseholdID: householdID, Title: "Bins out",
		})
		if err != nil {
			return err
		}
		rev, err := q.CreateScheduleRevision(ctx, dbgen.CreateScheduleRevisionParams{
			HouseholdID: householdID, TaskID: task.ID,
			Kind: dbgen.ScheduleKindFixed, Timezone: "UTC", TzdbVersion: "test",
			LocalTime: pgtypeTime(7 * time.Hour),
			Rrule:     strp("FREQ=WEEKLY;BYDAY=TU"),
			// The enum zero value is the empty string, which Postgres rejects.
			// sqlc always sends the field, so the column default never applies.
			Shift: dbgen.DayShiftNone,
		})
		if err != nil {
			return err
		}
		occ, err := q.UpsertOccurrence(ctx, dbgen.UpsertOccurrenceParams{
			HouseholdID: householdID, TaskID: task.ID, ScheduleRevisionID: rev.ID,
			DueAt:       pgtypeTS(due),
			DueLocal:    pgtypeTSNoZone(due),
			DueTimezone: "UTC",
			State:       dbgen.OccurrenceStatePlanned,
		})
		occurrenceID = occ.ID
		return err
	})
	if err != nil {
		t.Fatalf("seed occurrence: %v", err)
	}
	return householdID, occurrenceID
}

func stateOf(t *testing.T, db *store.Pool, householdID, occurrenceID uuid.UUID) dbgen.OccurrenceState {
	t.Helper()
	var state dbgen.OccurrenceState
	err := db.InHousehold(context.Background(), []string{householdID.String()}, func(tx pgx.Tx) error {
		occ, err := dbgen.New(tx).GetOccurrence(context.Background(), dbgen.GetOccurrenceParams{
			HouseholdID: householdID, ID: occurrenceID,
		})
		state = occ.State
		return err
	})
	if err != nil {
		t.Fatalf("read occurrence: %v", err)
	}
	return state
}

// TestTickPromotesDueOccurrences covers the gap that nothing else closed:
// occurrences are created planned, and without a promoter they would stay
// planned forever and never become actionable.
func TestTickPromotesDueOccurrences(t *testing.T) {
	db := store.OpenTestPool(t)
	q := NewQueue(db)
	r := NewReminders(db, q, domain.SystemClock(), discard(), "https://upkeepd.test")

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStatePlanned {
		t.Fatalf("seeded state = %s, want planned", got)
	}
	if err := r.handleTick(context.Background(), Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("state after tick = %s, want open", got)
	}
}

// A schedule stored before a rule was refused still sits in the table. The
// tick must step over it: the household's other tasks are still topped up and
// what is due is still promoted.
func TestTickSurvivesAStoredRuleThatCannotProject(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")
	r.Projector = service.NewTasks(db, domain.SystemClock())

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	var goodTask uuid.UUID
	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		occ, err := q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{HouseholdID: householdID, ID: occurrenceID})
		if err != nil {
			return err
		}
		goodTask = occ.TaskID
		if err := q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID: householdID, ID: occ.TaskID, CurrentRevisionID: &occ.ScheduleRevisionID,
		}); err != nil {
			return err
		}

		bad, err := q.CreateTask(ctx, dbgen.CreateTaskParams{HouseholdID: householdID, Title: "Too many positions"})
		if err != nil {
			return err
		}
		rev, err := q.CreateScheduleRevision(ctx, dbgen.CreateScheduleRevisionParams{
			HouseholdID: householdID, TaskID: bad.ID,
			Kind: dbgen.ScheduleKindFixed, Timezone: "UTC", TzdbVersion: "test",
			LocalTime: pgtypeTime(7 * time.Hour),
			Rrule:     strp("FREQ=DAILY;BYSETPOS=1,2,3,4,5"),
			Shift:     dbgen.DayShiftNone,
		})
		if err != nil {
			return err
		}
		return q.SetCurrentRevision(ctx, dbgen.SetCurrentRevisionParams{
			HouseholdID: householdID, ID: bad.ID, CurrentRevisionID: &rev.ID,
		})
	})
	if err != nil {
		t.Fatalf("seed tasks: %v", err)
	}

	if err := r.handleTick(ctx, Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}

	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("due occurrence is %s after the tick, want open", got)
	}
	var future int
	err = db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListOccurrencesForTask(ctx, dbgen.ListOccurrencesForTaskParams{
			HouseholdID: householdID, TaskID: goodTask, MaxRows: 500,
		})
		for _, row := range rows {
			if row.DueAt.Time.After(time.Now()) {
				future++
			}
		}
		return err
	})
	if err != nil {
		t.Fatalf("list occurrences: %v", err)
	}
	if future == 0 {
		t.Error("the good task was not topped up")
	}
}

func TestTickLeavesFutureOccurrencesPlanned(t *testing.T) {
	db := store.OpenTestPool(t)
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(48*time.Hour))

	if err := r.handleTick(context.Background(), Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStatePlanned {
		t.Errorf("a future occurrence became %s, want planned", got)
	}
}

func TestTickWakesExpiredSnoozes(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).SetOccurrenceState(ctx, dbgen.SetOccurrenceStateParams{
			HouseholdID:  householdID,
			ID:           occurrenceID,
			State:        dbgen.OccurrenceStateSnoozed,
			SnoozedUntil: pgtypeTS(time.Now().Add(-time.Minute)),
		})
		return err
	})
	if err != nil {
		t.Fatalf("snooze: %v", err)
	}

	if err := r.handleTick(ctx, Job{}); err != nil {
		t.Fatalf("handleTick: %v", err)
	}
	// A lapsed snooze must come back, or the task is silently lost.
	if got := stateOf(t, db, householdID, occurrenceID); got != dbgen.OccurrenceStateOpen {
		t.Errorf("state after snooze lapsed = %s, want open", got)
	}
}

// TestReminderIsClaimedOnce is what stops a duplicate reminder when two
// workers race, or when one retries after a crash.
func TestReminderIsClaimedOnce(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	_, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))
	userID := uuid.New()

	err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateUser(ctx, dbgen.CreateUserParams{
			Email: uuid.NewString() + "@example.com", DisplayName: "R",
		})
		return err
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// Use the real user id so the foreign key holds.
	err = db.Unscoped(ctx, func(tx pgx.Tx) error {
		u, err := dbgen.New(tx).CreateUser(ctx, dbgen.CreateUserParams{
			Email: uuid.NewString() + "@example.com", DisplayName: "R2",
		})
		userID = u.ID
		return err
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	claim := func() int64 {
		var n int64
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			var err error
			n, err = dbgen.New(tx).RecordReminder(ctx, dbgen.RecordReminderParams{
				OccurrenceID: occurrenceID, UserID: userID, Kind: "due",
			})
			return err
		}); err != nil {
			t.Fatalf("claim: %v", err)
		}
		return n
	}

	if got := claim(); got != 1 {
		t.Fatalf("first claim affected %d rows, want 1", got)
	}
	// The second claim must find it taken. This is the lock that makes
	// delivery at-most-once per user.
	if got := claim(); got != 0 {
		t.Errorf("second claim affected %d rows, want 0", got)
	}
}

func TestFailedReminderCanRetry(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")
	_, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))

	var user dbgen.User
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		user, err = dbgen.New(tx).CreateUser(ctx, dbgen.CreateUserParams{
			Email: uuid.NewString() + "@example.com", DisplayName: "Retry",
		})
		return err
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporary", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	topic := srv.URL
	target := dbgen.ListHouseholdNotificationTargetsRow{
		NotificationSetting: dbgen.NotificationSetting{
			NtfyTopic:    &topic,
			AllowPrivate: true,
		},
		User: user,
	}
	occ := dbgen.TaskOccurrence{ID: occurrenceID}

	if err := r.deliver(ctx, target, occ, notifyMessage()); err == nil {
		t.Fatal("delivery succeeded against a server error")
	}

	var claimed int64
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		claimed, err = dbgen.New(tx).RecordReminder(ctx, dbgen.RecordReminderParams{
			OccurrenceID: occurrenceID, UserID: user.ID, Kind: "due",
		})
		return err
	}); err != nil {
		t.Fatalf("claim retry: %v", err)
	}
	if claimed != 1 {
		t.Errorf("retry claim affected %d rows, want 1", claimed)
	}
}

func notifyMessage() notify.Message {
	return notify.Message{Title: "Bins out", Body: "Due now."}
}

func TestPruneRuns(t *testing.T) {
	db := store.OpenTestPool(t)
	r := NewReminders(db, NewQueue(db), domain.SystemClock(), discard(), "https://upkeepd.test")

	if err := r.handlePrune(context.Background(), Job{}); err != nil {
		t.Errorf("handlePrune: %v", err)
	}
}

// A reminder announces the time the user set, which is a wall clock in the
// occurrence's own zone. The stored instant is UTC, and formatting that
// directly names an hour nobody recognises and, near midnight, the wrong day.
func TestReminderBodyUsesTheOccurrenceZone(t *testing.T) {
	r := NewReminders(nil, nil, domain.MustFixedClock("2026-03-05T00:00:00Z"), nil, "")

	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	// 20:00 on the 5th in Los Angeles is 04:00 on the 6th in UTC.
	due := time.Date(2026, time.March, 5, 20, 0, 0, 0, losAngeles)
	occ := dbgen.TaskOccurrence{
		DueAt:       pgtype.Timestamptz{Time: due, Valid: true},
		DueTimezone: "America/Los_Angeles",
	}

	if got, want := r.bodyFor(occ), "Due Thursday 5 March at 20:00."; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}

	occ.AllDay = true
	if got, want := r.bodyFor(occ), "Due Thursday 5 March."; got != want {
		t.Errorf("all-day body = %q, want %q", got, want)
	}
}

// A worker that dies between claiming a reminder and sending it leaves the
// claim standing. Nothing else would ever take it, so that reminder would be
// silently lost; a stale unconfirmed claim has to be reclaimable.
func TestStaleReminderClaimIsTakenOver(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	user := seedReminderUser(t, db)
	occurrenceID := uuid.New()
	claim := dbgen.RecordReminderParams{
		OccurrenceID: occurrenceID, UserID: user, Kind: "due",
		StaleAfter: intervalOf(staleClaimAfter),
	}

	var first, second, third int64
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		var err error
		if first, err = q.RecordReminder(ctx, claim); err != nil {
			return err
		}
		// A second worker arriving while the first is still working gets
		// nothing, which is what stops a duplicate reminder.
		if second, err = q.RecordReminder(ctx, claim); err != nil {
			return err
		}
		// Age the claim past the grace period, standing in for the worker
		// that took it having died.
		if _, err = tx.Exec(ctx,
			`UPDATE reminder_log SET sent_at = now() - interval '1 hour'
			 WHERE occurrence_id = $1`, occurrenceID); err != nil {
			return err
		}
		third, err = q.RecordReminder(ctx, claim)
		return err
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if first != 1 {
		t.Errorf("first claim affected %d rows, want 1", first)
	}
	if second != 0 {
		t.Errorf("a competing claim affected %d rows, want 0", second)
	}
	if third != 1 {
		t.Errorf("a stale claim was not taken over: %d rows, want 1", third)
	}
}

// A confirmed claim is finished work, so it stays claimed however old it gets.
func TestConfirmedReminderClaimIsNotTakenOver(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	user := seedReminderUser(t, db)
	occurrenceID := uuid.New()
	claim := dbgen.RecordReminderParams{
		OccurrenceID: occurrenceID, UserID: user, Kind: "due",
		StaleAfter: intervalOf(staleClaimAfter),
	}

	var again int64
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.RecordReminder(ctx, claim); err != nil {
			return err
		}
		if err := q.ConfirmReminder(ctx, dbgen.ConfirmReminderParams{
			OccurrenceID: occurrenceID, UserID: user, Kind: "due",
		}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE reminder_log SET sent_at = now() - interval '1 hour'
			 WHERE occurrence_id = $1`, occurrenceID); err != nil {
			return err
		}
		var err error
		again, err = q.RecordReminder(ctx, claim)
		return err
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if again != 0 {
		t.Errorf("a confirmed claim was taken over: %d rows, want 0", again)
	}
}

// seedReminderUser makes an account for a reminder claim to belong to.
func seedReminderUser(t *testing.T, db *store.Pool) uuid.UUID {
	t.Helper()
	var user dbgen.User
	if err := db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		var err error
		user, err = dbgen.New(tx).CreateUser(context.Background(), dbgen.CreateUserParams{
			Email: uuid.NewString() + "@example.com", DisplayName: "Claimant",
		})
		return err
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user.ID
}

// addNotificationTarget puts a user in a household with reminders switched on,
// which is what makes them somebody the tick has to tell.
func addNotificationTarget(t *testing.T, db *store.Pool, householdID uuid.UUID, email string) uuid.UUID {
	t.Helper()
	ctx := context.Background()

	userID := uuid.New()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Target')`,
			userID, email)
		return err
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO household_members (household_id, user_id, role) VALUES ($1, $2, 'member')`,
			householdID, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO notification_settings (household_id, user_id, email_enabled)
			 VALUES ($1, $2, true)`,
			householdID, userID)
		return err
	}); err != nil {
		t.Fatalf("add notification target: %v", err)
	}
	return userID
}

// dueForReminder runs the real query the tick uses, under the scope the tick
// uses, so the test cannot pass against SQL that only the test contains.
func dueForReminder(t *testing.T, db *store.Pool, householdID uuid.UUID, at time.Time) []uuid.UUID {
	t.Helper()
	ctx := context.Background()

	var ids []uuid.UUID
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).DueForReminder(ctx, dbgen.DueForReminderParams{
			Cutoff:     pgtypeTS(at),
			StaleAfter: intervalOf(staleClaimAfter),
			MaxRows:    100,
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("due for reminder: %v", err)
	}
	return ids
}

// TestAMemberAddedLaterStillGetsTheReminder covers the gap the per-occurrence
// anti-join left.
//
// Claims are recorded per user, but eligibility was decided per occurrence, so
// the first send to anybody hid the occurrence from the tick for good. A
// member who joined after that was never told about work that was already due.
func TestAMemberAddedLaterStillGetsTheReminder(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	due := time.Now().Add(-time.Hour)
	householdID, occurrenceID := seedOccurrence(t, db, due)
	first := addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")

	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 1 || got[0] != occurrenceID {
		t.Fatalf("occurrence not due for a reminder to start with: %v", got)
	}

	// The first member is told.
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).RecordReminder(ctx, dbgen.RecordReminderParams{
			OccurrenceID: occurrenceID, UserID: first, Kind: "due",
			StaleAfter: intervalOf(staleClaimAfter),
		})
		return err
	}); err != nil {
		t.Fatalf("record reminder: %v", err)
	}

	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 0 {
		t.Fatalf("occurrence still due after telling everybody: %v", got)
	}

	// Somebody joins. They have not been told, so there is work again.
	addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")

	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 1 || got[0] != occurrenceID {
		t.Fatalf("a member added after the first send was never told: %v", got)
	}
}

// TestAnAbandonedClaimIsSeenByTheTick covers a job that ran out of attempts.
//
// Its claim stays unconfirmed, and the queue never retries it. If the tick
// treats that row as sent, nothing enqueues a new job and the reminder is
// lost. A fresh claim and a confirmed one must still hide the occurrence.
func TestAnAbandonedClaimIsSeenByTheTick(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	householdID, occurrenceID := seedOccurrence(t, db, time.Now().Add(-time.Hour))
	user := addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")

	exec := func(sql string) {
		t.Helper()
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, occurrenceID, user)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	exec(`INSERT INTO reminder_log (occurrence_id, user_id, kind) VALUES ($1, $2, 'due')`)
	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 0 {
		t.Fatalf("a claim still in flight did not hide the occurrence: %v", got)
	}

	exec(`UPDATE reminder_log SET sent_at = now() - interval '1 hour'
	      WHERE occurrence_id = $1 AND user_id = $2`)
	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 1 || got[0] != occurrenceID {
		t.Fatalf("an abandoned claim hid the occurrence, so the reminder is lost: %v", got)
	}

	exec(`UPDATE reminder_log SET confirmed_at = now()
	      WHERE occurrence_id = $1 AND user_id = $2`)
	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 0 {
		t.Fatalf("a confirmed reminder was offered again: %v", got)
	}
}

// TestAnAssignedChoreStopsWhenItsAssigneeIsTold pins the other half.
//
// Delivery skips everybody but the assignee, so eligibility has to as well:
// otherwise the members who will never be told keep the occurrence looking
// unfinished and the tick enqueues it every time round for ever.
func TestAnAssignedChoreStopsWhenItsAssigneeIsTold(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()

	due := time.Now().Add(-time.Hour)
	householdID, occurrenceID := seedOccurrence(t, db, due)
	assignee := addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")
	addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")

	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE tasks SET assigned_to = $2 WHERE household_id = $1`, householdID, assignee)
		return err
	}); err != nil {
		t.Fatalf("assign task: %v", err)
	}

	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).RecordReminder(ctx, dbgen.RecordReminderParams{
			OccurrenceID: occurrenceID, UserID: assignee, Kind: "due",
			StaleAfter: intervalOf(staleClaimAfter),
		})
		return err
	}); err != nil {
		t.Fatalf("record reminder: %v", err)
	}

	if got := dueForReminder(t, db, householdID, time.Now()); len(got) != 0 {
		t.Fatalf("an assigned chore stayed due after its assignee was told: %v", got)
	}
}

// setOccurrence applies a state change the way a user action would, so the
// handler reads it back the way it would in production.
func setOccurrence(t *testing.T, db *store.Pool, householdID uuid.UUID, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatalf("update occurrence: %v", err)
	}
}

// TestAQueuedReminderRespectsALaterChange pins the rechecks between the tick
// and the send.
//
// The tick queues a job because the occurrence was due. The job may not run for
// a while, and in that gap somebody can snooze the chore or move it. A reminder
// that goes out anyway tells them about work they have already dealt with,
// which is the fastest way to teach somebody to ignore reminders.
func TestAQueuedReminderRespectsALaterChange(t *testing.T) {
	ctx := context.Background()
	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")

	for name, change := range map[string]struct {
		sql  string
		args func(occurrenceID uuid.UUID) []any
	}{
		"snoozed after the tick": {
			sql: `UPDATE task_occurrences SET state = 'snoozed', snoozed_until = $2 WHERE id = $1`,
			args: func(id uuid.UUID) []any {
				return []any{id, clock.Now().Add(2 * time.Hour)}
			},
		},
		"rescheduled after the tick": {
			sql: `UPDATE task_occurrences SET due_at = $2 WHERE id = $1`,
			args: func(id uuid.UUID) []any {
				return []any{id, clock.Now().Add(3 * time.Hour)}
			},
		},
		"completed after the tick": {
			sql:  `UPDATE task_occurrences SET state = 'completed' WHERE id = $1`,
			args: func(id uuid.UUID) []any { return []any{id} },
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := store.OpenTestPool(t)
			r := NewReminders(db, NewQueue(db), clock, discard(), "https://upkeepd.test")

			householdID, occurrenceID := seedOccurrence(t, db, clock.Now().Add(-time.Hour))

			// Somebody who would definitely hear about it, so a silent pass
			// cannot be mistaken for "there was nobody to tell".
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("a reminder was sent after the occurrence changed")
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			addNtfyTarget(t, db, householdID, srv.URL)

			setOccurrence(t, db, householdID, change.sql, change.args(occurrenceID)...)

			payload, err := json.Marshal(map[string]any{
				"occurrence_id": occurrenceID,
				"household_id":  householdID,
			})
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			if err := r.handleRemind(ctx, Job{Kind: KindRemind, Payload: payload}); err != nil {
				t.Fatalf("handleRemind: %v", err)
			}
		})
	}
}

// addNtfyTarget makes one user a notification target with a real endpoint, so
// a send that should not happen fails the test loudly rather than silently.
func addNtfyTarget(t *testing.T, db *store.Pool, householdID uuid.UUID, topic string) {
	t.Helper()
	ctx := context.Background()

	userID := uuid.New()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO users (id, email, display_name) VALUES ($1, $2, 'Listener')`,
			userID, uuid.NewString()+"@example.com")
		return err
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO household_members (household_id, user_id, role) VALUES ($1, $2, 'member')`,
			householdID, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO notification_settings (household_id, user_id, ntfy_topic, allow_private)
			 VALUES ($1, $2, $3, true)`,
			householdID, userID, topic)
		return err
	}); err != nil {
		t.Fatalf("add ntfy target: %v", err)
	}
}

// TestPruneSweepsExpiredAdminGrants keeps the housekeeping honest.
//
// An expired grant already grants nothing, because the lookup filters on the
// expiry, so this is tidiness rather than a control. It still matters: the
// table is written every time an administrator opens a household, and nothing
// else ever deletes from it.
func TestPruneSweepsExpiredAdminGrants(t *testing.T) {
	db := store.OpenTestPool(t)
	ctx := context.Background()
	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	r := NewReminders(db, NewQueue(db), clock, discard(), "https://upkeepd.test")

	householdID, _ := seedOccurrence(t, db, clock.Now())
	userID := addNotificationTarget(t, db, householdID, uuid.NewString()+"@example.com")

	grant := func(expires time.Time) {
		t.Helper()
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).UpsertAdminGrant(ctx, dbgen.UpsertAdminGrantParams{
				UserID:      userID,
				HouseholdID: householdID,
				Reason:      "housekeeping test",
				ExpiresAt:   pgtypeTS(expires),
			})
			return err
		}); err != nil {
			t.Fatalf("UpsertAdminGrant: %v", err)
		}
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx,
				`SELECT count(*) FROM admin_household_grants WHERE user_id = $1`, userID).Scan(&n)
		}); err != nil {
			t.Fatalf("count grants: %v", err)
		}
		return n
	}

	// Live: the sweep must leave it alone, or closing a household early would
	// be the only way one ever ended.
	grant(clock.Now().Add(time.Hour))
	if err := r.handlePrune(ctx, Job{}); err != nil {
		t.Fatalf("handlePrune: %v", err)
	}
	if count() != 1 {
		t.Error("the sweep deleted a grant that had not expired")
	}

	// Expired: gone.
	grant(clock.Now().Add(-time.Minute))
	if err := r.handlePrune(ctx, Job{}); err != nil {
		t.Fatalf("handlePrune: %v", err)
	}
	if got := count(); got != 0 {
		t.Errorf("%d expired grants survived the sweep, want 0", got)
	}
}
