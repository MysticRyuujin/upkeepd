package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// syncHorizon bounds what is pushed. Beyond it there is nothing projected to
// push, and a calendar full of chores a year out is noise rather than help.
const syncHorizon = 120 * 24 * time.Hour

// SyncResult summarises one pass, for the UI and the logs.
type SyncResult struct {
	Created int
	Updated int
	Deleted int
	Pulled  int
	// FullResync is set when a sync token had expired and the whole calendar
	// had to be read again.
	FullResync bool
}

// Push writes local changes to Google.
//
// Every write is idempotent. The event id is derived from the occurrence, so a
// retry after a lost response collides with the first attempt rather than
// creating a second event, and a duplicate-id error is read as success.
func (g *Google) Push(ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount) (SyncResult, error) {
	var res SyncResult

	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return res, err
	}
	client := g.endpoints.Client(token)

	calendarID, hasCalendar := eventCalendarID(account)

	// Retire events for occurrences that are gone before creating new ones, so
	// a rescheduled task does not briefly show twice.
	//
	// Runs whatever the surface choice is: turning events off tombstones the
	// ones already written, and this is the pass that takes them out of the
	// calendar. Skipping it would leave them there for ever.
	if err := g.pushDeletions(ctx, log, client, account, calendarID, &res); err != nil {
		return res, err
	}

	// Marking done runs on the same terms: a chore completed while the events
	// surface was on still has an entry to tick, whatever the surface says now.
	if err := g.pushCompletions(ctx, log, client, account, &res); err != nil {
		return res, err
	}

	// Writing new ones is what the choice governs.
	if !WritesEvents(account.Surfaces) {
		return res, nil
	}
	if !hasCalendar {
		log.Warn("no Upkeepd calendar to write events to", "account", account.ID)
		return res, nil
	}

	type work struct {
		occ   dbgen.TaskOccurrence
		task  dbgen.Task
		event google.Event
		prior *dbgen.ExternalEvent
	}
	var pending []work

	err = g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		now := g.clock.Now()

		household, err := q.GetHousehold(ctx, account.HouseholdID)
		if err != nil {
			return err
		}
		rows, err := q.FeedOccurrences(ctx, dbgen.FeedOccurrencesParams{
			HouseholdID:        account.HouseholdID,
			Since:              pgtype.Timestamptz{Time: now.Add(-7 * 24 * time.Hour), Valid: true},
			Until:              pgtype.Timestamptz{Time: now.Add(syncHorizon), Valid: true},
			IncludeOpenOverdue: household.RollOverdueEvents,
			MaxRows:            500,
		})
		if err != nil {
			return err
		}

		// Every mapping up front. Asking per occurrence is the same round trip
		// several hundred times over.
		mappings, err := q.ListExternalEventsForCalendar(ctx, dbgen.ListExternalEventsForCalendarParams{
			HouseholdID: account.HouseholdID, AccountID: account.ID, CalendarID: calendarID,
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
			state := domain.OccurrenceState(occ.State)
			if household.RollOverdueEvents {
				occ = rolledToToday(occ, now)
			}

			// No completion link on a chore that is already closed: the link
			// would be a live capability to finish work that is finished, and
			// the event is about to be cancelled anyway.
			event, err := g.eventFor(ctx, q, account.HouseholdID, household.LinkEpoch, occ, row.Task, !state.IsResolved(), existing)
			if err != nil {
				return err
			}
			if state.IsResolved() {
				// Google has no completed state. A finished chore is removed
				// rather than marked, because "cancelled" means deleted and
				// leaving it confirmed would show work still outstanding.
				event.Status = "cancelled"
			}

			item := work{occ: occ, task: row.Task, event: event}
			if prior, ok := priorByOccurrence[occ.ID]; ok {
				item.prior = &prior
			}
			// The event of a completed chore is kept and marked done by
			// pushCompletions. Cancelling it here would delete the record it
			// is kept for.
			if item.prior != nil && item.prior.CompletedAt.Valid {
				continue
			}
			// A closed chore with no event of its own has nothing to cancel.
			// Writing one anyway inserts a dead event, or, when the id is still
			// held by the event just deleted for it, touches that one again.
			if state.IsResolved() && item.prior == nil {
				continue
			}
			pending = append(pending, item)
		}
		return nil
	})
	if err != nil {
		return res, err
	}

	for _, item := range pending {
		hash := payloadHash(item.event)

		// Nothing a provider can see has changed, so make no request. This is
		// what keeps a busy household well inside Google's quota.
		//
		// Unless the event is gone from the provider's side: the payload is
		// unchanged precisely because Upkeepd has not touched it, so skipping
		// on that alone would leave a deleted event deleted for ever, which is
		// the opposite of what the recreate path below is for.
		if item.prior != nil && bytes.Equal(item.prior.PayloadHash, hash) &&
			!item.prior.RemoteDeletedAt.Valid {
			continue
		}

		written, created, err := g.writeEvent(ctx, client, calendarID, item.event, item.prior)
		if err != nil {
			if stop := g.accountFault(ctx, account, err); stop != nil {
				return res, stop
			}
			// One bad event must not stop the rest of the calendar syncing.
			log.Warn("push event", "occurrence", item.occ.ID, "error", err)
			continue
		}

		if created {
			res.Created++
		} else {
			res.Updated++
		}

		if err := g.recordMapping(ctx, account, calendarID, item.occ.ID, written, hash); err != nil {
			return res, err
		}
	}
	return res, nil
}

