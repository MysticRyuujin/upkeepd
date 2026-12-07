-- Any instance administrator may replace these. The route is gated on that,
-- and it did not used to be: the previous version let only whoever wrote the
-- row first change it, which was standing in for an authorisation check. It
-- also locked out every other administrator, and if the first writer was an
-- ordinary member, as an ungated route allowed, it locked out all of them.
-- name: UpsertProviderCredentials :one
INSERT INTO provider_credentials (provider, client_id, client_secret, configured_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT (provider) DO UPDATE
SET client_id = EXCLUDED.client_id,
    client_secret = EXCLUDED.client_secret,
    configured_by = EXCLUDED.configured_by,
    updated_at = now()
RETURNING *;

-- name: GetProviderCredentials :one
SELECT * FROM provider_credentials WHERE provider = $1;

-- name: DeleteProviderCredentials :exec
DELETE FROM provider_credentials WHERE provider = $1;

-- name: CreateOAuthState :exec
INSERT INTO oauth_states
    (state_hash, household_id, user_id, provider, code_verifier, redirect_uri,
     surfaces, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- The callback carries only the state parameter, so this runs before any
-- household is known.
-- name: ConsumeOAuthState :one
DELETE FROM oauth_states
WHERE state_hash = $1 AND expires_at > now()
RETURNING *;

-- name: DeleteExpiredOAuthStates :execrows
DELETE FROM oauth_states WHERE expires_at < now();

-- name: UpsertCalendarAccount :one
INSERT INTO calendar_accounts
    (id, household_id, user_id, provider, external_id, display_name,
     refresh_token, access_token, token_expires_at, scopes, target_calendar_id,
     allow_private, surfaces, home_origin)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (household_id, provider, external_id) DO UPDATE
SET display_name = EXCLUDED.display_name,
    -- A refresh token is only issued on first consent, so a reconnect that
    -- returns none must keep the one already stored rather than blank it.
    refresh_token = COALESCE(EXCLUDED.refresh_token, calendar_accounts.refresh_token),
    access_token = EXCLUDED.access_token,
    token_expires_at = EXCLUDED.token_expires_at,
    scopes = EXCLUDED.scopes,
    -- A reconnect that names a calendar means to use it. Keeping the stored
    -- one made reconnecting to a different calendar do nothing visible.
    target_calendar_id = COALESCE(EXCLUDED.target_calendar_id, calendar_accounts.target_calendar_id),
    allow_private = EXCLUDED.allow_private,
    home_origin = EXCLUDED.home_origin,
    -- A reconnect states the surfaces afresh: it is the screen the user just
    -- chose them on, and the scopes granted alongside have to agree.
    surfaces = EXCLUDED.surfaces,
    -- Whoever reconnects holds the account from then on. Without this a row
    -- revoked with its first owner would stay theirs, and stay revoked.
    user_id = EXCLUDED.user_id,
    revoked_at = NULL,
    disconnected_at = NULL,
    last_error = NULL,
    updated_at = now()
RETURNING *;

-- Rebinds the credentials to the row an upsert landed on. It leaves revoked_at
-- alone: only the upsert, which runs under the membership lock, restores a row.
-- name: ResealCalendarAccount :one
UPDATE calendar_accounts
SET refresh_token = $3, access_token = $4, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: GetCalendarAccount :one
SELECT * FROM calendar_accounts WHERE household_id = $1 AND id = $2;

-- name: ListCalendarAccounts :many
SELECT * FROM calendar_accounts
WHERE household_id = $1 AND revoked_at IS NULL
ORDER BY provider, display_name;

-- name: ListActiveAccountsForProvider :many
SELECT * FROM calendar_accounts
WHERE household_id = $1 AND provider = $2 AND disconnected_at IS NULL
  AND revoked_at IS NULL;

-- name: UpdateAccountTokens :exec
UPDATE calendar_accounts
SET access_token = $3, token_expires_at = $4, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- name: SetAccountTargetCalendar :exec
UPDATE calendar_accounts SET target_calendar_id = $3, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- Marks an account as needing reconnection. The UI shows it rather than the
-- integration going quietly silent.
-- name: DisconnectAccount :exec
UPDATE calendar_accounts
SET disconnected_at = now(), last_error = $3, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- A fault at the provider that is not a lost credential, so the account stays
-- connected. NULL clears it after a sync that worked. A disconnected account
-- keeps the reason it was disconnected for.
-- name: SetCalendarAccountError :exec
UPDATE calendar_accounts
SET last_error = sqlc.narg(last_error), updated_at = now()
WHERE household_id = $1 AND id = $2
  AND disconnected_at IS NULL
  AND last_error IS DISTINCT FROM sqlc.narg(last_error);

-- name: DeleteCalendarAccount :execrows
DELETE FROM calendar_accounts WHERE household_id = $1 AND id = $2;

-- name: UpsertExternalEvent :one
INSERT INTO external_events
    (household_id, account_id, occurrence_id, external_id, calendar_id,
     ical_uid, etag, remote_updated_at, payload_hash, local_revision)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (account_id, external_id) DO UPDATE
SET occurrence_id = EXCLUDED.occurrence_id,
    ical_uid = EXCLUDED.ical_uid,
    etag = EXCLUDED.etag,
    remote_updated_at = EXCLUDED.remote_updated_at,
    payload_hash = EXCLUDED.payload_hash,
    local_revision = EXCLUDED.local_revision,
    remote_deleted_at = NULL,
    updated_at = now()
RETURNING *;

-- name: GetExternalEventForOccurrence :one
SELECT * FROM external_events
WHERE household_id = $1 AND account_id = $2 AND occurrence_id = $3;

-- Every mapping one calendar holds, for a push pass that is about to compare a
-- few hundred occurrences against it. One query rather than one per
-- occurrence, which is the same round trip repeated until the sync is slow.
--
-- Keyed on the calendar as well as the account, because a Google account syncs
-- its calendar and its task list on the same pass and both write their
-- mappings here. Without the calendar the calendar pass can pick up a Tasks
-- mapping and send a task id to the Calendar API.
-- name: ListExternalEventsForCalendar :many
SELECT * FROM external_events
WHERE household_id = $1 AND account_id = $2 AND calendar_id = $3
  AND occurrence_id IS NOT NULL;

-- name: GetExternalEventByID :one
SELECT * FROM external_events WHERE account_id = $1 AND external_id = $2;

-- name: MarkRemoteDeleted :exec
UPDATE external_events SET remote_deleted_at = now(), updated_at = now()
WHERE account_id = $1 AND external_id = $2;

-- Kept until the provider confirms removal. Dropping the mapping straight away
-- lets the next reconciliation recreate the event as an orphan.
-- name: TombstoneExternalEvent :exec
UPDATE external_events SET tombstoned_at = now(), occurrence_id = NULL, updated_at = now()
WHERE household_id = $1 AND occurrence_id = $2;

-- Completion keeps the entry instead of removing it: Google Tasks has a real
-- completed state, and an event is the record of when the work happened. The
-- occurrence is kept on the row, because it is what says which task the
-- completion belongs to when the older ones are swept.
-- name: RetainCompletedExternalEvent :execrows
UPDATE external_events
SET completed_at = now(), completion_pushed_at = NULL, updated_at = now()
WHERE household_id = $1 AND occurrence_id = $2 AND tombstoned_at IS NULL;

-- Only the most recent completion per task survives. The rest are tombstoned
-- like any other removal, so the existing deletion push takes them out of the
-- provider rather than a second path having to.
-- name: SupersedeOlderCompletions :execrows
UPDATE external_events AS e
SET tombstoned_at = now(), occurrence_id = NULL, updated_at = now()
FROM task_occurrences AS o
WHERE e.household_id = $1
  AND e.occurrence_id = o.id
  AND o.task_id = $2
  AND e.completed_at IS NOT NULL
  AND e.tombstoned_at IS NULL
  AND e.occurrence_id <> sqlc.arg(keep_occurrence);

-- The title comes along because an event has no completed state: the only
-- place a calendar grid can show one is the summary, and that is the task
-- title the event was written with.
-- name: ListCompletionsToPush :many
SELECT e.*, t.title AS task_title
FROM external_events AS e
JOIN task_occurrences AS o ON o.id = e.occurrence_id
JOIN tasks AS t ON t.id = o.task_id
WHERE e.account_id = $1
  AND e.completed_at IS NOT NULL
  AND e.completion_pushed_at IS NULL
  AND e.tombstoned_at IS NULL
ORDER BY e.completed_at
LIMIT sqlc.arg(max_rows);

-- name: MarkCompletionPushed :exec
UPDATE external_events
SET completion_pushed_at = now(), updated_at = now()
WHERE household_id = $1 AND id = $2;

-- name: ListTombstonedEvents :many
SELECT * FROM external_events
WHERE account_id = $1 AND tombstoned_at IS NOT NULL
ORDER BY tombstoned_at
LIMIT sqlc.arg(max_rows);

-- name: DeleteExternalEvent :exec
DELETE FROM external_events WHERE household_id = $1 AND id = $2;

-- Retires one mapping, for the sync that finds it attached to an occurrence
-- that is already closed.
-- name: TombstoneExternalEventByID :exec
UPDATE external_events
SET tombstoned_at = COALESCE(tombstoned_at, now()), occurrence_id = NULL, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- Retires every mapping of a task that is about to be deleted. The cascade
-- only clears occurrence_id, and a mapping left like that is never deleted at
-- the provider.
-- name: TombstoneExternalEventsForTask :exec
UPDATE external_events AS e
SET tombstoned_at = COALESCE(e.tombstoned_at, now()), occurrence_id = NULL, updated_at = now()
FROM task_occurrences AS o
WHERE e.household_id = $1
  AND o.household_id = e.household_id
  AND o.id = e.occurrence_id
  AND o.task_id = $2;

-- Records the validators a CalDAV server reported on a pull. An object the
-- server lists is there, so a deletion recorded earlier no longer holds.
-- name: RefreshExternalEventETags :exec
UPDATE external_events AS e
SET etag = r.etag, remote_deleted_at = NULL, updated_at = now()
FROM (
    SELECT unnest(sqlc.arg(external_ids)::text[]) AS external_id,
           unnest(sqlc.arg(etags)::text[]) AS etag
) AS r
WHERE e.household_id = $1
  AND e.account_id = $2
  AND e.external_id = r.external_id
  AND (e.etag IS DISTINCT FROM r.etag OR e.remote_deleted_at IS NOT NULL);

-- Makes the next push write the event again, whatever it last sent.
-- name: ClearExternalEventPayloadHash :exec
UPDATE external_events SET payload_hash = NULL, updated_at = now()
WHERE household_id = $1 AND id = $2;

-- name: ListEventsForAccount :many
SELECT * FROM external_events
WHERE account_id = $1 AND tombstoned_at IS NULL
ORDER BY created_at;

-- name: UpsertSyncCursor :one
INSERT INTO sync_cursors
    (account_id, household_id, calendar_id, sync_token, page_token, generation, last_synced_at)
VALUES ($1, $2, $3, $4, $5, $6, now())
ON CONFLICT (account_id, calendar_id) DO UPDATE
SET sync_token = EXCLUDED.sync_token,
    page_token = EXCLUDED.page_token,
    generation = EXCLUDED.generation,
    last_synced_at = now(),
    last_error = NULL
RETURNING *;

-- name: GetSyncCursor :one
SELECT * FROM sync_cursors WHERE account_id = $1 AND calendar_id = $2;

-- Invalidates the position after a 410, so the next run does a full sync.
-- name: ResetSyncCursor :exec
UPDATE sync_cursors
SET sync_token = NULL, page_token = NULL, generation = generation + 1,
    last_error = $3
WHERE account_id = $1 AND calendar_id = $2;

-- name: CreateWatchChannel :one
INSERT INTO watch_channels
    (household_id, account_id, calendar_id, channel_id, resource_id, verification_token, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- A webhook arrives with only the channel id, before any household is known.
-- name: GetWatchChannel :one
SELECT * FROM watch_channels WHERE channel_id = $1;

-- Renewal is driven by the expiration Google returned, never by an assumed
-- interval: the default TTL is seven days and the value is authoritative.
-- name: ListExpiringWatchChannels :many
SELECT * FROM watch_channels
WHERE expires_at < sqlc.arg(before)::timestamptz AND degraded_at IS NULL
ORDER BY expires_at
LIMIT sqlc.arg(max_rows);

-- name: MarkWatchDegraded :exec
UPDATE watch_channels SET degraded_at = now() WHERE channel_id = $1;

-- name: DeleteWatchChannel :exec
DELETE FROM watch_channels WHERE household_id = $1 AND channel_id = $2;

-- name: SetCalendarAccountSurfaces :one
UPDATE calendar_accounts
SET surfaces = $3, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- Retires everything written to one surface of an account.
--
-- Run when that surface is switched off. Tombstoning rather than deleting is
-- what makes the next deletion pass remove the events or tasks from the
-- provider: dropping the rows outright would abandon them in somebody's
-- calendar or task list with nothing left that knows they came from here.
--
-- The surface is the calendar id: a Google Tasks mapping records its list as
-- "tasks:<listID>", so the prefix is what tells the two apart.
-- name: TombstoneAccountSurface :execrows
UPDATE external_events
SET tombstoned_at = now(), occurrence_id = NULL, updated_at = now()
WHERE household_id = $1
  AND account_id = $2
  AND tombstoned_at IS NULL
  AND (calendar_id LIKE 'tasks:%') = sqlc.arg(tasks)::boolean;

-- Marks the accounts a departing member connected. A revoked account is
-- written to by nothing but its cleanup job.
-- name: RevokeCalendarAccountsForUser :many
UPDATE calendar_accounts SET revoked_at = now(), updated_at = now()
WHERE household_id = $1 AND user_id = $2 AND revoked_at IS NULL
RETURNING id;

-- Locked, so a reconnect waits for the cleanup step that holds it, and the
-- step sees a reconnect that came first as no row.
-- name: LockRevokedCalendarAccount :one
SELECT id FROM calendar_accounts
WHERE household_id = $1 AND id = $2 AND revoked_at IS NOT NULL
FOR SHARE;

-- name: CalendarAccountRevoked :one
SELECT (revoked_at IS NOT NULL)::boolean AS revoked
FROM calendar_accounts WHERE household_id = $1 AND id = $2;

-- Only a revoked row, so a reconnect that lands while the cleanup runs keeps
-- the account it just restored.
-- name: DeleteRevokedCalendarAccount :one
DELETE FROM calendar_accounts
WHERE household_id = $1 AND id = $2 AND revoked_at IS NOT NULL
RETURNING *;

-- Retires every mapping an account holds, whatever the surface, so the
-- deletion pass takes all of it out of the provider.
-- name: TombstoneAccountEvents :exec
UPDATE external_events
SET tombstoned_at = COALESCE(tombstoned_at, now()), occurrence_id = NULL, updated_at = now()
WHERE household_id = $1
  AND account_id = $2
  AND (tombstoned_at IS NULL OR occurrence_id IS NOT NULL);
