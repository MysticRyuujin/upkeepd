-- name: CreateTask :one
INSERT INTO tasks (household_id, task_category_id, asset_id, assigned_to, title, notes)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetTask :one
SELECT * FROM tasks WHERE household_id = $1 AND id = $2;

-- name: ListTasks :many
SELECT * FROM tasks
WHERE household_id = $1
  AND (archived_at IS NULL OR sqlc.arg(include_archived)::boolean)
ORDER BY title;

-- name: UpdateTask :one
UPDATE tasks
SET task_category_id = $3, asset_id = $4, assigned_to = $5, title = $6, notes = $7,
    archived_at = $8, snooze_default_days = $9, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: ClearTaskAssignments :exec
UPDATE tasks SET assigned_to = NULL, updated_at = now()
WHERE household_id = $1 AND assigned_to = $2;

-- name: SetCurrentRevision :exec
UPDATE tasks SET current_revision_id = $3, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- name: DeleteTask :execrows
DELETE FROM tasks WHERE household_id = $1 AND id = $2;

-- name: CreateScheduleRevision :one
INSERT INTO schedule_revisions (
    household_id, task_id, revision, kind, timezone, tzdb_version,
    all_day, local_time, rrule, due_on, interval_days,
    window_days, shift, season_start, season_end, created_at
) VALUES (
    $1, $2,
    -- The next revision number, computed in the same statement so two
    -- concurrent edits cannot both claim the same one.
    COALESCE((SELECT max(revision) FROM schedule_revisions WHERE task_id = $2), 0) + 1,
    $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
    -- Given by the caller's clock, because a meter time limit counts from it
    -- and is compared with that same clock.
    COALESCE(sqlc.narg(created_at)::timestamptz, now())
)
RETURNING *;

-- name: GetScheduleRevision :one
SELECT * FROM schedule_revisions WHERE household_id = $1 AND id = $2;

-- name: GetCurrentSchedule :one
SELECT r.* FROM schedule_revisions r
JOIN tasks t ON t.current_revision_id = r.id
WHERE t.household_id = $1 AND t.id = $2;

-- name: SupersedeRevision :exec
UPDATE schedule_revisions SET superseded_at = now()
WHERE household_id = $1 AND id = $2 AND superseded_at IS NULL;

-- name: ListMeterConditions :many
SELECT * FROM meter_conditions
WHERE household_id = $1 AND schedule_revision_id = $2;

-- name: CreateMeterCondition :one
INSERT INTO meter_conditions (household_id, schedule_revision_id, meter_id, threshold, baseline)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- A completion starts a new cycle, and the cycle is then counted from the
-- completion.
-- name: ClearMeterBaselines :exec
UPDATE meter_conditions c
SET baseline = NULL
FROM tasks t
WHERE t.household_id = $1 AND t.id = sqlc.arg(task_id)
  AND c.household_id = t.household_id AND c.schedule_revision_id = t.current_revision_id;

-- Moves the start of the cycle to what each meter reads now. A meter with no
-- reading keeps its baseline.
-- name: RebaseMeterConditions :exec
UPDATE meter_conditions c
SET baseline = COALESCE((
    SELECT r.value FROM meter_readings r
    WHERE r.household_id = c.household_id AND r.meter_id = c.meter_id
      AND NOT EXISTS (SELECT 1 FROM meter_readings s WHERE s.supersedes_id = r.id)
    ORDER BY r.observed_at DESC, r.recorded_at DESC, r.id DESC
    LIMIT 1
), c.baseline)
FROM tasks t
WHERE t.household_id = $1 AND t.id = sqlc.arg(task_id)
  AND c.household_id = t.household_id AND c.schedule_revision_id = t.current_revision_id;

-- The first reading of a meter is the baseline of a task that was made
-- before the meter had a reading and has not been completed since.
-- name: BaselineFromFirstReading :exec
UPDATE meter_conditions c
SET baseline = sqlc.arg(value)
FROM tasks t
WHERE t.household_id = $1 AND t.id = sqlc.arg(task_id)
  AND c.household_id = t.household_id AND c.schedule_revision_id = t.current_revision_id
  AND c.meter_id = sqlc.arg(meter_id)
  AND c.baseline IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM completions p
      WHERE p.household_id = t.household_id AND p.task_id = t.id
  );