// writeEvent inserts or patches, resolving the duplicate case.
func (g *Google) writeEvent(
	ctx context.Context,
	client *google.Client,
	calendarID string,
	event google.Event,
	prior *dbgen.ExternalEvent,
) (google.Event, bool, error) {
	if prior != nil {
		// Patch rather than update, so a color, an alarm, or a note the user
		// added on their side survives the sync.
		written, err := client.PatchEvent(ctx, calendarID, prior.ExternalID, event)
		if err == nil && needsRestore(event, written) {
			written, err = client.RestoreEvent(ctx, calendarID, prior.ExternalID, event)
		}
		if err == nil {
			return written, false, nil
		}
		// A 404 means the user deleted it. Fall through and recreate, which is
		// the configured default for an event Upkeepd owns.
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 404 {
			return google.Event{}, false, err
		}
	}

	written, err := client.InsertEvent(ctx, calendarID, event)
	if err == nil {
		return written, true, nil
	}

	var apiErr *google.APIError
	if errors.As(err, &apiErr) && apiErr.Duplicate() {
		// The id already exists, which is what a retry after a lost response
		// looks like. Read it back rather than generating a new id, which
		// would leave two events for one chore.
		existing, getErr := client.GetEvent(ctx, calendarID, event.ID)
		if getErr != nil {
			return google.Event{}, false, err
		}
		// The id can also be taken by an event Upkeepd deleted earlier, for
		// example when events were turned off and on again. Recorded as it
		// is, the chore would map to an event nobody can see.
		if needsRestore(event, existing) {
			restored, restoreErr := client.RestoreEvent(ctx, calendarID, event.ID, event)
			if restoreErr != nil {
				return google.Event{}, false, restoreErr
			}
			return restored, true, nil
		}
		return existing, false, nil
	}
	return google.Event{}, false, err
}

// needsRestore reports whether Google holds as deleted an event Upkeepd wants
// live. A cancelled event Upkeepd itself is cancelling, for a chore that was
// completed or removed, must stay deleted.
func needsRestore(want, held google.Event) bool {
	return held.Cancelled() && !want.Cancelled()
}

