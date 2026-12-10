package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Google Tasks is the only Google surface with a real completion state, so it
// is what makes "tick it off on your phone" work without a completion link.
// The calendar event carries the schedule; the task carries the tick box.
//
// Tasks pays for that with a poorer model: due dates are date-only, there is
// no recurrence, and there is no push channel. Polling is the whole
// incremental story, filtered by change time.

// taskPollWindow bounds how far back a poll looks when there is no stored
// position. Wide enough to catch anything missed while an instance was off,
// narrow enough not to re-read years of history.
const taskPollWindow = 30 * 24 * time.Hour

// taskSurfacePrefix marks an external_events row as belonging to Google Tasks
// rather than Google Calendar.
//
// One account syncs both surfaces and both write their mappings to the same
// table, so calendar_id has to say which API owns a row. Anything reading a
// mapping back has to ask, or it sends a task list id to the Calendar API.
const taskSurfacePrefix = "tasks:"

// taskListID returns the Google Tasks list a mapping belongs to, and whether it
// is a Tasks mapping at all.
//
// Empty rather than the original string when it is not one, unlike
// strings.CutPrefix: a caller that ignored the second value would otherwise be
// handed a calendar id as though it were a task list.
func taskListID(calendarID string) (string, bool) {
	rest, ok := strings.CutPrefix(calendarID, taskSurfacePrefix)
	if !ok {
		return "", false
	}
	return rest, true
}

// SyncTasks pushes companion tasks and pulls completions back.
//
// giveUp is as for Pull: on a job's last attempt, a task that still cannot be
// applied is logged and dropped.
func (g *Google) SyncTasks(
	ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount, giveUp bool,
) (SyncResult, error) {
	var res SyncResult

	// Both the account's choice and what Google granted. A user can untick
	// individual permissions on the consent screen, so an account can be
	// connected for Calendar but not for Tasks whatever it asked for.
	if !WritesTasks(account.Surfaces) || !hasScope(account.Scopes, google.ScopeTasks) {
		return res, nil
	}

	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return res, err
	}
	client := g.endpoints.Client(token)

	listID, err := g.taskList(ctx, client, account)
	if err != nil {
		return res, cmp.Or(g.accountFault(ctx, account, err), err)
	}

	// Pull first: a completion made on the phone should win over a push that
	// would otherwise recreate the task as outstanding.
	if err := g.pullTaskCompletions(ctx, log, client, account, listID, giveUp, &res); err != nil {
		return res, err
	}
	if err := g.pushTasks(ctx, log, client, account, listID, &res); err != nil {
		return res, err
	}

	// The calendar push ran earlier in this pass, before the completion above
	// existed. Marking the kept event now saves a whole sync interval with the
	// chore ticked on the phone but still outstanding on the calendar.
	if err := g.pushCompletions(ctx, log, client, account, &res); err != nil {
		return res, err
	}
	return res, nil
}

