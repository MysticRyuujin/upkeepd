-- name: CreateFeed :one
INSERT INTO ics_feeds
    (household_id, token_hash, lookup, name, scope, visibility, user_id, task_category_id, action_links, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- Resolves a feed URL. Runs unscoped by necessity: the token is what
-- determines the household, so no scope can be set before this lookup. It
-- matches on the hash of a 256-bit secret, so it cannot be used to enumerate.
--
-- A feed answers as unknown while the account that made it, or the account it
-- is scoped to, is disabled. Nothing is revoked, so the feed answers again
-- when the account is enabled.
-- name: GetFeedByLookup :one
SELECT * FROM ics_feeds
WHERE lookup = $1 AND revoked_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM users
      WHERE users.id IN (ics_feeds.created_by, ics_feeds.user_id)
        AND users.disabled_at IS NOT NULL
  );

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

-- name: DeleteExpiredTombstones :execrows
DELETE FROM occurrence_tombstones WHERE expires_at < now();

-- Moves occurrences that have reached their due instant from planned to open.
-- name: PromoteDueOccurrences :execrows
UPDATE task_occurrences SET state = 'open', updated_at = now()
WHERE state = 'planned' AND due_at <= now();

-- Wakes occurrences whose snooze has lapsed.
-- name: WakeSnoozedOccurrences :execrows
UPDATE task_occurrences SET state = 'open', snoozed_until = NULL, updated_at = now()
WHERE state = 'snoozed' AND snoozed_until <= now();