func (g *Google) recordMapping(
	ctx context.Context,
	account dbgen.CalendarAccount,
	calendarID string,
	occurrenceID uuid.UUID,
	event google.Event,
	hash []byte,
) error {
	var updated pgtype.Timestamptz
	if t, err := time.Parse(time.RFC3339, event.Updated); err == nil {
		updated = pgtype.Timestamptz{Time: t, Valid: true}
	}

	return recordWrite(ctx, g.db, account, dbgen.UpsertExternalEventParams{
		HouseholdID:     account.HouseholdID,
		AccountID:       account.ID,
		OccurrenceID:    &occurrenceID,
		ExternalID:      event.ID,
		CalendarID:      calendarID,
		IcalUid:         strOrNil(event.ICalUID),
		Etag:            strOrNil(event.ETag),
		RemoteUpdatedAt: updated,
		PayloadHash:     hash,
	})
}

// pushDeletions removes events whose occurrence is gone.
//
// The mapping is kept until the provider confirms removal. Dropping it as soon
// as the task is deleted would let the next reconciliation see an unowned
// event and recreate it as an orphan.
func (g *Google) pushDeletions(
	ctx context.Context,
	log *slog.Logger,
	client *google.Client,
	account dbgen.CalendarAccount,
	calendarID string,
	res *SyncResult,
) error {
	var pending []dbgen.ExternalEvent
	if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		var err error
		pending, err = dbgen.New(tx).ListTombstonedEvents(ctx, dbgen.ListTombstonedEventsParams{
			AccountID: account.ID, MaxRows: 200,
		})
		return err
	}); err != nil {
		return err
	}

	for _, mapping := range pending {
		// One account writes to two APIs and both record their mappings here,
		// so the surface decides which one is asked to delete. Sending them all
		// to Calendar made every Tasks deletion fail, and a failure leaves the
		// row in place: the tombstone stayed for ever and the task was never
		// removed. Worse, the mapping still held its (account, external id)
		// slot while being invisible to the push, so the next occurrence to
		// reuse it created a second task.
		var err error
		if listID, isTask := taskListID(mapping.CalendarID); isTask {
			err = client.DeleteTask(ctx, listID, mapping.ExternalID)
		} else {
			err = client.DeleteEvent(ctx, mapping.CalendarID, mapping.ExternalID)
		}
		if err != nil {
			if stop := g.accountFault(ctx, account, err); stop != nil {
				return stop
			}
			log.Warn("delete remote item",
				"item", mapping.ExternalID, "surface", mapping.CalendarID, "error", err)
			continue
		}
		res.Deleted++

		if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).DeleteExternalEvent(ctx, dbgen.DeleteExternalEventParams{
				HouseholdID: account.HouseholdID, ID: mapping.ID,
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

// Pull reads changes from Google.
//
// A notification is only a hint that something moved, never the change itself,
// and notifications are dropped when nobody is listening, so this is what
// actually keeps the two sides in agreement.
//
// giveUp is set on the last attempt of a sync job. An event that still cannot
// be applied is then logged and dropped, so one event cannot hold the sync
// token, and the push and the Tasks sync behind it, for ever.
func (g *Google) Pull(
	ctx context.Context, log *slog.Logger, account dbgen.CalendarAccount, giveUp bool,
) (SyncResult, error) {
	var res SyncResult

	// Same gate as SyncTasks, and for the same reason. A tasks-only account
	// holds no Calendar scope, so reading events is not merely wasted work:
	// ListEvents fails, the job retries, and a run of failures marks the
	// account disconnected for a permission it never asked for.
	if !WritesEvents(account.Surfaces) || !hasScope(account.Scopes, google.ScopeCalendar) {
		return res, nil
	}

	token, err := g.AccessToken(ctx, account)
	if err != nil {
		return res, err
	}
	client := g.endpoints.Client(token)

	calendarID, hasCalendar := eventCalendarID(account)
	if !hasCalendar {
		return res, nil
	}

	var cursor dbgen.SyncCursor
	if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).GetSyncCursor(ctx, dbgen.GetSyncCursorParams{
			AccountID: account.ID, CalendarID: calendarID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		cursor = row
		return err
	}); err != nil {
		return res, err
	}

	syncToken := ""
	if cursor.SyncToken != nil {
		syncToken = *cursor.SyncToken
	}

	pageToken := ""
	var nextSync string
	var applyFailures []error

	for {
		page, err := client.ListEvents(ctx, google.ListEventsInput{
			CalendarID: calendarID,
			SyncToken:  syncToken,
			PageToken:  pageToken,
			TimeMin:    g.clock.Now().Add(-30 * 24 * time.Hour),
			MaxResults: 250,
		})
		if err != nil {
			var apiErr *google.APIError
			switch {
			case errors.As(err, &apiErr) && apiErr.SyncTokenInvalid():
				// Google requires a full resync. Normal rather than a fault: a
				// token expires when unused, which happens whenever an
				// instance is off for a while.
				log.Info("google sync token expired, starting a full resync",
					"account", account.ID, "calendar", calendarID)
				if err := g.resetCursor(ctx, account, calendarID, "sync token expired"); err != nil {
					return res, err
				}
				res.FullResync = true
				syncToken, pageToken = "", ""
				continue
			default:
				return res, cmp.Or(g.accountFault(ctx, account, err), err)
			}
		}

		for _, event := range page.Items {
			if err := g.applyRemote(ctx, log, account, event); err != nil {
				if errors.Is(err, ErrAccountDisconnected) {
					return res, err
				}
				log.Warn("apply remote event", "event", event.ID, "error", err)
				applyFailures = append(applyFailures, fmt.Errorf("event %s: %w", event.ID, err))
			}
			res.Pulled++
		}

		if page.NextPageToken != "" {
			pageToken = page.NextPageToken
			continue
		}
		nextSync = page.NextSyncToken
		break
	}

	// An incremental sync reports each change once. Storing the token after an
	// event failed to apply would drop that change for good, so the cursor
	// stays where it is and the job retries the same window.
	if len(applyFailures) > 0 {
		if !giveUp {
			return res, errors.Join(applyFailures...)
		}
		log.Error("giving up on remote events that cannot be applied",
			"account", account.ID, "error", errors.Join(applyFailures...))
	}

	// Stored only after every page has been consumed. Saving it earlier would
	// skip whatever the remaining pages held, permanently.
	if nextSync != "" {
		if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			_, err := dbgen.New(tx).UpsertSyncCursor(ctx, dbgen.UpsertSyncCursorParams{
				AccountID:   account.ID,
				HouseholdID: account.HouseholdID,
				CalendarID:  calendarID,
				SyncToken:   &nextSync,
				Generation:  max(cursor.Generation, 1),
			})
			return err
		}); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (g *Google) resetCursor(ctx context.Context, account dbgen.CalendarAccount, calendarID, reason string) error {
	return g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		return dbgen.New(tx).ResetSyncCursor(ctx, dbgen.ResetSyncCursorParams{
			AccountID: account.ID, CalendarID: calendarID, LastError: &reason,
		})
	})
}