// taskList finds or creates the list Upkeepd writes into.
//
// Its own list, so chores never mix into somebody's existing to-do list and
// the whole lot can be hidden at once.
func (g *Google) taskList(ctx context.Context, client *google.Client, account dbgen.CalendarAccount) (string, error) {
	const listTitle = "Upkeepd"

	lists, err := client.ListTaskLists(ctx)
	if err != nil {
		return "", err
	}
	for _, l := range lists {
		if l.Title == listTitle {
			return l.ID, nil
		}
	}

	created, err := client.CreateTaskList(ctx, listTitle)
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

// pushTasks creates or updates a companion task per open occurrence.
func (g *Google) pushTasks(
	ctx context.Context,
	log *slog.Logger,
	client *google.Client,
	account dbgen.CalendarAccount,
	listID string,
	res *SyncResult,
) error {
	type work struct {
		occ   dbgen.TaskOccurrence
		task  google.Task
		prior *dbgen.ExternalEvent
	}
	var pending []work

	err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		now := g.clock.Now()

		household, err := q.GetHousehold(ctx, account.HouseholdID)
		if err != nil {
			return err
		}
		rows, err := q.FeedOccurrences(ctx, dbgen.FeedOccurrencesParams{
			HouseholdID: account.HouseholdID,
			Since:       pgtype.Timestamptz{Time: now.Add(-7 * 24 * time.Hour), Valid: true},
			Until:       pgtype.Timestamptz{Time: now.Add(syncHorizon), Valid: true},
			MaxRows:     300,
		})
		if err != nil {
			return err
		}

		mappings, err := q.ListExternalEventsForCalendar(ctx, dbgen.ListExternalEventsForCalendarParams{
			HouseholdID: account.HouseholdID, AccountID: account.ID,
			CalendarID: taskSurfacePrefix + listID,
		})
		if err != nil {
			return err
		}
		priorByOccurrence := make(map[uuid.UUID]dbgen.ExternalEvent, len(mappings))
		for _, m := range mappings {
			if m.OccurrenceID != nil {
				priorByOccurrence[*m.OccurrenceID] = m
			}
		}

		existing := map[uuid.UUID]string{}
		for _, row := range rows {
			occ := row.TaskOccurrence
			if domain.OccurrenceState(occ.State).IsResolved() {
				continue
			}

			secret, err := g.links.IssueFor(ctx, q, account.HouseholdID, household.LinkEpoch, occ.ID, occ.ScheduleRevisionID, existing)
			if err != nil {
				return err
			}
			notes := ""
			if row.Task.Notes != nil {
				notes = *row.Task.Notes
			}

			item := work{
				occ: occ,
				task: google.Task{
					Title: row.Task.Title,
					// Date-only on purpose: Tasks discards the time, so
					// sending one would make every comparison look changed.
					Due:    google.DueDate(dueDateIn(occ)),
					Status: "needsAction",
					Notes: google.MarkTaskNotes(
						occ.ID.String(), g.baseURL+"/d/"+secret, notes),
				},
			}

			if prior, ok := priorByOccurrence[occ.ID]; ok {
				item.prior = &prior
			}
			pending = append(pending, item)
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, item := range pending {
		hash := taskPayloadHash(item.task)

		// Nothing Google can see has changed, so there is nothing to send. The
		// calendar push has always skipped this way; without it here every
		// sync patched every open task.
		if item.prior != nil && bytes.Equal(item.prior.PayloadHash, hash) &&
			!item.prior.RemoteDeletedAt.Valid {
			continue
		}

		var written google.Task
		var err error

		created := item.prior == nil
		if created {
			written, err = client.InsertTask(ctx, listID, item.task)
		} else {
			written, err = client.PatchTask(ctx, listID, item.prior.ExternalID, item.task)
		}
		// Counted after the call, not before: a push that failed created and
		// updated nothing, and reporting otherwise makes the sync summary lie.
		if err == nil {
			if created {
				res.Created++
			} else {
				res.Updated++
			}
		}
		if err != nil {
			if stop := g.accountFault(ctx, account, err); stop != nil {
				return stop
			}
			log.Warn("push google task", "occurrence", item.occ.ID, "error", err)
			continue
		}

		occurrenceID := item.occ.ID
		if err := recordWrite(ctx, g.db, account, dbgen.UpsertExternalEventParams{
			HouseholdID:  account.HouseholdID,
			AccountID:    account.ID,
			OccurrenceID: &occurrenceID,
			ExternalID:   written.ID,
			// Prefixed so a task mapping is never mistaken for a calendar
			// event mapping on the same account.
			CalendarID: taskSurfacePrefix + listID,
			// Stored, or the skip above can never fire: the upsert writes
			// whatever it is given, so omitting the hash cleared it on
			// every pass and the next one had nothing to compare.
			PayloadHash: hash,
		}); err != nil {
			return err
		}
	}
	return nil
}

// pullTaskCompletions brings a tick made on the user's device back.
//
// This is the point of the whole integration: a real completion, with a real
// completion time, from wherever the user actually was.
func (g *Google) pullTaskCompletions(
	ctx context.Context,
	log *slog.Logger,
	client *google.Client,
	account dbgen.CalendarAccount,
	listID string,
	giveUp bool,
	res *SyncResult,
) error {
	cursorKey := taskSurfacePrefix + listID

	var cursor dbgen.SyncCursor
	if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
			AccountID: account.ID, CalendarID: cursorKey,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		cursor = row
		return err
	}); err != nil {
		return err
	}

	since := g.clock.Now().Add(-taskPollWindow)
	if cursor.LastSyncedAt.Valid {
		// Overlap deliberately. Tasks filters on the server's clock, and a
		// tight boundary would drop anything that changed in the same second.
		since = cursor.LastSyncedAt.Time.Add(-time.Minute)
	}

	pageToken := ""
	var applyFailures []error
	for {
		page, err := client.ListTasks(ctx, google.ListTasksInput{
			ListID:     listID,
			UpdatedMin: since,
			PageToken:  pageToken,
			MaxResults: 100,
		})
		if err != nil {
			return cmp.Or(g.accountFault(ctx, account, err), err)
		}

		for _, task := range page.Items {
			res.Pulled++
			if err := g.applyTask(ctx, log, account, task); err != nil {
				if errors.Is(err, ErrAccountDisconnected) {
					return err
				}
				log.Warn("apply google task", "task", task.ID, "error", err)
				applyFailures = append(applyFailures, fmt.Errorf("task %s: %w", task.ID, err))
			}
		}

		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	// The cursor is a high-water mark on update time, so a task that failed to
	// apply is never offered again once it moves past. Leave it where it is
	// and let the job retry the same window.
	if len(applyFailures) > 0 {
		if !giveUp {
			return errors.Join(applyFailures...)
		}
		log.Error("giving up on google tasks that cannot be applied",
			"account", account.ID, "error", errors.Join(applyFailures...))
	}

	// Stored only after every page, for the same reason as the calendar sync:
	// an early save would permanently skip whatever the remaining pages held.
	return g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpsertSyncCursor(ctx, dbgen.UpsertSyncCursorParams{
			AccountID:   account.ID,
			HouseholdID: account.HouseholdID,
			CalendarID:  cursorKey,
			Generation:  max(cursor.Generation, 1),
		})
		return err
	})
}