-- Idempotent among live occurrences, so re-running the projector cannot create
-- a second pending occurrence for the same instant. The index is partial, so a
-- completed row does not block a new occurrence landing on the same date,
-- which is what happens when a task is finished early.
-- name: UpsertOccurrence :one
INSERT INTO task_occurrences (
    household_id, task_id, schedule_revision_id,
    due_at, due_local, due_timezone, all_day, window_end_at, state, meter_cycle_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (schedule_revision_id, due_at)
    WHERE state IN ('planned', 'open', 'snoozed')
DO UPDATE
SET window_end_at = EXCLUDED.window_end_at,
    -- Refreshed too, not just the window. These are what the agenda and the
    -- calendar feeds render from, and a live row kept whatever it was first
    -- written with: a corrected zone or an all-day toggle reached new
    -- occurrences and left the ones already projected showing the old reading.
    due_local = EXCLUDED.due_local,
    due_timezone = EXCLUDED.due_timezone,
    all_day = EXCLUDED.all_day,
    updated_at = now()
RETURNING *;

-- name: GetOccurrence :one
SELECT * FROM task_occurrences WHERE household_id = $1 AND id = $2;

-- The same row, locked for the rest of the transaction. Every state change
-- reads the current state, decides whether the transition is legal, and then
-- writes; without the lock two concurrent changes both read 'open' and the
-- second overwrites the first, so a chore can end up snoozed with a
-- completion row already recorded against it.
-- name: GetOccurrenceForUpdate :one
SELECT * FROM task_occurrences
WHERE household_id = $1 AND id = $2
FOR UPDATE;

-- name: SetOccurrenceState :one
UPDATE task_occurrences
SET state = $3, snoozed_until = $4, terminal_reason = $5, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- A move by the user. moved_from_local keeps the first due_local, so a second
-- move does not lose the date the schedule gave. A move back to that date
-- clears it.
-- name: RescheduleOccurrence :one
UPDATE task_occurrences
SET moved_from_local = NULLIF(COALESCE(moved_from_local, due_local), sqlc.arg(due_local)::timestamp),
    due_at = sqlc.arg(due_at), due_local = sqlc.arg(due_local), window_end_at = sqlc.narg(window_end_at),
    updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- The schedule dates of this revision that a moved occurrence came from. The
-- occurrence still stands for that date, so projection must not fill it.
-- Superseded and cancelled occurrences do not count, as in
-- ResolvedDueLocals.
-- name: MovedFromLocals :many
SELECT moved_from_local FROM task_occurrences
WHERE household_id = $1 AND schedule_revision_id = $2
  AND moved_from_local IS NOT NULL
  AND state IN ('planned', 'open', 'snoozed', 'completed', 'skipped');

-- A correction after the zone's rules changed. The wall clock in due_local
-- stays, so this is not a move. An occurrence that was moved since it was
-- read is left alone.
-- name: SetOccurrenceInstant :execrows
UPDATE task_occurrences
SET due_at = sqlc.arg(due_at), window_end_at = sqlc.narg(window_end_at), updated_at = now()
WHERE household_id = $1 AND id = $2 AND due_at = sqlc.arg(was)::timestamptz;

-- Retires the extra occurrence of a date. One that was completed, skipped, or
-- moved since it was read is left alone.
-- name: SupersedeLiveOccurrence :execrows
UPDATE task_occurrences
SET state = 'superseded', snoozed_until = NULL, terminal_reason = sqlc.arg(terminal_reason), updated_at = now()
WHERE household_id = $1 AND id = $2
  AND state IN ('planned', 'open', 'snoozed')
  AND due_at = sqlc.arg(was)::timestamptz;

-- Current revisions whose occurrences were computed with another release of
-- the time zone database.
-- name: RevisionsWithOtherTzdb :many
SELECT r.* FROM schedule_revisions r
JOIN tasks t ON t.household_id = r.household_id AND t.current_revision_id = r.id
WHERE r.household_id = $1 AND r.tzdb_version <> sqlc.arg(tzdb_version)
ORDER BY r.id
LIMIT sqlc.arg(max_rows);

-- name: SetRevisionTzdbVersion :exec
UPDATE schedule_revisions SET tzdb_version = $3
WHERE household_id = $1 AND id = $2;

-- name: FutureLiveOccurrences :many
SELECT * FROM task_occurrences
WHERE household_id = $1 AND schedule_revision_id = $2
  AND state IN ('planned', 'open', 'snoozed')
  AND due_at > sqlc.arg(now)::timestamptz
ORDER BY due_at;

-- Supersedes every unresolved occurrence of a task that is not on the current
-- revision. Run after a schedule edit so stale projections, and the calendar
-- events and completion tokens that point at them, are retired together.
-- name: SupersedeFutureOccurrences :many
UPDATE task_occurrences
SET state = 'superseded', snoozed_until = NULL, terminal_reason = 'schedule edited', updated_at = now()
WHERE household_id = $1 AND task_id = $2
  AND schedule_revision_id <> $3
  AND state IN ('planned', 'open', 'snoozed')
RETURNING *;

-- Tasks whose projection is running out.
--
-- Only fixed schedules are materialized ahead; every other kind knows just its
-- next occurrence and is re-projected the moment one closes. A fixed schedule
-- is filled to the horizon once and then only when it is completed or edited,
-- so one nobody touches runs out of dates and quietly disappears from the
-- agenda. This finds the ones to top up.
-- name: TasksNeedingProjection :many
SELECT t.id
FROM tasks t
JOIN schedule_revisions r ON r.id = t.current_revision_id
WHERE t.household_id = $1
  AND t.archived_at IS NULL
  AND r.kind = 'fixed'
  AND COALESCE((
      SELECT max(o.due_at) FROM task_occurrences o
      WHERE o.household_id = t.household_id AND o.task_id = t.id
        AND o.schedule_revision_id = r.id
        AND o.state IN ('planned', 'open', 'snoozed')
  ), '-infinity'::timestamptz) < sqlc.arg(before)::timestamptz
ORDER BY t.id
LIMIT sqlc.arg(max_rows);

-- Supersedes every unresolved occurrence of a task, whatever revision it is
-- on. Used when a task's history arrives after its schedule did, which is what
-- an import does: the projection made before the history was known has to be
-- retired outright, and it sits on the current revision, so
-- SupersedeFutureOccurrences would not match it.
-- name: SupersedeUnresolvedOccurrences :many
UPDATE task_occurrences
SET state = 'superseded', snoozed_until = NULL, terminal_reason = $3, updated_at = now()
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed')
RETURNING *;

-- name: CancelOccurrencesForTask :many
UPDATE task_occurrences
SET state = 'cancelled', snoozed_until = NULL, terminal_reason = $3, updated_at = now()
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed')
RETURNING *;

-- name: ListAgenda :many
SELECT sqlc.embed(task_occurrences), sqlc.embed(tasks)
FROM task_occurrences
JOIN tasks ON tasks.id = task_occurrences.task_id
WHERE task_occurrences.household_id = $1
  AND task_occurrences.state IN ('planned', 'open', 'snoozed')
  AND task_occurrences.due_at < sqlc.arg(until)::timestamptz
ORDER BY task_occurrences.due_at
LIMIT sqlc.arg(max_rows);

-- The earliest occurrence of a task still awaiting action, which is what
-- "next due" means. Deliberately its own query rather than a scan of
-- ListOccurrencesForTask: that one is newest-first and capped, so on a task
-- with a full projection window its rows are all months away.
-- name: NextDueOccurrence :one
SELECT * FROM task_occurrences
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed')
ORDER BY due_at
LIMIT 1;

-- Due instants of this revision that have already been closed, so a
-- projection does not re-propose a date the user has finished or dismissed.
-- The live-slot index deliberately ignores resolved rows, which is what lets a
-- task be completed early; without this the next projection would insert a
-- second row beside the completed one.
--
-- Bounded by the revision and by nothing else. A lower bound at the moment of
-- projection leaves out an instant closed earlier the same day.
-- name: ResolvedDueLocals :many
SELECT due_local FROM task_occurrences
WHERE household_id = $1 AND schedule_revision_id = $2
  -- Completed and skipped only: both are the user closing that date, and it
  -- must not come back. 'superseded' is Upkeepd retiring its own projection
  -- and 'cancelled' goes with a deleted task, so neither may block the date
  -- being projected again; treating them as closed makes a second projection
  -- pass erase the dates the first one just made.
  AND state IN ('completed', 'skipped');

-- Whether this revision has an occurrence the user closed. A one-time
-- schedule asks this of its own revision, not of the task: a task rescheduled
-- to a new date has history, and that history must not close the new date.
-- name: RevisionHasClosedOccurrence :one
SELECT EXISTS (
    SELECT 1 FROM task_occurrences
    WHERE household_id = $1 AND schedule_revision_id = $2
      AND state IN ('completed', 'skipped')
);

-- Tasks whose current schedule has a threshold on this meter. In id order, so
-- two readings that reach the same tasks lock them in the same order.
-- name: ListTasksWatchingMeter :many
SELECT t.id
FROM tasks t
JOIN meter_conditions c
  ON c.household_id = t.household_id AND c.schedule_revision_id = t.current_revision_id
WHERE t.household_id = $1 AND c.meter_id = $2
ORDER BY t.id;

-- Waits for any change in flight on a task's live occurrences. A completion
-- holds its occurrence until it commits, and what follows must read the
-- history that completion wrote.
-- name: LockLiveOccurrences :exec
SELECT 1 FROM task_occurrences
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed')
ORDER BY id
FOR UPDATE;

-- A task's writers take this row first and its occurrences second. Not FOR
-- UPDATE: every occurrence insert holds a key-share lock on the task, and a
-- completion makes one while it holds an occurrence this caller waits for.
-- name: LockTask :one
SELECT * FROM tasks WHERE household_id = $1 AND id = $2 FOR NO KEY UPDATE;

-- Supersedes the live occurrences of a task that a new forecast has left
-- behind. An occurrence at the forecast instant stays, and so does one already
-- due when the forecast is also "due now": that forecast is the moment of
-- asking, so it never equals the instant stored the last time. An occurrence
-- the user moved in a calendar stays until the task is due now.
-- name: SupersedeMovedOccurrences :many
UPDATE task_occurrences
SET state = 'superseded', snoozed_until = NULL, terminal_reason = sqlc.arg(terminal_reason), updated_at = now()
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed')
  AND due_at IS DISTINCT FROM sqlc.narg(forecast)::timestamptz
  AND NOT (sqlc.arg(due_now)::boolean AND due_at <= sqlc.arg(now)::timestamptz)
  AND (moved_from_local IS NULL OR sqlc.arg(due_now)::boolean)
RETURNING *;

-- name: ListOccurrencesForTask :many
SELECT * FROM task_occurrences
WHERE household_id = $1 AND task_id = $2
ORDER BY due_at DESC
LIMIT sqlc.arg(max_rows);

-- name: CountOpenOccurrences :one
SELECT count(*)::bigint FROM task_occurrences
WHERE household_id = $1 AND task_id = $2
  AND state IN ('planned', 'open', 'snoozed');

-- name: RecordCompletion :one
INSERT INTO completions
    (household_id, occurrence_id, task_id, performed_at, actor_user_id, source, note, meter_value)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (occurrence_id) DO NOTHING
RETURNING *;

-- Whether a completion was recorded while its task watched this meter and no
-- other. Only then is the completion's single meter_value a reading of this
-- meter.
-- name: CompletionMeasuredMeter :one
SELECT EXISTS (
    SELECT 1
    FROM task_occurrences o
    JOIN meter_conditions c
      ON c.household_id = o.household_id AND c.schedule_revision_id = o.schedule_revision_id
    WHERE o.household_id = $1 AND o.id = sqlc.arg(occurrence_id)
    GROUP BY o.id
    HAVING count(*) = 1 AND bool_and(c.meter_id = sqlc.arg(meter_id))
);

-- Anchors the next due date for an after-completion schedule. Ordered by when
-- the work was performed, not when it was recorded, so a backdated entry moves
-- the schedule to where it actually belongs.
-- name: LatestCompletion :one
SELECT * FROM completions
WHERE household_id = $1 AND task_id = $2
ORDER BY performed_at DESC
LIMIT 1;

-- The most recent occurrence closed without being done. Anchors the next due
-- date for a completion-based schedule that has never actually been completed,
-- so a skip moves the schedule on instead of proposing the same date again.
-- name: LatestSkippedOccurrence :one
SELECT * FROM task_occurrences
WHERE household_id = $1 AND task_id = $2 AND state = 'skipped'
ORDER BY due_at DESC
LIMIT 1;

-- name: ListCompletionsForTask :many
SELECT * FROM completions
WHERE household_id = $1 AND task_id = $2
ORDER BY performed_at;

-- name: ListCompletionsForHousehold :many
SELECT * FROM completions
WHERE household_id = $1
ORDER BY task_id, performed_at;

-- name: ListAgendaAcross :many
-- The agenda for every household the caller belongs to.
--
-- A household is a sharing boundary, not a place: locations are assets. So
-- the useful default is one agenda spanning everything, filtered client-side
-- by location or category rather than by switching tenant.
SELECT sqlc.embed(task_occurrences), sqlc.embed(tasks)
FROM task_occurrences
JOIN tasks ON tasks.id = task_occurrences.task_id
WHERE task_occurrences.household_id = ANY (sqlc.arg(household_ids)::uuid[])
  AND task_occurrences.state IN ('planned', 'open', 'snoozed')
  AND task_occurrences.due_at < sqlc.arg(until)::timestamptz
ORDER BY task_occurrences.due_at
LIMIT sqlc.arg(max_rows);

-- Recently completed chores, for the agenda and calendar views that offer to
-- show them. Kept out of ListAgendaAcross deliberately: that query orders
-- ascending under a row limit, so folding completions in would fill the limit
-- with the oldest ones and push the upcoming chores off the end.
-- name: ListCompletedAcross :many
SELECT sqlc.embed(task_occurrences), sqlc.embed(tasks)
FROM task_occurrences
JOIN tasks ON tasks.id = task_occurrences.task_id
WHERE task_occurrences.household_id = ANY (sqlc.arg(household_ids)::uuid[])
  AND task_occurrences.state = 'completed'
  AND task_occurrences.due_at >= sqlc.arg(since)::timestamptz
  AND task_occurrences.due_at < sqlc.arg(until)::timestamptz
ORDER BY task_occurrences.due_at DESC
LIMIT sqlc.arg(max_rows);

-- name: ListUnscheduledTasksAcross :many
SELECT tasks.*
FROM tasks
JOIN schedule_revisions ON schedule_revisions.id = tasks.current_revision_id
WHERE tasks.household_id = ANY (sqlc.arg(household_ids)::uuid[])
  AND tasks.archived_at IS NULL
  AND schedule_revisions.kind = 'unscheduled'
ORDER BY tasks.title;

-- name: ListAssetsAcross :many
SELECT * FROM assets
WHERE household_id = ANY (sqlc.arg(household_ids)::uuid[])
ORDER BY name;

-- name: ListTaskCategoriesAcross :many
SELECT * FROM task_categories
WHERE household_id = ANY (sqlc.arg(household_ids)::uuid[])
ORDER BY sort_order, name;

-- name: ListHouseholdsByID :many
SELECT * FROM households WHERE id = ANY (sqlc.arg(household_ids)::uuid[]) ORDER BY name;

-- A closed occurrence standing for one historical completion.
--
-- The source instance's occurrence ids mean nothing here, and completions
-- carries UNIQUE (occurrence_id), so hanging a whole history off the one
-- occurrence the import projected records the first entry and rejects the
-- rest. Each imported completion gets a row of its own, already resolved, so
-- it never appears on an agenda and never blocks the live-slot index.
-- name: ImportOccurrence :one
INSERT INTO task_occurrences (
    household_id, task_id, schedule_revision_id,
    due_at, due_local, due_timezone, all_day, state, terminal_reason
) VALUES ($1, $2, $3, $4, $5, $6, $7, 'completed', 'imported')
RETURNING *;

-- name: ImportCompletion :one
-- Records a historical completion during an import, without going through the
-- occurrence state machine. The occurrence it names was already created and
-- completed on the source instance; what matters here is the anchor date that
-- a completion-anchored schedule counts forward from.
INSERT INTO completions
    (household_id, occurrence_id, task_id, performed_at, actor_user_id, source, note, meter_value)
VALUES ($1, $2, $3, $4, $5, 'import', $6, $7)
RETURNING *;