// applyRemote reconciles one event Google reported as changed.
func (g *Google) applyRemote(
	ctx context.Context,
	log *slog.Logger,
	account dbgen.CalendarAccount,
	event google.Event,
) error {
	// Events the user created themselves are none of Upkeepd's business. The
	// private marker is what tells them apart, which is why every write
	// carries one.
	if !event.IsUpkeepd() {
		return nil
	}

	return g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if err := stopIfRevoked(ctx, q, account); err != nil {
			return err
		}

		mapping, err := q.GetExternalEventByID(ctx, dbgen.GetExternalEventByIDParams{
			AccountID: account.ID, ExternalID: event.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// An event carrying the marker that Upkeepd has no mapping for.
			// Usually a leftover from a database restore, where the calendar
			// is ahead of the database.
			return nil
		}
		if err != nil {
			return err
		}

		if event.Cancelled() {
			// Deletion is not completion. Somebody tidying their calendar must
			// not silently mark a chore done; the mapping records the deletion
			// and the event is recreated on the next push.
			return q.MarkRemoteDeleted(ctx, dbgen.MarkRemoteDeletedParams{
				AccountID: account.ID, ExternalID: event.ID,
			})
		}

		if mapping.OccurrenceID == nil {
			return nil
		}

		// A remote time change is the one edit worth honouring: the user moved
		// the chore in their calendar, which is a legitimate reschedule of that
		// occurrence. Everything else Upkeepd owns and will overwrite.
		occ, err := q.GetOccurrence(ctx, dbgen.GetOccurrenceParams{
			HouseholdID: account.HouseholdID, ID: *mapping.OccurrenceID,
		})
		if err != nil {
			return err
		}
		if domain.OccurrenceState(occ.State).IsResolved() {
			return nil
		}
		household, err := q.GetHousehold(ctx, account.HouseholdID)
		if err != nil {
			return err
		}
		// Compare with what the push wrote, not with the stored due date. A
		// rolled overdue event sits on today by design, and reading that back
		// as a move would rewrite the real due date.
		written := occ
		if household.RollOverdueEvents {
			written = rolledToToday(occ, g.clock.Now())
		}
		start, moved := remoteMove(event, written)
		if !moved {
			return nil
		}
		return rescheduleFromRemote(ctx, log, tx, account, occ, mapping, start)
	})
}