// applyTask reflects one task's state back into Upkeepd.
func (g *Google) applyTask(
	ctx context.Context,
	log *slog.Logger,
	account dbgen.CalendarAccount,
	task google.Task,
) error {
	// Only tasks Upkeepd wrote. The marker in the notes is the only place
	// available, because Tasks has no extended properties.
	raw := google.TaskOccurrenceID(task.Notes)
	if raw == "" {
		return nil
	}
	occurrenceID, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}

	// A deleted task is not a completion. Somebody clearing their list must
	// not silently mark chores done, exactly as with a deleted calendar event.
	//
	// The mapping is marked instead, so the next push sees the task is gone
	// and writes it again. Without that the push skips it for ever: it compares
	// payload hashes, and the stored hash still matches the task that is no
	// longer there.
	if task.Deleted {
		return g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).MarkRemoteDeleted(ctx, dbgen.MarkRemoteDeletedParams{
				AccountID: account.ID, ExternalID: task.ID,
			})
		})
	}
	if !task.Done() {
		return g.applyTaskMove(ctx, log, account, task)
	}

	if err := checkNotRevoked(ctx, g.db, account); err != nil {
		return err
	}

	performed, ok := task.CompletedAt()
	if !ok {
		performed = g.clock.Now()
	}

	res, err := g.tasksService().Complete(ctx, CompleteInput{
		HouseholdID:  account.HouseholdID,
		OccurrenceID: occurrenceID,
		// The real completion time from the user's own device, so a
		// completion-anchored schedule anchors on when the work was done.
		PerformedAt: performed,
		ActorUserID: account.UserID,
		Source:      dbgen.CompletionSourceGoogle,
	})
	if err != nil {
		var transition *domain.TransitionError
		if errors.As(err, &transition) || errors.Is(err, ErrNotFound) {
			// Already resolved, or the occurrence is gone. Nothing to do.
			return nil
		}
		return err
	}
	if !res.AlreadyComplete {
		log.Info("completed from google tasks",
			"occurrence", occurrenceID, "performed_at", performed)
	}
	return nil
}

// tasksService reaches the task service through the link service, which
// already holds it. Keeps Google from needing a second reference to the same
// object and going stale if one is replaced.
func (g *Google) tasksService() *Tasks { return g.links.tasks }

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// taskPayloadHash fingerprints the fields Upkeepd manages on a task.
//
// The same purpose as payloadHash on the calendar side: a sync that changes
// nothing Google can see should make no request. Without it every pass patched
// every task, which is a request per open occurrence per sync for no change at
// all.
func taskPayloadHash(t google.Task) []byte {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		t.Title, t.Notes, t.Status, t.Due,
	}, "\x00")))
	return sum[:]
}

// applyTaskMove honours a new due date set on the task, as a reschedule of
// that one occurrence, exactly as a moved calendar event is.
//
// Tasks keeps only a date, so the occurrence keeps its time of day. The push
// writes the occurrence's own date, never one rolled onto today, so the
// comparison is with the stored due date.
func (g *Google) applyTaskMove(
	ctx context.Context,
	log *slog.Logger,
	account dbgen.CalendarAccount,
	task google.Task,
) error {
	dueAt, err := time.Parse(time.RFC3339, task.Due)
	if err != nil {
		return nil
	}
	due := dueAt.UTC().Format("2006-01-02")

	return g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if err := stopIfRevoked(ctx, q, account); err != nil {
			return err
		}

		mapping, err := q.GetExternalEventByID(ctx, dbgen.GetExternalEventByIDParams{
			AccountID: account.ID, ExternalID: task.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if mapping.OccurrenceID == nil || mapping.CompletedAt.Valid {
			return nil
		}
		// The task exactly as Upkeepd last wrote it is not a move, whatever
		// the occurrence says now. A reschedule made in Upkeepd is pushed only
		// after this pull, and reading the old date back as the user's choice
		// would undo it.
		if mapping.PayloadHash != nil &&
			bytes.Equal(taskPayloadHash(google.Task{
				Title: task.Title, Notes: task.Notes, Status: task.Status, Due: task.Due,
			}), mapping.PayloadHash) {
			return nil
		}

		occ, err := q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{
			HouseholdID: account.HouseholdID, ID: *mapping.OccurrenceID,
		})
		if err != nil {
			return err
		}
		if domain.OccurrenceState(occ.State).IsResolved() {
			return nil
		}

		start, moved := remoteMove(google.Event{Start: google.EventTime{Date: due}}, occ)
		if !moved {
			return nil
		}
		return rescheduleFromRemote(ctx, log, tx, account, occ, mapping, start)
	})
}
