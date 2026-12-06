-- name: CreateFeed :one
INSERT INTO ics_feeds
    (household_id, token_hash, lookup, name, scope, visibility, user_id, task_category_id, action_links, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- Resolves a feed URL. Runs unscoped by necessity: the token is what
-- determines the household, so no scope can be set before this lookup. It
-- matches on the hash of a 256-bit secret, so it cannot be used to enumerate.
-- name: GetFeedByLookup :one
SELECT * FROM ics_feeds
WHERE lookup = $1 AND revoked_at IS NULL;

-- name: ListFeeds :many
SELECT * FROM ics_feeds
WHERE household_id = $1 AND revoked_at IS NULL
ORDER BY created_at;

-- name: RevokeFeed :one
UPDATE ics_feeds SET revoked_at = now()
WHERE household_id = $1 AND id = $2 AND revoked_at IS NULL
RETURNING action_links;

-- A member who leaves keeps no feed: neither one they made, whose URL they
-- hold, nor one scoped to them.
-- name: RevokeFeedsForUser :exec
UPDATE ics_feeds SET revoked_at = now()
WHERE household_id = $1 AND revoked_at IS NULL
  AND (created_by = sqlc.arg(user_id)::uuid OR user_id = sqlc.arg(user_id)::uuid);

-- Locked, so a render and a revoke of the same feed run one after the other.
-- A render that only read the row could pass this check, lose the race to a
-- revoke that also raises the link epoch, and then issue links at the new
-- epoch for a feed that no longer exists.
-- name: LockLiveFeed :one
SELECT id FROM ics_feeds
WHERE household_id = $1 AND id = $2 AND revoked_at IS NULL
FOR NO KEY UPDATE;

-- name: TouchFeed :exec
UPDATE ics_feeds SET last_read_at = now() WHERE id = $1;

-- Everything a feed should show. Resolved occurrences are included only when
-- recently retired, so a subscribing calendar sees the cancellation and
-- removes the event rather than keeping a ghost.
-- name: FeedOccurrences :many
SELECT sqlc.embed(task_occurrences), sqlc.embed(tasks)
FROM task_occurrences
JOIN tasks ON tasks.id = task_occurrences.task_id
WHERE task_occurrences.household_id = $1
  AND (
      task_occurrences.due_at BETWEEN sqlc.arg(since)::timestamptz AND sqlc.arg(until)::timestamptz
      -- An open chore missed before the window still has an event to keep
      -- moving onto today.
      OR (sqlc.arg(include_open_overdue)::boolean
          AND task_occurrences.state = 'open'
          AND task_occurrences.due_at < sqlc.arg(since)::timestamptz)
  )
  AND (sqlc.narg(user_id)::uuid IS NULL OR tasks.assigned_to = sqlc.narg(user_id)::uuid)
  AND (sqlc.narg(task_category_id)::uuid IS NULL OR tasks.task_category_id = sqlc.narg(task_category_id)::uuid)
  AND (
      task_occurrences.state IN ('planned', 'open', 'snoozed')
      OR task_occurrences.updated_at > now() - interval '30 days'
  )
ORDER BY task_occurrences.due_at
LIMIT sqlc.arg(max_rows);

-- Writes the row for an occurrence's completion link, or refreshes the one
-- already there.
--
-- The hash is deterministic, so re-issuing a link lands on the same row rather
-- than adding another; a random secret could never do this, because only the
-- hash is stored and the secret could not be reproduced. The update clears
-- revoked_at so a reopened occurrence gets a working link again, and moves the
-- expiry out so a long-lived event does not lose its link mid-life.
-- name: UpsertCompletionToken :one
INSERT INTO completion_tokens
    (token_hash, household_id, occurrence_id, schedule_revision_id, expires_at, link_epoch)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (token_hash) DO UPDATE
SET schedule_revision_id = EXCLUDED.schedule_revision_id,
    expires_at           = EXCLUDED.expires_at,
    revoked_at           = NULL,
    used_at              = NULL
RETURNING *;

-- Looks a token up without a household scope, because the token is what
-- identifies the household. Row-level security is bypassed for this one read
-- by running it unscoped; it matches on a hash, so it cannot enumerate.
-- name: GetCompletionToken :one
SELECT * FROM completion_tokens WHERE token_hash = $1;

-- name: MarkTokenUsed :exec
UPDATE completion_tokens SET used_at = now() WHERE token_hash = $1 AND used_at IS NULL;

-- Revoked the moment an occurrence leaves the actionable states, so a link
-- already printed into a calendar event stops working.
-- name: RevokeTokensForOccurrence :execrows
UPDATE completion_tokens SET revoked_at = now()
WHERE occurrence_id = $1 AND revoked_at IS NULL;

-- name: DeleteExpiredTokens :execrows
DELETE FROM completion_tokens WHERE expires_at < now() - interval '30 days';

-- name: CreateTombstone :exec
INSERT INTO occurrence_tombstones (occurrence_id, household_id, task_title, reason)
VALUES ($1, $2, $3, $4)
ON CONFLICT (occurrence_id) DO NOTHING;

-- name: GetTombstone :one
SELECT * FROM occurrence_tombstones WHERE occurrence_id = $1;

-- name: DeleteExpiredTombstones :execrows
DELETE FROM occurrence_tombstones WHERE expires_at < now();

-- name: UpsertNotificationSettings :one
INSERT INTO notification_settings
    (user_id, household_id, email_enabled, push_enabled, ntfy_topic, gotify_url,
     webhook_url, channel_secrets, allow_private, lead_minutes, digest_hour)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (user_id, household_id) DO UPDATE SET
    email_enabled = EXCLUDED.email_enabled,
    push_enabled = EXCLUDED.push_enabled,
    ntfy_topic = EXCLUDED.ntfy_topic,
    gotify_url = EXCLUDED.gotify_url,
    webhook_url = EXCLUDED.webhook_url,
    channel_secrets = EXCLUDED.channel_secrets,
    allow_private = EXCLUDED.allow_private,
    lead_minutes = EXCLUDED.lead_minutes,
    digest_hour = EXCLUDED.digest_hour,
    updated_at = now()
RETURNING *;

-- Drops one person's notification settings for one household. Called when they
-- leave it: membership is what entitles somebody to be told about a household's
-- chores, and the settings row is not covered by the membership cascade, so a
-- former member would otherwise keep receiving reminders.
-- name: DeleteNotificationSettings :execrows
DELETE FROM notification_settings WHERE user_id = $1 AND household_id = $2;

-- name: GetNotificationSettings :one
SELECT * FROM notification_settings WHERE user_id = $1 AND household_id = $2;

-- name: ListHouseholdNotificationTargets :many
SELECT sqlc.embed(notification_settings), sqlc.embed(users)
FROM notification_settings
JOIN users ON users.id = notification_settings.user_id
WHERE notification_settings.household_id = $1 AND users.disabled_at IS NULL;

-- name: AddPushSubscription :one
INSERT INTO push_subscriptions (user_id, endpoint, p256dh, auth, user_agent)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (endpoint) DO UPDATE
SET p256dh = EXCLUDED.p256dh, auth = EXCLUDED.auth, expired_at = NULL
RETURNING *;

-- name: ListPushSubscriptions :many
SELECT * FROM push_subscriptions WHERE user_id = $1 AND expired_at IS NULL;

-- name: ExpirePushSubscription :exec
UPDATE push_subscriptions SET expired_at = now() WHERE endpoint = $1;

-- Claims one reminder for one person, or takes over a claim nobody finished.
--
-- The insert is the lock: a second worker gets no rows and stops. The conflict
-- branch exists because a worker can die between claiming and sending, and a
-- claim that stands for ever with no confirmation means that reminder is never
-- delivered by anyone. Only an unconfirmed claim older than the grace period
-- can be taken, so a send still in flight is left alone.
-- name: RecordReminder :execrows
INSERT INTO reminder_log (occurrence_id, user_id, kind)
VALUES ($1, $2, $3)
ON CONFLICT (occurrence_id, user_id, kind) DO UPDATE
SET sent_at = now()
WHERE reminder_log.confirmed_at IS NULL
  AND reminder_log.sent_at < now() - sqlc.arg(stale_after)::interval;

-- name: ConfirmReminder :exec
UPDATE reminder_log SET confirmed_at = now()
WHERE occurrence_id = $1 AND user_id = $2 AND kind = $3;

-- name: ReleaseReminder :exec
DELETE FROM reminder_log
WHERE occurrence_id = $1 AND user_id = $2 AND kind = $3;

-- name: DeleteOldReminderLog :execrows
DELETE FROM reminder_log WHERE sent_at < now() - interval '90 days';

-- Occurrences that have come due and still have somebody to tell.
--
-- The anti-join against reminder_log is what makes a second worker run
-- harmless. It is per recipient, not per occurrence: claims are recorded per
-- user, so excluding an occurrence as soon as any one row existed meant a
-- member who joined after the first send was never told about work that was
-- already due.
--
-- Assignment is part of the target set, because delivery skips everybody but
-- the assignee. Without it here, an assigned chore would look like it still
-- had people to tell for ever, and the tick would enqueue a job for it every
-- time round.
--
-- An unconfirmed claim older than stale_after does not exclude the row. A job
-- that ran out of attempts leaves its claim behind, and only a new job can
-- take it over through RecordReminder.
--
-- Ids only: the tick turns each row into one deduplicated job and the worker
-- reads the occurrence again when it runs, so joining the task and the
-- household here would carry columns nothing looks at.
-- name: DueForReminder :many
SELECT task_occurrences.id, task_occurrences.household_id
FROM task_occurrences
JOIN tasks ON tasks.id = task_occurrences.task_id
WHERE task_occurrences.state IN ('planned', 'open')
  AND task_occurrences.due_at <= sqlc.arg(cutoff)::timestamptz
  AND EXISTS (
      SELECT 1
      FROM notification_settings ns
      JOIN users u ON u.id = ns.user_id
      WHERE ns.household_id = task_occurrences.household_id
        AND u.disabled_at IS NULL
        AND (tasks.assigned_to IS NULL OR tasks.assigned_to = ns.user_id)
        AND NOT EXISTS (
            SELECT 1 FROM reminder_log r
            WHERE r.occurrence_id = task_occurrences.id
              AND r.user_id = ns.user_id
              AND r.kind = 'due'
              AND (r.confirmed_at IS NOT NULL
                   OR r.sent_at >= now() - sqlc.arg(stale_after)::interval)
        )
  )
ORDER BY task_occurrences.due_at
LIMIT sqlc.arg(max_rows);

-- Moves occurrences that have reached their due instant from planned to open.
-- name: PromoteDueOccurrences :execrows
UPDATE task_occurrences SET state = 'open', updated_at = now()
WHERE state = 'planned' AND due_at <= now();

-- Wakes occurrences whose snooze has lapsed.
-- name: WakeSnoozedOccurrences :execrows
UPDATE task_occurrences SET state = 'open', snoozed_until = NULL, updated_at = now()
WHERE state = 'snoozed' AND snoozed_until <= now();