// rescheduleFromRemote stores a move the user made at the provider, to one
// occurrence only.
func rescheduleFromRemote(
	ctx context.Context,
	log *slog.Logger,
	tx pgx.Tx,
	account dbgen.CalendarAccount,
	occ dbgen.TaskOccurrence,
	mapping dbgen.ExternalEvent,
	start time.Time,
) error {
	log.Info("remote reschedule",
		"occurrence", occ.ID, "surface", mapping.CalendarID,
		"from", occ.DueAt.Time, "to", start)

	windowEnd := occ.WindowEndAt
	if windowEnd.Valid {
		windowEnd.Time = windowEnd.Time.Add(start.Sub(occ.DueAt.Time))
	}
	// In a savepoint, because a refused move must leave the transaction
	// usable for the statement that answers it.
	err := attempt(ctx, tx, func(q *dbgen.Queries) error {
		_, err := q.RescheduleOccurrence(ctx, dbgen.RescheduleOccurrenceParams{
			HouseholdID: account.HouseholdID,
			ID:          occ.ID,
			DueAt:       pgtype.Timestamptz{Time: start, Valid: true},
			// The wall clock in the occurrence's own zone, the way the
			// projector stores it. The UTC reading is a different clock,
			// and every local-date view would read it as such.
			DueLocal:    localStamp(start, occ.DueTimezone),
			WindowEndAt: windowEnd,
		})
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, integrityViolationClass) {
		// The move cannot be stored, most often because the chore already
		// has an occurrence at that time. Retrying fails the same way, so
		// the sync goes on, and the cleared hash makes the next push put
		// the entry back on its real date.
		log.Warn("remote reschedule refused",
			"occurrence", occ.ID, "to", start, "error", err)
		return dbgen.New(tx).ClearExternalEventPayloadHash(ctx, dbgen.ClearExternalEventPayloadHashParams{
			HouseholdID: account.HouseholdID, ID: mapping.ID,
		})
	}
	return err
}

// integrityViolationClass begins every SQLSTATE for a constraint a write
// broke: 23505 for a unique one, 23514 for a check.
const integrityViolationClass = "23"

// remoteMove reports where the user put an event, and whether that differs
// from where Upkeepd wrote it.
//
// An all-day event carries a bare date. Read as midnight UTC and compared
// with the occurrence's instant, which is midnight in the household's zone,
// an untouched event in any zone west of Greenwich would read as moved to the
// previous evening. The push would then write the earlier date, and the next
// pull would move the chore back another day, every sync. A date is compared
// as a date, in the occurrence's zone, and a move keeps the occurrence's time
// of day.
func remoteMove(e google.Event, written dbgen.TaskOccurrence) (time.Time, bool) {
	switch {
	case e.Start.DateTime != "":
		start, err := time.Parse(time.RFC3339, e.Start.DateTime)
		if err != nil || start.Equal(written.DueAt.Time) {
			return time.Time{}, false
		}
		return start, true
	case e.Start.Date != "":
		date, err := time.Parse("2006-01-02", e.Start.Date)
		if err != nil {
			return time.Time{}, false
		}
		zone, err := time.LoadLocation(written.DueTimezone)
		if err != nil {
			return time.Time{}, false
		}
		local := written.DueLocal.Time
		if !written.DueLocal.Valid {
			local = written.DueAt.Time.In(zone)
		}
		if y, m, d := local.Date(); y == date.Year() && m == date.Month() && d == date.Day() {
			return time.Time{}, false
		}
		return time.Date(date.Year(), date.Month(), date.Day(),
			local.Hour(), local.Minute(), local.Second(), 0, zone), true
	default:
		return time.Time{}, false
	}
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// pushCompletions marks the kept entry done rather than removing it.
//
// Deleting on completion threw away the only record that the chore was ever
// done, in the one place the household actually looks. Google Tasks has a
// completed state, which is the whole point of writing tasks at all, and an
// event marked done says when the work happened.
//
// A failure here is retried on the next pass rather than abandoned: the row
// keeps completion_pushed_at unset until the provider has confirmed it.
func (g *Google) pushCompletions(
	ctx context.Context,
	log *slog.Logger,
	client *google.Client,
	account dbgen.CalendarAccount,
	res *SyncResult,
) error {
	var pending []dbgen.ListCompletionsToPushRow
	if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
		var err error
		pending, err = dbgen.New(tx).ListCompletionsToPush(ctx, dbgen.ListCompletionsToPushParams{
			AccountID: account.ID, MaxRows: 200,
		})
		return err
	}); err != nil {
		return err
	}

	for _, mapping := range pending {
		var err error
		if listID, isTask := taskListID(mapping.CalendarID); isTask {
			// The tick box Calendar has none of. Google files it under
			// Completed, where it stays.
			_, err = client.PatchTask(ctx, listID, mapping.ExternalID, google.Task{
				Status: "completed",
			})
		} else {
			// An event has no completed state, so the title and a muted color
			// carry it. A patch rather than an update, so anything the user
			// added to the event on their side survives.
			_, err = client.PatchEvent(ctx, mapping.CalendarID, mapping.ExternalID, google.Event{
				Summary: completedSummary(mapping.TaskTitle),
				ColorID: completedColorID,
			})
		}
		if err != nil {
			if stop := g.accountFault(ctx, account, err); stop != nil {
				return stop
			}
			log.Warn("mark remote item done",
				"item", mapping.ExternalID, "surface", mapping.CalendarID, "error", err)
			continue
		}
		res.Updated++

		if err := g.db.InHousehold(ctx, account.HouseholdID, func(tx pgx.Tx) error {
			return dbgen.New(tx).MarkCompletionPushed(ctx, dbgen.MarkCompletionPushedParams{
				HouseholdID: account.HouseholdID, ID: mapping.ID,
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

// completedPrefix marks an event done in the only field a calendar grid shows.
const completedPrefix = "\u2713 "

// completedColorID is Graphite, the grey Google uses for past and declined
// events, so a done chore recedes beside the ones still to do.
const completedColorID = "8"

func completedSummary(title string) string {
	if strings.HasPrefix(title, completedPrefix) {
		return title
	}
	return completedPrefix + title
}
