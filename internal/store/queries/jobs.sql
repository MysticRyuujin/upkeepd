-- name: EnqueueJob :one
INSERT INTO jobs (kind, household_id, payload, payload_version, dedupe_key, priority, run_at, max_attempts)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
-- The partial unique index covers only pending and running rows, so a job
-- that has already finished can be enqueued again under the same key.
ON CONFLICT (dedupe_key) WHERE dedupe_key IS NOT NULL AND state IN ('pending', 'running')
DO UPDATE SET run_at = LEAST(jobs.run_at, EXCLUDED.run_at)
RETURNING *;

-- Claims ready work for one worker.
--
-- SKIP LOCKED is what lets several workers pull from the same table without
-- blocking each other: a row another worker already holds is passed over
-- rather than waited on. The fencing token increments on every claim, so a
-- worker whose lease expired mid-flight can be told its result is stale.
-- name: ClaimJobs :many
UPDATE jobs SET
    state = 'running',
    attempts = attempts + 1,
    fencing_token = fencing_token + 1,
    lease_expires_at = now() + sqlc.arg(lease)::interval,
    updated_at = now()
WHERE id IN (
    SELECT id FROM jobs
    WHERE state = 'pending' AND run_at <= now()
    ORDER BY priority, run_at
    FOR UPDATE SKIP LOCKED
    LIMIT sqlc.arg(batch_size)
)
RETURNING *;

-- name: CompleteJob :execrows
UPDATE jobs SET state = 'succeeded', lease_expires_at = NULL, updated_at = now()
WHERE id = $1 AND fencing_token = $2 AND state = 'running';

-- Returns a job to the queue with backoff, or buries it once the attempt
-- budget is spent. A dead job is kept rather than deleted so an operator can
-- see what failed and why.
-- bury forces the dead state for an error that retrying cannot fix, such as a
-- malformed payload. Without it such a job fails identically until its whole
-- attempt budget is spent, filling the log over several hours to no purpose.
-- name: FailJob :execrows
UPDATE jobs SET
    state = CASE
        WHEN sqlc.arg(bury)::boolean OR attempts >= max_attempts
        THEN 'dead'::job_state
        ELSE 'pending'::job_state
    END,
    run_at = now() + sqlc.arg(backoff)::interval,
    lease_expires_at = NULL,
    last_error = sqlc.arg(error_text),
    updated_at = now()
WHERE id = $1 AND fencing_token = $2 AND state = 'running';

-- Recovers jobs whose worker died. The lease expiring is the only evidence
-- available: a crashed process cannot tell anyone it has gone.
--
-- A job that has spent its attempts is buried, as FailJob would. A job that
-- kills its worker every time never reaches FailJob, so without this it is
-- claimed again for ever.
-- name: ReapExpiredLeases :execrows
UPDATE jobs SET
    state = CASE
        WHEN attempts >= max_attempts THEN 'dead'::job_state
        ELSE 'pending'::job_state
    END,
    run_at = now(),
    lease_expires_at = NULL,
    last_error = 'worker lease expired',
    updated_at = now()
WHERE state = 'running' AND lease_expires_at < now();

-- name: CountJobsByState :many
SELECT state, count(*)::bigint AS total FROM jobs GROUP BY state;

-- name: DeleteFinishedJobs :execrows
DELETE FROM jobs
WHERE state = 'succeeded' AND updated_at < now() - sqlc.arg(older_than)::interval;

-- name: ListDeadJobs :many
SELECT * FROM jobs WHERE state = 'dead' ORDER BY updated_at DESC LIMIT sqlc.arg(max_rows);

-- name: RetryDeadJob :execrows
UPDATE jobs SET state = 'pending', attempts = 0, run_at = now(), updated_at = now()
WHERE id = $1 AND state = 'dead';

-- Lists tenants for instance-wide background work. Runs in maintenance mode,
-- which admits reading household rows and nothing else.
-- name: ListHouseholdsForMaintenance :many
SELECT id, timezone FROM households ORDER BY id;

-- name: JobRunning :one
SELECT EXISTS (
    SELECT 1 FROM jobs WHERE dedupe_key = $1 AND state = 'running'
)::boolean AS running;
