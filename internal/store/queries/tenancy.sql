-- name: CreateHousehold :one
INSERT INTO households (id, name, timezone, locale, unit_system, week_start, roll_overdue_events)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetHousehold :one
SELECT * FROM households WHERE id = $1;

-- name: UpdateHousehold :one
UPDATE households
SET name = $2, timezone = $3, locale = $4, unit_system = $5, week_start = $6,
    roll_overdue_events = $7, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: AddMember :one
INSERT INTO household_members (household_id, user_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (household_id, user_id) DO UPDATE SET role = EXCLUDED.role
RETURNING *;

-- name: AddMemberIfAbsent :one
-- Returns no row for somebody already in the household, so their role stays.
INSERT INTO household_members (household_id, user_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (household_id, user_id) DO NOTHING
RETURNING *;

-- Withdraws every completion link the household has issued. The links are
-- derived from the epoch, so the next render or sync issues new ones.
-- name: BumpLinkEpoch :exec
UPDATE households SET link_epoch = link_epoch + 1 WHERE id = $1;

-- Locked, so a completion by link and a withdrawal of the links run one after
-- the other: BumpLinkEpoch updates this row and waits for the completion.
-- name: LockLinkEpoch :one
SELECT link_epoch FROM households WHERE id = $1 FOR SHARE;

-- Locked, so a write that names a member and that member's removal run one
-- after the other: the removal either sees the write or the write sees the
-- member gone.
-- name: LockMemberUser :exec
-- Taken before LockMembership. Deleting an account locks the user row and then
-- removes the memberships, so a writer that held the membership first and then
-- needed the user row for a foreign key would deadlock with it.
SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE;

-- name: LockMembership :one
SELECT role FROM household_members
WHERE household_id = $1 AND user_id = $2
FOR SHARE;

-- name: RemoveMember :execrows
DELETE FROM household_members WHERE household_id = $1 AND user_id = $2;

-- name: GetMembership :one
SELECT * FROM household_members WHERE household_id = $1 AND user_id = $2;

-- name: ListMembers :many
SELECT sqlc.embed(household_members), sqlc.embed(users)
FROM household_members
JOIN users ON users.id = household_members.user_id
WHERE household_members.household_id = $1
ORDER BY household_members.joined_at;

-- Runs outside any household scope: it is what discovers the scope. Reading
-- household_members directly here is safe because it filters by the
-- authenticated user, not by a household the caller named.
-- name: ListHouseholdIDsForUser :many
SELECT household_id, role FROM household_members WHERE user_id = $1 ORDER BY joined_at;

-- name: CountSoleOwnerships :one
-- Households where this user is the only owner. Deleting the account would
-- cascade their membership away and leave those households with nobody able
-- to invite, change roles, or delete them.
SELECT count(*) FROM household_members m
WHERE m.user_id = $1
  AND m.role = 'owner'
  AND (
      SELECT count(*) FROM household_members o
      WHERE o.household_id = m.household_id AND o.role = 'owner'
  ) = 1;

-- name: CountOwners :one
SELECT count(*)::bigint FROM household_members
WHERE household_id = $1 AND role = 'owner';

-- Serializes the "a household must keep an owner" check.
--
-- Counting owners and then writing are two statements, and under READ
-- COMMITTED two transactions removing the last two owners each see a count of
-- two and each proceed, leaving none. Every caller that is about to change or
-- remove an owner takes this lock first, so the count they read cannot move
-- underneath them.
-- name: LockHouseholdOwners :exec
SELECT pg_advisory_xact_lock(hashtext('upkeepd.household_owners'), hashtext($1::text));

-- Every household on the instance, for the administration screen.
--
-- Deliberately counts nothing but members. An asset or task count would read
-- through a policy that knows only about current_household_ids(), and this runs
-- with no household scope, so those sub-selects would return zero for every row
-- rather than fail. ListAccounts learned that the hard way. The per-household
-- counts come from HouseholdDeleteImpact, which runs inside the household.
-- name: ListHouseholdsForAdmin :many
SELECT
    sqlc.embed(households),
    (
        SELECT count(*) FROM household_members m
        WHERE m.household_id = households.id
    )::bigint AS member_count,
    (
        SELECT count(*) FROM household_members m
        WHERE m.household_id = households.id AND m.role = 'owner'
    )::bigint AS owner_count
FROM households
ORDER BY households.created_at;

-- The members of one household, for administration. Separate from ListMembers
-- because that one runs inside a household scope the administrator does not
-- have: reading who is in a household must not require entering it.
-- name: ListMembersForAdmin :many
SELECT sqlc.embed(household_members), sqlc.embed(users)
FROM household_members
JOIN users ON users.id = household_members.user_id
WHERE household_members.household_id = $1
ORDER BY household_members.role, household_members.joined_at;

-- An administrator's live entry into one household, or no row.
--
-- The expiry is compared against a time the caller supplies rather than
-- now(), so the service clock decides when a grant ends. Two clocks deciding
-- one deadline is how a grant expires at a moment nothing in the application
-- agrees with, and it makes the window untestable.
-- name: GetAdminGrant :one
SELECT * FROM admin_household_grants
WHERE user_id = $1 AND household_id = $2 AND expires_at > sqlc.arg(as_of);

-- name: UpsertAdminGrant :one
INSERT INTO admin_household_grants (user_id, household_id, reason, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, household_id) DO UPDATE
SET reason = EXCLUDED.reason,
    granted_at = now(),
    expires_at = EXCLUDED.expires_at
RETURNING *;

-- name: DeleteAdminGrant :execrows
DELETE FROM admin_household_grants WHERE user_id = $1 AND household_id = $2;

-- name: ListAdminGrantsForUser :many
SELECT * FROM admin_household_grants
WHERE user_id = $1 AND expires_at > sqlc.arg(as_of)
ORDER BY granted_at DESC;

-- Swept by the prune job. An expired row grants nothing, because GetAdminGrant
-- filters on the expiry, so this is housekeeping rather than a control.
-- name: DeleteExpiredAdminGrants :execrows
DELETE FROM admin_household_grants WHERE expires_at < sqlc.arg(as_of);

-- name: WriteAuditEntry :exec
INSERT INTO audit_log (
    household_id, actor_user_id, action, subject, subject_id,
    by_instance_admin, detail
)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- What administration did, newest first. The policy admits only rows written
-- with by_instance_admin, so this cannot reach a household's own history.
-- name: ListAdminAuditEntries :many
SELECT sqlc.embed(audit_log), users.display_name AS actor_name
FROM audit_log
LEFT JOIN users ON users.id = audit_log.actor_user_id
WHERE audit_log.by_instance_admin
ORDER BY audit_log.occurred_at DESC
LIMIT sqlc.arg(max_rows);

-- One household's own audit entries, for the members to read. Runs inside the
-- household scope, so the ordinary policy is what bounds it.
-- name: ListHouseholdAuditEntries :many
SELECT sqlc.embed(audit_log), users.display_name AS actor_name
FROM audit_log
LEFT JOIN users ON users.id = audit_log.actor_user_id
WHERE audit_log.household_id = $1
ORDER BY audit_log.occurred_at DESC
LIMIT sqlc.arg(max_rows);
-- name: CreateTaskCategory :one
INSERT INTO task_categories (household_id, name, icon, color, seeded_slug, sort_order)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: ListTaskCategories :many
SELECT * FROM task_categories WHERE household_id = $1 ORDER BY sort_order, name;

-- name: UpdateTaskCategory :one
UPDATE task_categories
SET name = $3, icon = $4, color = $5, sort_order = $6, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: DeleteTaskCategory :execrows
DELETE FROM task_categories WHERE household_id = $1 AND id = $2;

-- Counts what a task category delete will change, so the dialog can say it
-- before the user agrees: tasks become uncategorized, scoped feeds are gone.
-- name: CountTaskCategoryUse :one
SELECT
    (SELECT count(*) FROM tasks t
      WHERE t.household_id = $1 AND t.task_category_id = $2)::bigint AS tasks,
    (SELECT count(*) FROM ics_feeds f
      WHERE f.household_id = $1 AND f.task_category_id = $2 AND f.revoked_at IS NULL)::bigint AS feeds;

-- name: CreateAsset :one
INSERT INTO assets (household_id, asset_type_id, parent_id, name, notes, attributes)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: ListAssets :many
SELECT * FROM assets
WHERE household_id = $1 AND (archived_at IS NULL OR sqlc.arg(include_archived)::boolean)
ORDER BY name;

-- name: GetAsset :one
SELECT * FROM assets WHERE household_id = $1 AND id = $2;

-- name: UpdateAsset :one
UPDATE assets
SET asset_type_id = $3, parent_id = $4, name = $5,
    notes = $6, attributes = $7, archived_at = $8, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: DeleteAsset :execrows
DELETE FROM assets WHERE household_id = $1 AND id = $2;

-- name: CreateMeter :one
INSERT INTO meters (household_id, asset_id, name, unit, cumulative)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListMeters :many
SELECT * FROM meters WHERE household_id = $1 ORDER BY name;

-- name: ListMetersForAsset :many
SELECT * FROM meters WHERE household_id = $1 AND asset_id = $2 ORDER BY name;

-- The meter, locked until the transaction ends. A reading is checked against
-- the one before it and then written, and the tasks watching the meter are
-- reprojected from it, so two readings for one meter must not interleave.
-- name: LockMeter :one
SELECT * FROM meters WHERE household_id = $1 AND id = $2 FOR NO KEY UPDATE;

-- name: UpdateMeter :one
UPDATE meters
SET name = $3, unit = $4, cumulative = $5, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: DeleteMeter :execrows
DELETE FROM meters WHERE household_id = $1 AND id = $2;

-- name: AddMeterReading :one
INSERT INTO meter_readings
    (household_id, meter_id, value, observed_at, source, note, supersedes_id, reset_from)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: SetReadingSupersedes :exec
UPDATE meter_readings SET supersedes_id = $3
WHERE household_id = $1 AND id = $2;

-- Latest by observation time, not entry time. A reading written down last week
-- and typed in today is still last week's reading.
-- name: LatestMeterReading :one
SELECT r.* FROM meter_readings r
WHERE r.household_id = $1 AND r.meter_id = $2
  AND NOT EXISTS (
      SELECT 1 FROM meter_readings c
      WHERE c.supersedes_id = r.id
  )
-- Two readings can share an observed_at: a backdated import, or two entered
-- for the same day. Ordering on that alone leaves "latest" up to the planner,
-- which makes the regression guard and every threshold forecast depend on row
-- order. recorded_at breaks the tie the way a person would, by what was
-- entered last, and the id makes it total.
ORDER BY r.observed_at DESC, r.recorded_at DESC, r.id DESC
LIMIT 1;

-- The reading a meter stood at when a completion was performed, which is the
-- baseline a threshold is measured from.
--
-- Derived rather than read off completions.meter_value: that column holds one
-- number, so a task watching two meters has no recorded baseline for the
-- second. Asking each meter what it read at the time answers for all of them.
-- name: MeterReadingAt :one
SELECT r.* FROM meter_readings r
WHERE r.household_id = $1 AND r.meter_id = $2
  AND r.observed_at <= sqlc.arg(at)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM meter_readings c
      WHERE c.supersedes_id = r.id
  )
ORDER BY r.observed_at DESC, r.recorded_at DESC, r.id DESC
LIMIT 1;

-- name: ListMeterReadings :many
SELECT * FROM meter_readings
WHERE household_id = $1 AND meter_id = $2
  AND observed_at >= sqlc.arg(since)::timestamptz
ORDER BY observed_at DESC
LIMIT sqlc.arg(max_rows);

-- Average advance per day over the window, used to forecast when a threshold
-- will be crossed. Readings that were superseded by a correction are excluded.
-- A reset starts a new series, because the counter went backwards for a reason
-- that is not usage. The series runs from the latest reset in the window, that
-- reading included, because it holds the new counter's first value. Readings
-- are ordered as LatestMeterReading orders them, so a reset that shares an
-- observed_at with the reading before it still comes after that reading.
-- name: MeterUsageRate :one
WITH live AS (
    SELECT r.id, r.value, r.observed_at, r.recorded_at, r.reset_from
    FROM meter_readings r
    WHERE r.household_id = $1 AND r.meter_id = $2
      AND r.observed_at >= sqlc.arg(since)::timestamptz
      AND NOT EXISTS (SELECT 1 FROM meter_readings c WHERE c.supersedes_id = r.id)
), series AS (
    SELECT l.value, l.observed_at, l.recorded_at, l.id
    FROM live l
    WHERE NOT EXISTS (
        SELECT 1 FROM live reset
        WHERE reset.reset_from IS NOT NULL
          AND (reset.observed_at, reset.recorded_at, reset.id) > (l.observed_at, l.recorded_at, l.id)
    )
), first_point AS (
    SELECT value, observed_at FROM series
    ORDER BY observed_at, recorded_at, id
    LIMIT 1
), last_point AS (
    SELECT value, observed_at FROM series
    ORDER BY observed_at DESC, recorded_at DESC, id DESC
    LIMIT 1
)
SELECT
    (SELECT count(*) FROM series)::bigint AS samples,
    COALESCE((SELECT value FROM last_point) - (SELECT value FROM first_point), 0)::numeric AS delta,
    COALESCE(EXTRACT(EPOCH FROM (
        (SELECT observed_at FROM last_point) - (SELECT observed_at FROM first_point)
    )) / 86400.0, 0)::float8 AS days;

-- name: CreateAssetType :one
INSERT INTO asset_types (household_id, name, fields, catalog_slug, catalog_revision)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: InstallAssetTypeCatalogEntry :one
INSERT INTO asset_types (household_id, name, fields, catalog_slug, catalog_revision)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (household_id, catalog_slug) WHERE catalog_slug IS NOT NULL DO NOTHING
RETURNING *;

-- General sorts first because the create form preselects it. Ordering by name
-- alone would bury the default between Building and HVAC.
-- name: ListAssetTypes :many
SELECT * FROM asset_types WHERE household_id = $1
ORDER BY (catalog_slug IS DISTINCT FROM 'general'), name;

-- name: GetAssetType :one
SELECT * FROM asset_types WHERE household_id = $1 AND id = $2;

-- name: GetAssetTypeByCatalogSlug :one
SELECT * FROM asset_types WHERE household_id = $1 AND catalog_slug = $2;

-- name: UpdateAssetType :one
UPDATE asset_types
SET name = $3, fields = $4, updated_at = now()
WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: ApplyAssetTypeCatalogDefinition :one
UPDATE asset_types
SET fields = sqlc.arg(fields),
    catalog_revision = sqlc.arg(target_revision),
    updated_at = now()
WHERE household_id = sqlc.arg(household_id)
  AND id = sqlc.arg(id)
  AND catalog_revision = sqlc.arg(installed_revision)
RETURNING *;

-- name: DeleteAssetType :execrows
DELETE FROM asset_types WHERE household_id = $1 AND id = $2;

-- name: CountAssetsOfType :one
SELECT count(*) FROM assets WHERE household_id = $1 AND asset_type_id = $2;

-- name: ListAssetAttributesOfType :many
SELECT attributes FROM assets
WHERE household_id = $1 AND asset_type_id = $2
ORDER BY id
LIMIT $3;

-- Which of the given keys hold a value on an asset of the type.
-- name: ListAssetAttributeKeysInUse :many
SELECT DISTINCT attr.key::text AS key
FROM assets, jsonb_each(assets.attributes) AS attr
WHERE assets.household_id = $1 AND assets.asset_type_id = $2
  AND attr.key = ANY(sqlc.arg(keys)::text[])
  AND attr.value <> 'null'::jsonb
ORDER BY key;

-- name: CountAssetTypes :one
SELECT count(*) FROM asset_types WHERE household_id = $1;

-- Everything an asset delete will touch, in one round trip, so the
-- confirmation names real numbers and the service can refuse without them.
-- name: AssetDeleteImpact :one
SELECT
    (SELECT count(*) FROM assets a
      WHERE a.household_id = $1 AND a.parent_id = $2)::bigint AS children,
    (SELECT count(*) FROM tasks t
      WHERE t.household_id = $1 AND t.asset_id = $2)::bigint AS tasks,
    (SELECT count(*) FROM meters m
      WHERE m.household_id = $1 AND m.asset_id = $2)::bigint AS meters,
    (SELECT count(*) FROM meter_readings r
      JOIN meters m ON m.id = r.meter_id
      WHERE r.household_id = $1 AND m.asset_id = $2)::bigint AS readings,
    (SELECT count(*) FROM attachments f
      WHERE f.household_id = $1 AND f.asset_id = $2)::bigint AS attachments;

-- Only stored files have a key. A link has nothing on disk to remove.
-- name: ListAssetAttachmentKeys :many
SELECT storage_key::text FROM attachments
WHERE household_id = $1 AND asset_id = $2 AND storage_key IS NOT NULL;

-- name: ListTaskAttachmentKeys :many
SELECT storage_key::text FROM attachments
WHERE household_id = $1 AND task_id = $2 AND storage_key IS NOT NULL;

-- What deleting a whole household destroys. Unlike an asset delete, nothing
-- here survives: every row in every table hanging off the household is
-- cascaded by the foreign keys. The counts exist to be shown to the person
-- typing the name, not to decide anything.
-- name: HouseholdDeleteImpact :one
SELECT
    (SELECT count(*) FROM assets a
      WHERE a.household_id = $1)::bigint AS assets,
    (SELECT count(*) FROM tasks t
      WHERE t.household_id = $1)::bigint AS tasks,
    (SELECT count(*) FROM meter_readings r
      WHERE r.household_id = $1)::bigint AS readings,
    (SELECT count(*) FROM attachments f
      WHERE f.household_id = $1)::bigint AS attachments,
    (SELECT count(*) FROM household_members m
      WHERE m.household_id = $1)::bigint AS members;

-- The files to sweep are the household's whole stored set, which
-- ListHouseholdAttachmentKeys below already returns for the orphan sweep.

-- name: DeleteHousehold :execrows
DELETE FROM households WHERE id = $1;

-- name: CreateAttachment :one
INSERT INTO attachments (
    household_id, asset_id, task_id, filename, content_type,
    byte_size, checksum, storage_key, title, note, uploaded_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: CreateAttachmentLink :one
INSERT INTO attachments (
    household_id, asset_id, task_id, link_url, title, note, uploaded_by
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: UpdateAttachmentDetails :one
UPDATE attachments
SET title = CASE WHEN sqlc.arg(set_title)::boolean THEN sqlc.narg(title) ELSE title END,
    note = CASE WHEN sqlc.arg(set_note)::boolean THEN sqlc.narg(note) ELSE note END,
    link_url = COALESCE(sqlc.narg(link_url), link_url),
    updated_at = now()
WHERE household_id = sqlc.arg(household_id) AND id = sqlc.arg(id)
RETURNING *;

-- name: GetAttachment :one
SELECT * FROM attachments WHERE household_id = $1 AND id = $2;

-- name: ListAssetAttachments :many
SELECT * FROM attachments
WHERE household_id = $1 AND asset_id = $2
ORDER BY created_at;

-- Every stored key in the household, for the orphan sweep. Links are excluded
-- because they have no file to compare against.
-- name: ListHouseholdAttachmentKeys :many
SELECT storage_key::text FROM attachments
WHERE household_id = $1 AND storage_key IS NOT NULL;

-- name: ListHouseholdAttachments :many
SELECT * FROM attachments WHERE household_id = $1 ORDER BY created_at;

-- name: DeleteAttachment :one
DELETE FROM attachments WHERE household_id = $1 AND id = $2
RETURNING *;

-- name: SumAttachmentBytes :one
SELECT coalesce(sum(byte_size), 0)::bigint FROM attachments WHERE household_id = $1;

-- name: ListAllMeterReadings :many
-- Every reading for one meter, for the export. ListMeterReadings takes a
-- window and a row cap, which is right for a chart and wrong for a backup.
SELECT * FROM meter_readings
WHERE household_id = $1 AND meter_id = $2
ORDER BY observed_at;

-- name: SetMemberRole :one
UPDATE household_members
SET role = $3
WHERE household_id = $1 AND user_id = $2
RETURNING *;

-- name: LockHouseholdQuota :exec
-- Serializes the attachment quota check for one household. Transaction-scoped,
-- so it releases on commit or rollback without any unlock path to forget.
SELECT pg_advisory_xact_lock(hashtext('upkeepd.attachment_quota'), hashtext($1::text));
