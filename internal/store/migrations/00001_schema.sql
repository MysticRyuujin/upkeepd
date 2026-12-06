-- +goose Up
-- The Upkeepd schema.
--
-- One baseline rather than a chain of steps, because the project has not been
-- released and no deployment exists whose schema has to be migrated forward.
-- The next real change becomes 00002.
--
-- Read it in the order it is written: enum types, the row-level security
-- context functions, then the tables grouped by what they are for, then every
-- security policy in one place at the end. The policies sit together on
-- purpose: isolation is one argument, and it is not checkable when it is
-- scattered across the table definitions.


-- ---------------------------------------------------------------------------
-- Types
-- ---------------------------------------------------------------------------

CREATE TYPE member_role AS ENUM ('owner', 'admin', 'member');

CREATE TYPE schedule_kind AS ENUM (
    'one_time',        -- happens once, then done
    'unscheduled',     -- backlog item, no due date
    'fixed',           -- RFC 5545 RRULE; a missed one does not move the next
    'after_completion',-- next due is N days after the actual completion
    'meter'            -- threshold on a usage counter, optionally with time
);

CREATE TYPE occurrence_state AS ENUM (
    'planned', 'open', 'snoozed', 'completed', 'skipped', 'cancelled', 'superseded'
);

CREATE TYPE completion_source AS ENUM (
    'web', 'api', 'link', 'caldav', 'google', 'import'
);

CREATE TYPE day_shift AS ENUM ('none', 'next_business_day', 'previous_business_day');

CREATE TYPE job_state AS ENUM ('pending', 'running', 'succeeded', 'failed', 'dead');

-- 'second_factor' is a code emailed to stand in for an authenticator app.
-- It shares this table because it is the same thing: a single-use secret with
-- an expiry, stored as a hash.
CREATE TYPE token_purpose AS ENUM (
    'password_reset', 'email_verify', 'invite', 'second_factor');

CREATE TYPE feed_scope AS ENUM ('household', 'user', 'category');

-- A feed is a bearer capability: the URL is the credential. Anyone holding it
-- can read every task in scope, which is why the visibility level is explicit
-- rather than implied.
CREATE TYPE feed_visibility AS ENUM ('private', 'shared');

CREATE TYPE calendar_provider AS ENUM ('google', 'google_tasks', 'caldav');

-- Which of a provider's two surfaces a chore is written to.
--
-- They are not interchangeable, which is why this is a choice and not a
-- default. A task carries a real tick box, which Calendar has none of, and
-- ticking it is what syncs a completion back without following a link. An
-- event is the only one that can carry a time of day: Google's own apps show
-- a time on a task, but the Tasks API discards the time portion of `due` and
-- refuses to read it back, so a task written through the API is date-only and
-- "07:00" becomes "sometime Tuesday".
--
-- Writing both means every chore appears twice in Google Calendar. That is the
-- right answer for somebody who wants the time blocked and the tick box, and
-- the wrong one for everybody else.
CREATE TYPE calendar_surface AS ENUM ('events', 'tasks', 'both');


-- ---------------------------------------------------------------------------
-- Row-level security context
--
-- Defense in depth behind the composite foreign keys: those stop a row
-- *referencing* another household, the policies at the end of this file stop a
-- query *reading* one when application code forgets a WHERE clause.
--
-- The application must connect as a role that is neither superuser nor the
-- table owner, because both bypass RLS. deploy/postgres/init creates it, and
-- readiness verifies it at startup.
--
-- Five settings, because five different jobs need a different slice and none
-- of them should get a blanket bypass. Each falls closed on a malformed value.
-- ---------------------------------------------------------------------------

-- +goose StatementBegin
CREATE FUNCTION current_household_ids() RETURNS uuid[]
LANGUAGE plpgsql STABLE AS $$
DECLARE
    raw text := current_setting('upkeepd.household_ids', true);
BEGIN
    IF raw IS NULL OR raw = '' THEN
        RETURN ARRAY[]::uuid[];
    END IF;
    RETURN string_to_array(raw, ',')::uuid[];
EXCEPTION WHEN invalid_text_representation THEN
    -- A malformed setting must deny everything, never fall open.
    RETURN ARRAY[]::uuid[];
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION current_household_ids() IS
    'Households the current transaction may touch. Set with SET LOCAL upkeepd.household_ids.';

-- Membership lookup is the query that discovers which households a request may
-- be scoped to, so it necessarily runs before any household scope exists. That
-- needs a second identity for the transaction: the acting user, who may always
-- read their own membership rows.
-- +goose StatementBegin
CREATE FUNCTION current_user_id() RETURNS uuid
LANGUAGE plpgsql STABLE AS $$
DECLARE
    raw text := current_setting('upkeepd.user_id', true);
BEGIN
    IF raw IS NULL OR raw = '' THEN
        RETURN NULL;
    END IF;
    RETURN raw::uuid;
EXCEPTION WHEN invalid_text_representation THEN
    -- A malformed setting must match nothing, never fall open.
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION current_user_id() IS
    'The acting user. Set with SET LOCAL upkeepd.user_id.';

-- A feed URL, a completion link, an OAuth state and a Google webhook all name
-- their household inside a credential, so the row has to be readable before
-- any household scope exists. Rather than dropping isolation on those tables,
-- the lookup declares itself: an accidental unscoped query still sees nothing,
-- because it will not have set the flag.
-- +goose StatementBegin
CREATE FUNCTION current_token_lookup() RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
BEGIN
    RETURN coalesce(current_setting('upkeepd.token_lookup', true), '') = 'on';
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION current_token_lookup() IS
    'True inside a deliberate credential lookup. Set with SET LOCAL upkeepd.token_lookup.';

-- Background work has to enumerate tenants to do anything across them: the
-- reminder tick promotes due occurrences in every household. Maintenance mode
-- admits listing households and nothing else; every mutation still happens
-- inside a real household scope.
-- +goose StatementBegin
CREATE FUNCTION current_maintenance() RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
BEGIN
    RETURN coalesce(current_setting('upkeepd.maintenance', true), '') = 'on';
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION current_maintenance() IS
    'True inside instance-wide background work. Admits listing households only.';

-- The admin account list shows how many households each user belongs to, and
-- it runs instance-wide on behalf of somebody who is usually a member of none
-- of them. What this grants is deliberately narrow: membership rows are a user
-- id, a household id, and a role. It admits no household name and no domain
-- table, so an instance administrator still cannot read a household's chores,
-- assets, or notes.
-- +goose StatementBegin
CREATE FUNCTION current_instance_admin() RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
BEGIN
    RETURN coalesce(current_setting('upkeepd.instance_admin', true), '') = 'on';
END;
$$;
-- +goose StatementEnd

COMMENT ON FUNCTION current_instance_admin() IS
    'Instance-wide account administration. Set with SET LOCAL upkeepd.instance_admin. Admits reading membership rows and nothing else.';


-- ---------------------------------------------------------------------------
-- Identity, households, and membership
-- ---------------------------------------------------------------------------

CREATE TABLE households (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name        text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 200),

    -- Household-level defaults for scheduling and display. The timezone is
    -- the fallback for tasks that do not carry their own: a recurrence rule
    -- is wall-clock, so expanding it always needs a zone.
    timezone    text NOT NULL DEFAULT 'UTC',
    locale      text NOT NULL DEFAULT 'en-US',
    unit_system text NOT NULL DEFAULT 'metric' CHECK (unit_system IN ('metric', 'imperial')),
    week_start  smallint NOT NULL DEFAULT 1 CHECK (week_start BETWEEN 0 AND 6),

    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),

    -- A calendar event for a missed chore stays on the day it was due, in the
    -- past where nobody looks. With this on, an open overdue chore is shown on
    -- today instead, until somebody completes, skips, or snoozes it.
    roll_overdue_events boolean NOT NULL DEFAULT false,

    -- Completion links carry the epoch they were derived at. Raising it
    -- withdraws every link issued before, which is the only way to take back a
    -- URL that has already been copied out of a feed or a calendar.
    link_epoch  integer NOT NULL DEFAULT 0
);

CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Case-insensitive so a login does not depend on how the address was
    -- typed. Stored as entered for display and outbound mail.
    email         text NOT NULL,
    email_norm    text NOT NULL GENERATED ALWAYS AS (lower(btrim(email))) STORED,
    display_name  text NOT NULL CHECK (length(btrim(display_name)) BETWEEN 1 AND 200),

    email_verified_at timestamptz,
    disabled_at       timestamptz,

    -- An instance admin runs the server: the account list, disabling an
    -- account, the instance-wide integrations. Deliberately NOT a way to read
    -- household data. The first account to register becomes one, because a
    -- fresh instance has nobody to grant it.
    is_admin      boolean NOT NULL DEFAULT false,

    -- Whether a code may be emailed to stand in for the authenticator app.
    --
    -- On the account rather than on totp_secrets, so the choice survives
    -- turning two-factor off and on again. Somebody who deliberately refuses
    -- the email fallback should not silently get it back when they move to a
    -- new phone.
    --
    -- Default on, because the alternative to a fallback is being locked out;
    -- anyone who would rather trade that risk for a second factor their
    -- mailbox cannot unlock turns it off, and an administrator can still
    -- reset a genuinely locked-out account.
    email_second_factor boolean NOT NULL DEFAULT true,

    -- Profile picture. The bytes live beside the other uploads on the data
    -- volume; only the metadata is here, so a dump stays a reasonable size.
    -- avatar_updated_at is what a client uses to cache one safely.
    avatar_path         text,
    avatar_content_type text,
    avatar_updated_at   timestamptz,

    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),

    -- An address the account has asked to move to. It becomes email only when
    -- the link mailed to it is followed. Not unique on purpose: an unconfirmed
    -- claim must not block the account that really holds the address.
    pending_email text,
    -- Incremented when every credential on the account is revoked. A sign-in
    -- records the value it verified against, and the session insert matches
    -- nothing when the value has moved.
    credential_epoch integer NOT NULL DEFAULT 0,

    CONSTRAINT users_avatar_complete CHECK (
        (avatar_path IS NULL AND avatar_content_type IS NULL) OR
        (avatar_path IS NOT NULL AND avatar_content_type IS NOT NULL)
    )
);

CREATE UNIQUE INDEX users_email_norm_key ON users (email_norm);

-- Finding the admins is a page load on the admin screen; finding whether any
-- exist is every registration. Both want the same partial index.
CREATE INDEX users_admin_idx ON users (id) WHERE is_admin;

CREATE TABLE credentials (
    user_id       uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    password_hash text NOT NULL,

    -- Set when an administrator or a reset forces the next login to change
    -- the password.
    must_change   boolean NOT NULL DEFAULT false,
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE household_members (
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role         member_role NOT NULL DEFAULT 'member',
    joined_at    timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (household_id, user_id)
);

CREATE INDEX household_members_user_idx ON household_members (user_id);

-- A household must keep at least one owner. Enforced in application logic on
-- removal and role change; this index makes the check cheap.
CREATE INDEX household_members_owner_idx
    ON household_members (household_id)
    WHERE role = 'owner';


-- ---------------------------------------------------------------------------
-- Task categories, assets, and meters
-- ---------------------------------------------------------------------------

-- Every tenant-owned table below carries UNIQUE (household_id, id) so its
-- children can reference it with a composite foreign key. A plain reference by
-- id would let a task in one household point at another household's asset; the
-- composite key makes that unrepresentable.
-- A task category answers "what area of work is this?": Home Maintenance,
-- Auto, Seasonal. It groups tasks in the agenda and scopes a calendar feed.
-- It does not apply to assets, which carry an asset type instead.
CREATE TABLE task_categories (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),
    icon         text,
    color        text CHECK (color IS NULL OR color ~ '^#[0-9a-fA-F]{6}$'),

    -- Seeded categories are editable but flagged, so an upgrade can add new
    -- defaults without disturbing rows a user has renamed.
    seeded_slug  text,
    sort_order   integer NOT NULL DEFAULT 0,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id)
);

CREATE UNIQUE INDEX task_categories_household_name_key
    ON task_categories (household_id, lower(btrim(name)));
CREATE UNIQUE INDEX task_categories_household_seeded_key
    ON task_categories (household_id, seeded_slug) WHERE seeded_slug IS NOT NULL;

-- An asset type answers "what is this?" and names the fields its assets
-- carry: a vehicle has a VIN and a plate, an appliance has a model and a
-- serial. Definitions live here; the values stay in assets.attributes, so
-- adding a field to a type is a row update rather than a migration.
CREATE TABLE asset_types (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),

    -- [{"key":"vin","label":"VIN","type":"text","required":false}, ...]
    -- Ordered, because it is also the field order in the form.
    fields       jsonb NOT NULL DEFAULT '[]'::jsonb,

    -- Catalog types stay editable. The source and revision let a person
    -- compare their installed copy with a later built-in definition.
    catalog_slug     text CHECK (catalog_slug IS NULL OR length(btrim(catalog_slug)) BETWEEN 1 AND 100),
    catalog_revision integer,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT asset_types_catalog_source_check CHECK (
        (catalog_slug IS NULL AND catalog_revision IS NULL)
        OR (catalog_slug IS NOT NULL AND catalog_revision > 0)
    ),
    UNIQUE (household_id, id)
);

-- Case-insensitive, matching task categories: "Vehicle" and "vehicle" are the
-- same type to a person, and two of them in one list is a bug report.
CREATE UNIQUE INDEX asset_types_household_name_key
    ON asset_types (household_id, lower(btrim(name)));
CREATE UNIQUE INDEX asset_types_household_catalog_key
    ON asset_types (household_id, catalog_slug) WHERE catalog_slug IS NOT NULL;

CREATE TABLE assets (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    -- Required: the type defines the asset's fields, and a typeless asset
    -- would need a null branch in every form, list, and validator. A
    -- household always has a General type to fall back to.
    asset_type_id uuid NOT NULL,

    -- A home contains an HVAC system which contains a filter. The composite
    -- foreign key keeps a parent in the same household as its child, which a
    -- plain self-reference alone would not.
    parent_id    uuid,

    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 200),
    notes        text,

    -- Values for the fields the type defines, keyed by field key. Keys the
    -- type no longer defines stay here as former values rather than being
    -- deleted, so removing a field by mistake loses nothing.
    attributes   jsonb NOT NULL DEFAULT '{}'::jsonb,
    archived_at  timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id),

    -- RESTRICT rather than SET NULL: losing the type would strip the meaning
    -- from every value the asset holds. The service refuses the delete with
    -- the asset count so the user can reassign first.
    CONSTRAINT assets_asset_type_fk FOREIGN KEY (household_id, asset_type_id)
        REFERENCES asset_types (household_id, id) ON DELETE RESTRICT,
    CONSTRAINT assets_parent_fk FOREIGN KEY (household_id, parent_id)
        REFERENCES assets (household_id, id) ON DELETE SET NULL (parent_id),
    CONSTRAINT assets_parent_not_self CHECK (parent_id IS DISTINCT FROM id)
);

CREATE INDEX assets_household_idx ON assets (household_id) WHERE archived_at IS NULL;
CREATE INDEX assets_parent_idx ON assets (household_id, parent_id);

-- Deleting a type has to count its assets, and RESTRICT itself checks this.
CREATE INDEX assets_asset_type_idx ON assets (household_id, asset_type_id);

-- The composite key stops a cross-household parent and the check stops a
-- one-node loop, but neither sees a longer cycle. A cycle would make the
-- recursive listing query spin, so it is refused at write time.
-- +goose StatementBegin
CREATE FUNCTION assets_reject_cycle() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    walker uuid := NEW.parent_id;
    hops   integer := 0;
BEGIN
    WHILE walker IS NOT NULL LOOP
        IF walker = NEW.id THEN
            RAISE EXCEPTION 'asset % cannot be its own ancestor', NEW.id
                USING ERRCODE = 'check_violation';
        END IF;
        -- A tree deeper than this is a mistake rather than a hierarchy, and
        -- the bound also guarantees the loop ends if anything else goes wrong.
        hops := hops + 1;
        IF hops > 32 THEN
            RAISE EXCEPTION 'asset hierarchy is deeper than 32 levels'
                USING ERRCODE = 'check_violation';
        END IF;
        SELECT parent_id INTO walker FROM assets WHERE id = walker;
    END LOOP;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER assets_no_cycle
    BEFORE INSERT OR UPDATE OF parent_id ON assets
    FOR EACH ROW WHEN (NEW.parent_id IS NOT NULL)
    EXECUTE FUNCTION assets_reject_cycle();

CREATE TABLE meters (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    asset_id     uuid NOT NULL,
    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),
    unit         text NOT NULL CHECK (length(btrim(unit)) BETWEEN 1 AND 20),

    -- Cumulative meters only ever increase (an odometer). Non-cumulative ones
    -- can move either way (a tire depth gauge). Threshold arithmetic differs.
    cumulative   boolean NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, asset_id)
        REFERENCES assets (household_id, id) ON DELETE CASCADE
);

CREATE TABLE meter_readings (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    meter_id     uuid NOT NULL,
    value        numeric(18, 4) NOT NULL,

    -- observed_at is when the reading was true. recorded_at is when it
    -- reached Upkeepd. A reading entered a week late must not be treated as
    -- current, so threshold evaluation uses observed_at.
    observed_at  timestamptz NOT NULL,
    recorded_at  timestamptz NOT NULL DEFAULT now(),
    source       completion_source NOT NULL DEFAULT 'web',
    note         text,

    -- A correction supersedes an earlier reading instead of overwriting it,
    -- so the history that triggered past occurrences stays auditable.
    supersedes_id uuid REFERENCES meter_readings (id) ON DELETE SET NULL,

    -- Set when the meter was replaced or rolled over at this reading, so the
    -- engine does not read the drop as negative usage.
    reset_from   numeric(18, 4),

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, meter_id)
        REFERENCES meters (household_id, id) ON DELETE CASCADE
);

CREATE INDEX meter_readings_meter_observed_idx
    ON meter_readings (meter_id, observed_at DESC);


-- ---------------------------------------------------------------------------
-- Tasks, schedules, and occurrences
-- ---------------------------------------------------------------------------

CREATE TABLE tasks (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    task_category_id uuid,
    asset_id      uuid,
    assigned_to   uuid REFERENCES users (id) ON DELETE SET NULL,

    title         text NOT NULL CHECK (length(btrim(title)) BETWEEN 1 AND 300),
    notes         text,

    -- Points at the schedule revision currently in force. Deferred because
    -- the task and its first revision are inserted in one transaction and
    -- each references the other.
    current_revision_id uuid,

    -- How long "Snooze" moves this particular chore. Bin day is a day; a
    -- filter is a month. NULL means fall back to the instance default.
    snooze_default_days integer
        CHECK (snooze_default_days IS NULL OR snooze_default_days BETWEEN 1 AND 365),

    archived_at   timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, task_category_id)
        REFERENCES task_categories (household_id, id) ON DELETE SET NULL (task_category_id),
    FOREIGN KEY (household_id, asset_id)
        REFERENCES assets (household_id, id) ON DELETE SET NULL (asset_id)
);

CREATE INDEX tasks_household_idx ON tasks (household_id) WHERE archived_at IS NULL;
CREATE INDEX tasks_asset_idx ON tasks (asset_id) WHERE asset_id IS NOT NULL;

CREATE TABLE schedule_revisions (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    task_id       uuid NOT NULL,
    revision      integer NOT NULL CHECK (revision > 0),
    kind          schedule_kind NOT NULL,

    -- A recurrence rule is wall-clock, not an instant, so expansion needs the
    -- zone. tzdb_version records which rules produced the stored occurrences.
    -- It is written on every revision and not yet read back: detecting a tzdb
    -- change means comparing it, and nothing does. See the known issues.
    timezone      text NOT NULL,
    tzdb_version  text NOT NULL,
    all_day       boolean NOT NULL DEFAULT false,
    local_time    time,

    -- kind = 'fixed'
    rrule         text,
    -- kind = 'one_time'
    due_on        date,
    -- kind = 'after_completion'
    interval_days integer CHECK (interval_days IS NULL OR interval_days > 0),

    -- A due window rather than an instant: "sometime in October".
    window_days   integer NOT NULL DEFAULT 0 CHECK (window_days >= 0),
    shift         day_shift NOT NULL DEFAULT 'none',

    -- Seasonal range, inclusive, as month-day pairs. A range that wraps the
    -- new year is allowed and read as start..December then January..end.
    season_start  text CHECK (season_start IS NULL OR season_start ~ '^\d{2}-\d{2}$'),
    season_end    text CHECK (season_end IS NULL OR season_end ~ '^\d{2}-\d{2}$'),

    created_at    timestamptz NOT NULL DEFAULT now(),
    superseded_at timestamptz,

    UNIQUE (household_id, id),
    UNIQUE (task_id, revision),
    FOREIGN KEY (household_id, task_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE,

    CONSTRAINT schedule_revision_shape CHECK (
        CASE kind
            WHEN 'fixed'            THEN rrule IS NOT NULL
            WHEN 'one_time'         THEN due_on IS NOT NULL
            WHEN 'after_completion' THEN interval_days IS NOT NULL
            ELSE true
        END
    ),
    CONSTRAINT schedule_revision_season CHECK (
        (season_start IS NULL) = (season_end IS NULL)
    ),
    CONSTRAINT schedule_revision_time CHECK (all_day OR local_time IS NOT NULL)
);

ALTER TABLE tasks ADD CONSTRAINT tasks_current_revision_fkey
    FOREIGN KEY (household_id, current_revision_id)
    REFERENCES schedule_revisions (household_id, id)
    DEFERRABLE INITIALLY DEFERRED;

-- A meter schedule can carry several conditions. "5000 km or 180 days,
-- whichever comes first" is two rows plus interval_days on the revision.
CREATE TABLE meter_conditions (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id         uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    schedule_revision_id uuid NOT NULL,
    meter_id             uuid NOT NULL,
    threshold            numeric(18, 4) NOT NULL CHECK (threshold > 0),

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, schedule_revision_id)
        REFERENCES schedule_revisions (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, meter_id)
        REFERENCES meters (household_id, id) ON DELETE CASCADE
);

CREATE TABLE task_dependencies (
    household_id     uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    task_id          uuid NOT NULL,
    depends_on_id    uuid NOT NULL,

    PRIMARY KEY (task_id, depends_on_id),
    CHECK (task_id <> depends_on_id),
    FOREIGN KEY (household_id, task_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, depends_on_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE
);

CREATE TABLE task_occurrences (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id         uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    task_id              uuid NOT NULL,
    schedule_revision_id uuid NOT NULL,

    -- The resolved instant, plus the local time and zone that produced it, so
    -- a later tzdb change can be reconciled rather than silently shifting.
    due_at        timestamptz NOT NULL,
    due_local     timestamp NOT NULL,
    due_timezone  text NOT NULL,
    all_day       boolean NOT NULL DEFAULT false,
    window_end_at timestamptz,

    state           occurrence_state NOT NULL DEFAULT 'planned',
    snoozed_until   timestamptz,
    terminal_reason text,

    -- Set on meter occurrences so the engine knows which threshold cycle this
    -- row represents and does not re-trigger for the same cycle.
    meter_cycle_at  numeric(18, 4),

    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, task_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, schedule_revision_id)
        REFERENCES schedule_revisions (household_id, id) ON DELETE CASCADE,

    CONSTRAINT occurrence_snooze CHECK ((state = 'snoozed') = (snoozed_until IS NOT NULL))
);

-- Materialization is idempotent: re-running the projector for a revision
-- cannot create a second row for the same due instant.
--
-- Uniqueness holds only among occurrences that are still live. Covering
-- resolved rows too would make completing a task early silently do nothing:
-- finishing a 180 day task on the day it was created anchors the next
-- occurrence at the same instant as the one just completed, the insert would
-- collide with the completed row, and no new occurrence would appear. A
-- resolved row is history and must not block the next projection.
CREATE UNIQUE INDEX task_occurrences_live_slot_key
    ON task_occurrences (schedule_revision_id, due_at)
    WHERE state IN ('planned', 'open', 'snoozed');

-- The agenda query: everything still actionable in a household, by due date.
CREATE INDEX task_occurrences_agenda_idx
    ON task_occurrences (household_id, due_at)
    WHERE state IN ('planned', 'open', 'snoozed');

CREATE INDEX task_occurrences_task_idx ON task_occurrences (task_id, due_at DESC);

CREATE TABLE completions (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    occurrence_id uuid NOT NULL,
    task_id       uuid NOT NULL,

    -- performed_at is when the work happened and anchors the next due date
    -- for 'after_completion'. recorded_at is when Upkeepd was told.
    performed_at  timestamptz NOT NULL,
    recorded_at   timestamptz NOT NULL DEFAULT now(),

    actor_user_id uuid REFERENCES users (id) ON DELETE SET NULL,
    source        completion_source NOT NULL,
    note          text,

    -- Meter value at completion, so the next threshold cycle starts from what
    -- was actually on the odometer rather than from an estimate.
    meter_value   numeric(18, 4),

    UNIQUE (household_id, id),
    -- One completion per occurrence makes replaying a completion link
    -- idempotent at the database level, not only in application code.
    UNIQUE (occurrence_id),
    FOREIGN KEY (household_id, occurrence_id)
        REFERENCES task_occurrences (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, task_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE
);

CREATE INDEX completions_task_performed_idx ON completions (task_id, performed_at DESC);

-- Photos, manuals, receipts. The bytes live on disk under the data directory;
-- only the metadata is in the database, so a dump stays a reasonable size.
-- storage_key is the path relative to the attachment root.
CREATE TABLE attachments (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    -- Exactly one owner. A file hangs off an asset or a task, never both and
    -- never neither, which keeps orphan cleanup a single rule.
    asset_id     uuid,
    task_id      uuid,

    -- A stored file, or a link to one somewhere else: a shared Drive folder,
    -- a manufacturer's manual, a scan in another system. A link carries no
    -- bytes, so it costs no quota and leaves nothing to sweep when it goes.
    filename     text CHECK (filename IS NULL OR length(btrim(filename)) BETWEEN 1 AND 255),
    content_type text,
    byte_size    bigint CHECK (byte_size IS NULL OR byte_size > 0),

    -- Hex sha256 of the bytes, for integrity checks and duplicate detection.
    checksum     text,
    storage_key  text UNIQUE,
    link_url     text CHECK (link_url IS NULL OR link_url ~ '^https?://'),

    -- What to call it in a list. Null means fall back to the filename, which
    -- is what a phone camera named it and tells nobody anything.
    title        text CHECK (title IS NULL OR length(btrim(title)) BETWEEN 1 AND 200),
    note         text CHECK (note IS NULL OR length(note) <= 2000),

    uploaded_by  uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT attachment_one_owner CHECK (
        (asset_id IS NOT NULL AND task_id IS NULL) OR
        (asset_id IS NULL AND task_id IS NOT NULL)
    ),

    -- Exactly one of the two, the same way the owner is exactly one. A file
    -- needs every column the download path reads; a link needs none of them.
    CONSTRAINT attachment_file_or_link CHECK (
        (storage_key IS NOT NULL AND filename IS NOT NULL AND content_type IS NOT NULL
         AND byte_size IS NOT NULL AND checksum IS NOT NULL AND link_url IS NULL)
        OR
        (storage_key IS NULL AND filename IS NULL AND content_type IS NULL
         AND byte_size IS NULL AND checksum IS NULL AND link_url IS NOT NULL)
    ),
    FOREIGN KEY (household_id, asset_id)
        REFERENCES assets (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, task_id)
        REFERENCES tasks (household_id, id) ON DELETE CASCADE
);

CREATE INDEX attachments_asset_idx ON attachments (household_id, asset_id);
CREATE INDEX attachments_task_idx ON attachments (household_id, task_id);


-- ---------------------------------------------------------------------------
-- Job queue, outbox, and audit log
--
-- jobs and outbox_operations are infrastructure rather than tenant data: a
-- kind, a payload, and bookkeeping. They carry no row-level security because
-- the worker claims jobs without a household scope, not knowing which tenant a
-- job belongs to until it has read one. Every handler re-enters a household
-- scope before touching anything tenant-owned, so isolation is enforced where
-- the data actually lives.
-- ---------------------------------------------------------------------------

CREATE TABLE jobs (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind          text NOT NULL,

    -- Nullable: some work is instance-wide (renewing watch channels, pruning
    -- tombstones) and belongs to no single household. Here for observability
    -- and cleanup rather than for isolation.
    household_id  uuid REFERENCES households (id) ON DELETE CASCADE,

    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    payload_version integer NOT NULL DEFAULT 1,

    -- Collapses duplicate enqueues of the same logical work. Partial unique
    -- so a finished job does not block re-enqueueing later.
    dedupe_key    text,

    state         job_state NOT NULL DEFAULT 'pending',
    priority      smallint NOT NULL DEFAULT 100,
    run_at        timestamptz NOT NULL DEFAULT now(),

    attempts      integer NOT NULL DEFAULT 0,
    max_attempts  integer NOT NULL DEFAULT 20,

    -- A lease, not a lock. A worker that dies leaves the lease to expire, and
    -- the row returns to the queue rather than being stranded in 'running'.
    lease_expires_at timestamptz,
    -- Monotonic per claim. A worker whose lease expired mid-flight carries a
    -- stale token, so its late write can be rejected instead of clobbering
    -- the worker that took over.
    fencing_token bigint NOT NULL DEFAULT 0,

    last_error    text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX jobs_dedupe_key_idx
    ON jobs (dedupe_key)
    WHERE dedupe_key IS NOT NULL AND state IN ('pending', 'running');

-- The claim query: ready work, best priority first. Partial so the index
-- stays small as completed jobs accumulate.
CREATE INDEX jobs_claim_idx
    ON jobs (priority, run_at)
    WHERE state = 'pending';

-- Reaping expired leases.
CREATE INDEX jobs_lease_idx
    ON jobs (lease_expires_at)
    WHERE state = 'running';

-- Outbound provider writes. The row commits in the same transaction as the
-- local change it describes, so a crash between "task saved" and "calendar
-- told" leaves work to retry rather than a silent divergence.
CREATE TABLE outbox_operations (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    aggregate      text NOT NULL,
    aggregate_id   uuid NOT NULL,
    operation      text NOT NULL CHECK (operation IN ('create', 'update', 'delete')),

    -- Stable across every retry, and reused as the provider-side identifier
    -- where the API accepts a client-supplied ID. This is what stops a lost
    -- response from creating a duplicate calendar event on the next attempt.
    operation_id  uuid NOT NULL DEFAULT gen_random_uuid(),

    -- Skips a provider write when nothing a provider can see has changed.
    payload_hash  bytea NOT NULL,

    state         job_state NOT NULL DEFAULT 'pending',
    attempts      integer NOT NULL DEFAULT 0,
    last_error    text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),

    UNIQUE (operation_id)
);

CREATE INDEX outbox_pending_idx
    ON outbox_operations (household_id, created_at)
    WHERE state IN ('pending', 'failed');

CREATE INDEX outbox_aggregate_idx ON outbox_operations (aggregate, aggregate_id);

CREATE TABLE audit_log (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    household_id  uuid REFERENCES households (id) ON DELETE CASCADE,
    actor_user_id uuid REFERENCES users (id) ON DELETE SET NULL,

    action        text NOT NULL,
    subject       text NOT NULL,
    subject_id    uuid,

    -- Whether an instance administrator did this rather than a member. It is a
    -- column rather than a prefix on action, because the administration screen
    -- reads these rows across every household and a policy has to key on
    -- something a household-scoped writer cannot set. Only the admin service
    -- writes true.
    by_instance_admin boolean NOT NULL DEFAULT false,

    -- Never store a token, a password, or a provider secret here. The
    -- completion-link path writes only the occurrence it acted on.
    detail        jsonb NOT NULL DEFAULT '{}'::jsonb,
    occurred_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX audit_log_household_idx ON audit_log (household_id, occurred_at DESC);

CREATE INDEX audit_log_admin_idx
    ON audit_log (occurred_at DESC)
    WHERE by_instance_admin;


-- ---------------------------------------------------------------------------
-- Sessions, second factors, and tokens
--
-- These key on user_id, not household_id, because a user belongs to any number
-- of households and the login path runs before any household context exists.
-- Authorization for them lives in the application layer.
-- ---------------------------------------------------------------------------

CREATE TABLE sessions (
    -- The cookie carries a random secret; only its hash is stored, so a
    -- database leak cannot be replayed as a live login.
    token_hash    bytea PRIMARY KEY,
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,

    created_at    timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    revoked_at    timestamptz,

    -- Shown on the "your sessions" screen so a user can recognize a device.
    user_agent    text,
    ip            inet,

    -- A session is only half-authenticated between password and second
    -- factor. Until this is set it may not reach anything but the endpoints
    -- that clear it.
    mfa_satisfied boolean NOT NULL DEFAULT false
);

CREATE INDEX sessions_user_idx ON sessions (user_id) WHERE revoked_at IS NULL;
CREATE INDEX sessions_expiry_idx ON sessions (expires_at);

CREATE TABLE totp_secrets (
    user_id      uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    -- Encrypted with a key derived from the instance secret, never plaintext.
    secret       bytea NOT NULL,
    confirmed_at timestamptz,

    -- Rejects a replayed code inside its validity window, which is the
    -- difference between TOTP and a static password over a tapped connection.
    last_used_step bigint,
    created_at   timestamptz NOT NULL DEFAULT now(),

    -- A six-digit code has a million values, so wrong ones are counted.
    failed_attempts integer NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
    last_failed_at  timestamptz
);

CREATE TABLE recovery_codes (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash  bytea NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX recovery_codes_user_idx ON recovery_codes (user_id) WHERE used_at IS NULL;

CREATE TABLE api_tokens (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),

    -- Tokens are shown once at creation. The prefix is kept in clear so the
    -- UI can identify a token in a list without being able to authenticate.
    prefix       text NOT NULL,
    token_hash   bytea NOT NULL,

    scopes       text[] NOT NULL DEFAULT '{}',
    expires_at   timestamptz,
    last_used_at timestamptz,
    revoked_at   timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX api_tokens_prefix_key ON api_tokens (prefix);
CREATE INDEX api_tokens_user_idx ON api_tokens (user_id) WHERE revoked_at IS NULL;

-- Single-use, expiring tokens for flows that arrive by email.
CREATE TABLE auth_tokens (
    token_hash   bytea PRIMARY KEY,
    purpose      token_purpose NOT NULL,
    user_id      uuid REFERENCES users (id) ON DELETE CASCADE,
    attempts     smallint NOT NULL DEFAULT 0 CHECK (attempts >= 0),

    -- Invites name a household and a role, and may precede the user existing.
    --
    -- email does double duty: on an invite it says who was invited, and on a
    -- verification or reset it records the mailbox the link was sent to, so
    -- consuming it can refuse a link that reaches an account which has since
    -- moved to a different address.
    household_id uuid REFERENCES households (id) ON DELETE CASCADE,
    email        text,
    role         member_role,

    expires_at   timestamptz NOT NULL,
    consumed_at  timestamptz,
    created_by   uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT auth_token_subject CHECK (
        CASE purpose
            WHEN 'invite' THEN household_id IS NOT NULL AND email IS NOT NULL
            ELSE user_id IS NOT NULL
        END
    )
);

CREATE INDEX auth_tokens_expiry_idx ON auth_tokens (expires_at) WHERE consumed_at IS NULL;
CREATE INDEX auth_tokens_household_idx ON auth_tokens (household_id) WHERE purpose = 'invite';

-- An instance administrator's temporary entry into one household.
--
-- Administration lists households and manages their membership without ever
-- reading a task. Seeing the contents is a separate, deliberate act, and this
-- row is that act: it expires, it carries the reason that was typed, and the
-- audit entry written beside it is visible to the household's own members.
--
-- Here rather than in the tenancy section, and with no policy, for the same
-- reason auth_tokens has none: it names a household but belongs to the
-- instance, and it is read before any household scope exists.
CREATE TABLE admin_household_grants (
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    reason       text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 500),
    granted_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,

    PRIMARY KEY (user_id, household_id)
);

CREATE INDEX admin_household_grants_expiry_idx ON admin_household_grants (expires_at);

-- Login attempt records, for throttling. Keyed by both the account and the
-- source address: locking on the account alone lets anyone lock out a user
-- they can name, and on the address alone lets a botnet spread its guesses.
CREATE TABLE login_attempts (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    email_norm  text NOT NULL,
    ip          inet,
    succeeded   boolean NOT NULL,
    attempted_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX login_attempts_email_idx ON login_attempts (email_norm, attempted_at DESC);
CREATE INDEX login_attempts_ip_idx ON login_attempts (ip, attempted_at DESC);


-- ---------------------------------------------------------------------------
-- Passkeys and single sign-on
-- ---------------------------------------------------------------------------

CREATE TABLE webauthn_credentials (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,

    -- The authenticator's own identifier for this credential.
    credential_id bytea NOT NULL,
    public_key    bytea NOT NULL,

    -- Only ever increases. An assertion carrying a count that is not greater
    -- than the stored one means the credential was replayed or cloned, which
    -- is the one thing this counter exists to detect. Authenticators that keep
    -- no counter report zero every time, so a count that stays at zero says
    -- nothing either way.
    sign_count    bigint NOT NULL DEFAULT 0,

    name          text NOT NULL DEFAULT 'Passkey',
    transports    text[] NOT NULL DEFAULT '{}',

    -- The authenticator model. A synced passkey provider and a hardware key
    -- are the same protocol and a very different thing to lose, and this is
    -- what tells them apart.
    aaguid           bytea NOT NULL DEFAULT '\x',
    attestation_type text NOT NULL DEFAULT 'none',

    -- Backup eligibility is the honest answer to "if I lose this device, am I
    -- locked out?". An eligible credential is synced to a provider and
    -- survives the device; an ineligible one lives and dies on the hardware.
    -- It is fixed for the life of a credential, and an assertion whose flag
    -- disagrees with the stored value is refused.
    backup_eligible boolean NOT NULL DEFAULT false,
    backup_state    boolean NOT NULL DEFAULT false,

    -- Whether the credential can be found without being named first, which is
    -- what makes signing in with no username possible. A security key
    -- registered as a second factor usually cannot.
    discoverable  boolean NOT NULL DEFAULT false,

    created_at    timestamptz NOT NULL DEFAULT now(),
    last_used_at  timestamptz,

    UNIQUE (credential_id)
);

CREATE INDEX webauthn_credentials_user_idx ON webauthn_credentials (user_id);

CREATE TABLE oidc_identities (
    id       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id  uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,

    -- The pair that identifies a person at a provider. The subject is stable
    -- where an email address is not, so it is what the link is keyed on: a
    -- user who changes their address keeps their account.
    issuer   text NOT NULL,
    subject  text NOT NULL,
    email    text,

    created_at    timestamptz NOT NULL DEFAULT now(),
    last_login_at timestamptz NOT NULL DEFAULT now(),

    UNIQUE (issuer, subject)
);

CREATE INDEX oidc_identities_user_idx ON oidc_identities (user_id);

-- Short-lived state for a WebAuthn ceremony or an SSO sign-in. Both need a
-- challenge remembered between two requests, and neither may be replayed.
-- kind keeps them apart, so a challenge issued for one ceremony cannot be
-- spent on another.
CREATE TABLE auth_challenges (
    challenge_hash bytea PRIMARY KEY,
    kind      text NOT NULL,
    user_id   uuid REFERENCES users (id) ON DELETE CASCADE,
    -- Holds the PKCE verifier and nonce for an SSO flow, and the ceremony
    -- session for a WebAuthn one.
    payload   jsonb NOT NULL DEFAULT '{}'::jsonb,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- Hash of a cookie set when an SSO sign-in starts, so the callback
    -- completes only in the browser that started it.
    browser_hash bytea
);

CREATE INDEX auth_challenges_expiry_idx ON auth_challenges (expires_at);


-- ---------------------------------------------------------------------------
-- Published feeds, completion links, and notifications
-- ---------------------------------------------------------------------------

CREATE TABLE ics_feeds (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    -- Only the hash is stored. The URL is shown once when the feed is created,
    -- because it is pasted into a third-party calendar and lives there
    -- outside anyone's control.
    token_hash   bytea NOT NULL,
    -- A short clear prefix so the settings screen can list a feed without
    -- being able to reconstruct its URL.
    lookup       text NOT NULL,

    name         text NOT NULL CHECK (length(btrim(name)) BETWEEN 1 AND 100),
    scope        feed_scope NOT NULL DEFAULT 'household',
    visibility   feed_visibility NOT NULL DEFAULT 'private',

    -- Set when scope narrows the feed.
    user_id      uuid REFERENCES users (id) ON DELETE CASCADE,
    task_category_id uuid,

    -- Whether events carry a completion link.
    --
    -- Private feeds default to true: the feed URL already exposes every task
    -- in it, so granting completion to that same audience is a small step, and
    -- it is what makes completing from a calendar work at all.
    --
    -- Shared feeds are forced to false by a constraint below. A feed of
    -- completion links handed to other people is a feed of write access, and
    -- no signature fixes that.
    action_links boolean NOT NULL DEFAULT true,

    created_by   uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_read_at timestamptz,
    revoked_at   timestamptz,

    UNIQUE (household_id, id),
    FOREIGN KEY (household_id, task_category_id)
        REFERENCES task_categories (household_id, id) ON DELETE CASCADE,

    CONSTRAINT feed_scope_shape CHECK (
        CASE scope
            WHEN 'user'     THEN user_id IS NOT NULL
            WHEN 'category' THEN task_category_id IS NOT NULL
            ELSE true
        END
    ),
    -- The rule with no override.
    CONSTRAINT shared_feeds_carry_no_action_links CHECK (
        visibility = 'private' OR action_links = false
    )
);

CREATE UNIQUE INDEX ics_feeds_lookup_key ON ics_feeds (lookup);
CREATE INDEX ics_feeds_household_idx ON ics_feeds (household_id) WHERE revoked_at IS NULL;

CREATE TABLE completion_tokens (
    -- The URL carries a secret; only its hash is stored, so a database leak
    -- yields no usable capability.
    token_hash    bytea PRIMARY KEY,
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    -- Bound to an immutable occurrence, never to a task plus a date. A stale
    -- copy of a calendar event must not resolve onto a replacement task.
    occurrence_id uuid NOT NULL,
    -- Recorded so a token issued before a schedule edit can be recognised as
    -- belonging to a revision that no longer applies.
    schedule_revision_id uuid NOT NULL,

    issued_at   timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    used_at     timestamptz,
    -- The household's link_epoch when the link was issued. The link acts only
    -- while the household is still at that epoch.
    link_epoch  integer NOT NULL DEFAULT 0,

    UNIQUE (household_id, token_hash),
    FOREIGN KEY (household_id, occurrence_id)
        REFERENCES task_occurrences (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, schedule_revision_id)
        REFERENCES schedule_revisions (household_id, id) ON DELETE CASCADE
);

CREATE INDEX completion_tokens_occurrence_idx ON completion_tokens (occurrence_id);
CREATE INDEX completion_tokens_expiry_idx ON completion_tokens (expires_at) WHERE revoked_at IS NULL;

-- Kept after an occurrence is gone so a token still circulating in somebody's
-- calendar resolves to a clear "no longer valid" page. Without this the link
-- 404s, which reads as a broken app rather than an expired action.
CREATE TABLE occurrence_tombstones (
    occurrence_id uuid PRIMARY KEY,
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    task_title    text NOT NULL,
    reason        text NOT NULL,
    retired_at    timestamptz NOT NULL DEFAULT now(),
    -- Bounded retention: a calendar event more than a year stale is not worth
    -- carrying a row for.
    expires_at    timestamptz NOT NULL DEFAULT now() + interval '400 days'
);

CREATE INDEX occurrence_tombstones_expiry_idx ON occurrence_tombstones (expires_at);

-- Per-user delivery settings. Reminders are the timely channel, because a
-- subscribed calendar feed can lag by many hours.
CREATE TABLE notification_settings (
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    household_id  uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,

    email_enabled boolean NOT NULL DEFAULT true,
    push_enabled  boolean NOT NULL DEFAULT true,

    -- Extra channels, each a URL plus optional credential, encrypted at rest.
    ntfy_topic    text,
    gotify_url    text,
    webhook_url   text,
    channel_secrets bytea,

    -- Whether a destination on a private network is permitted. Home lab users
    -- run ntfy and Gotify on their own LAN, so the SSRF guard has to be
    -- relaxable per household rather than globally.
    allow_private boolean NOT NULL DEFAULT false,

    -- Minutes before the due time to send the first reminder.
    lead_minutes  integer NOT NULL DEFAULT 0 CHECK (lead_minutes >= 0),
    -- Local hour to send all-day reminders, so a task due "today" does not
    -- wake anyone at midnight.
    digest_hour   smallint NOT NULL DEFAULT 8 CHECK (digest_hour BETWEEN 0 AND 23),

    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, household_id)
);

CREATE TABLE push_subscriptions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    endpoint   text NOT NULL,
    p256dh     text NOT NULL,
    auth       text NOT NULL,
    user_agent text,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- Set when the push service reports the subscription gone, so a dead
    -- endpoint is not retried forever.
    expired_at timestamptz,

    UNIQUE (endpoint)
);

CREATE INDEX push_subscriptions_user_idx ON push_subscriptions (user_id) WHERE expired_at IS NULL;

-- Records what has already been sent, so a worker that runs twice does not
-- send the same reminder twice.
CREATE TABLE reminder_log (
    occurrence_id uuid NOT NULL,
    user_id       uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind          text NOT NULL,

    -- When the claim was taken. The row is written before the send, because
    -- the insert is what stops two workers reminding the same person twice.
    sent_at       timestamptz NOT NULL DEFAULT now(),

    -- When the send actually finished. A claim that never gets one is a
    -- worker that died holding it, and without this the row would stand for
    -- ever and that reminder would never be delivered by anyone.
    confirmed_at  timestamptz,

    PRIMARY KEY (occurrence_id, user_id, kind)
);

CREATE INDEX reminder_log_sent_idx ON reminder_log (sent_at);


-- ---------------------------------------------------------------------------
-- Connected calendar providers
-- ---------------------------------------------------------------------------

-- Google OAuth credentials belong to the instance, not to a user: an open
-- source app cannot ship a client secret, so each deployment registers its own
-- Google Cloud project. Stored once and shared by every account that connects.
CREATE TABLE provider_credentials (
    provider      calendar_provider PRIMARY KEY,
    client_id     text NOT NULL,
    -- Encrypted with a key derived from the instance secret.
    client_secret bytea NOT NULL,
    configured_by uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE calendar_accounts (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    -- Set null, not cascaded: the row and its credentials outlive a deleted
    -- user, revoked, until the cleanup job has taken that user's events back
    -- out of the provider.
    user_id      uuid REFERENCES users (id) ON DELETE SET NULL,
    provider     calendar_provider NOT NULL,

    -- The provider's own identifier for the account, so reconnecting the same
    -- Google account updates rather than duplicates.
    external_id  text NOT NULL,
    display_name text NOT NULL,

    -- Encrypted at rest, bound to this row's id as associated data, so a
    -- ciphertext lifted from one account cannot be pasted into another.
    refresh_token bytea,
    access_token  bytea,
    token_expires_at timestamptz,
    scopes        text[] NOT NULL DEFAULT '{}',

    -- Which calendar Upkeepd writes into. Its own calendar by default, so
    -- chores never mix into somebody's work calendar.
    target_calendar_id text,

    -- Which surfaces this account writes to. Google only: CalDAV decides from
    -- what the server advertises, because a server that cannot hold a VTODO
    -- gives the user nothing to choose between.
    --
    -- Narrowing this retires what was written to the surface being dropped, so
    -- turning tasks off removes the tasks rather than abandoning them in
    -- somebody's list for ever.
    surfaces calendar_surface NOT NULL,

    -- Whether this account's server may sit on a private network. A home lab
    -- runs Nextcloud or Radicale on its own LAN, so it has to be possible, and
    -- it is the user's explicit choice at connect time. Stored because every
    -- later sync dials the same address: without it the guard would apply once
    -- and then be dropped, and a public hostname that later resolves inside
    -- the network would be handed the stored password.
    allow_private boolean NOT NULL DEFAULT false,

    -- Set when the provider stops accepting the credential, so the UI can ask
    -- for a reconnect instead of failing silently every sync.
    disconnected_at timestamptz,
    last_error      text,

    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    -- Set when the member who connected the account leaves the household.
    -- Sync writes nothing more to it; a cleanup job removes what was written
    -- and then the row itself.
    revoked_at   timestamptz,
    -- The origin of a CalDAV calendar home that is not on the server the user
    -- typed. It is the only other origin the account's password may be sent
    -- to.
    home_origin  text,

    UNIQUE (household_id, id),
    UNIQUE (household_id, provider, external_id)
);

CREATE INDEX calendar_accounts_household_idx ON calendar_accounts (household_id)
    WHERE disconnected_at IS NULL;

-- One row per occurrence per provider. This is the mapping two-way sync turns
-- on: without it, reconciliation cannot tell an event Upkeepd owns from one a
-- user created by hand.
CREATE TABLE external_events (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    account_id   uuid NOT NULL,
    occurrence_id uuid,

    -- Generated by Upkeepd before the first insert and reused on every retry.
    -- Google accepts a client-supplied event id, which is what stops a lost
    -- response from creating a duplicate event on the next attempt.
    external_id  text NOT NULL,
    calendar_id  text NOT NULL,
    ical_uid     text,
    recurrence_id text,

    -- Remote version, for conditional updates. Writing without it overwrites
    -- whatever the user changed on their side since the last read.
    etag          text,
    remote_updated_at timestamptz,

    -- Hash of the managed fields last pushed. Skips a provider write when
    -- nothing a provider can see has changed.
    payload_hash  bytea,
    -- The occurrence revision this reflects, so a stale write is detectable.
    local_revision bigint NOT NULL DEFAULT 0,

    -- Set when the user deleted the event on their side. Deletion is not
    -- completion, so this is recorded and acted on by policy rather than
    -- silently marking a chore done.
    remote_deleted_at timestamptz,
    -- Kept after a local delete until the provider confirms removal. Dropping
    -- the mapping immediately lets the next reconciliation recreate an orphan.
    tombstoned_at timestamptz,

    -- Set when the chore was completed and this entry is being kept rather
    -- than removed. A completed chore stays in the provider as the record
    -- that it was done: Google Tasks has a real completed state, and an event
    -- is what says when the work actually happened. Only the most recent
    -- completion per task is kept, so the provider does not accumulate a year
    -- of ticked chores; the older ones are tombstoned like any other removal.
    completed_at timestamptz,
    -- Separate, because marking it done in the provider is a write that can
    -- fail and has to be retried without re-marking what already succeeded.
    completion_pushed_at timestamptz,

    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    UNIQUE (household_id, id),
    UNIQUE (account_id, external_id),
    FOREIGN KEY (household_id, account_id)
        REFERENCES calendar_accounts (household_id, id) ON DELETE CASCADE,
    FOREIGN KEY (household_id, occurrence_id)
        REFERENCES task_occurrences (household_id, id) ON DELETE SET NULL (occurrence_id)
);

CREATE INDEX external_events_occurrence_idx ON external_events (occurrence_id);
CREATE INDEX external_events_pending_idx ON external_events (account_id)
    WHERE tombstoned_at IS NOT NULL;
CREATE INDEX external_events_completion_idx ON external_events (account_id)
    WHERE completed_at IS NOT NULL AND completion_pushed_at IS NULL;

-- Incremental sync position. Kept per calendar because a sync token is only
-- valid for the exact query that produced it.
CREATE TABLE sync_cursors (
    account_id   uuid NOT NULL,
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    calendar_id  text NOT NULL,

    sync_token   text,
    page_token   text,
    -- Bumped whenever a full resync starts, so a late page from an abandoned
    -- run is recognised and discarded.
    generation   bigint NOT NULL DEFAULT 1,

    last_synced_at timestamptz,
    last_error     text,

    PRIMARY KEY (account_id, calendar_id),
    FOREIGN KEY (household_id, account_id)
        REFERENCES calendar_accounts (household_id, id) ON DELETE CASCADE
);

-- Push channels. Google's default TTL is seven days, not thirty, and the
-- expiration it returns is authoritative, so it is stored rather than assumed.
CREATE TABLE watch_channels (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    account_id   uuid NOT NULL,
    calendar_id  text NOT NULL,

    channel_id   text NOT NULL,
    resource_id  text NOT NULL,
    -- Compared against the header Google sends, so a forged notification for
    -- somebody else's channel is rejected.
    verification_token bytea NOT NULL,

    expires_at   timestamptz NOT NULL,
    -- Set when renewal fails. Push becomes degraded and polling carries the
    -- load, rather than the integration silently going quiet.
    degraded_at  timestamptz,

    created_at   timestamptz NOT NULL DEFAULT now(),

    UNIQUE (channel_id),
    FOREIGN KEY (household_id, account_id)
        REFERENCES calendar_accounts (household_id, id) ON DELETE CASCADE
);

CREATE INDEX watch_channels_expiry_idx ON watch_channels (expires_at) WHERE degraded_at IS NULL;

-- Short-lived OAuth flow state. Holds the PKCE verifier and the nonce, so a
-- callback that did not originate here is rejected.
CREATE TABLE oauth_states (
    state_hash   bytea PRIMARY KEY,
    household_id uuid NOT NULL REFERENCES households (id) ON DELETE CASCADE,
    user_id      uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    provider     calendar_provider NOT NULL,
    code_verifier text NOT NULL,
    redirect_uri text NOT NULL,
    -- What the user chose to write, carried across the round trip to Google.
    -- Without it the callback can only read the granted scopes, which says
    -- what is permitted and not what was asked for, so somebody who chose
    -- tasks and granted both came back writing both.
    surfaces     calendar_surface NOT NULL,
    expires_at   timestamptz NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX oauth_states_expiry_idx ON oauth_states (expires_at);


-- ---------------------------------------------------------------------------
-- Instance settings
-- ---------------------------------------------------------------------------

-- Configuration an administrator can change without a redeploy.
--
-- SMTP and single sign-on were environment-only, which is right for a
-- declarative deployment and wrong for everybody else: the calendar providers
-- are configurable from the admin screen, and there is no reason for these two
-- to be different. The environment still wins where it is set, so a compose
-- file remains the source of truth when an operator wants one.
--
-- Deliberately one row per setting group rather than a key/value bag: each
-- group has a fixed shape, and a bag would put the validation in the reader.
CREATE TABLE instance_settings (
    -- 'smtp', 'oidc', or 'access'. Text with no CHECK, so adding a group is
    -- not a migration. The constraint that used to be here said the opposite
    -- of the sentence above it, and an existing database keeps whatever
    -- constraint it was created with.
    name       text PRIMARY KEY,

    -- Everything non-secret, shaped by the group.
    config     jsonb NOT NULL DEFAULT '{}'::jsonb,

    -- The one secret each group holds, encrypted with a key derived from the
    -- instance secret, exactly as provider_credentials does.
    secret     bytea,

    updated_by uuid REFERENCES users (id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE instance_settings IS
    'Instance-wide configuration set from the admin screen. Environment variables override these.';


-- ---------------------------------------------------------------------------
-- Row-level security
--
-- Every tenant-owned table is here. What is deliberately absent: users,
-- credentials, and everything keyed on a user rather than a household, because
-- a user belongs to any number of households and the login path runs before
-- any household context exists; jobs and outbox_operations, for the reason
-- given above them; and provider_credentials and instance_settings, which are
-- instance-wide by design.
-- ---------------------------------------------------------------------------

-- The uniform case: one household column, one policy, read and write alike.
-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'task_categories', 'asset_types', 'assets', 'meters', 'meter_readings',
        'tasks', 'schedule_revisions', 'meter_conditions', 'task_dependencies',
        'task_occurrences', 'completions', 'attachments',
        'notification_settings', 'calendar_accounts', 'external_events',
        'sync_cursors'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format($p$
            CREATE POLICY household_isolation ON %I
            USING (household_id = ANY (current_household_ids()))
            WITH CHECK (household_id = ANY (current_household_ids()))
        $p$, t);
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- audit_log carries a nullable household_id for instance-wide entries, so its
-- policy must also admit the rows that belong to no household.
ALTER TABLE audit_log ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_log FORCE ROW LEVEL SECURITY;
--
-- The WITH CHECK also refuses to let an ordinary writer set by_instance_admin.
-- That column is what the instance-wide view below keys on, so a household
-- scope that could set it could put a row of its own choosing in front of every
-- administrator. Nothing writes audit entries but the administration service
-- today; this is so that stays true when something else does.
CREATE POLICY household_isolation ON audit_log
    USING (household_id IS NULL OR household_id = ANY (current_household_ids()))
    WITH CHECK (
        (household_id IS NULL OR household_id = ANY (current_household_ids()))
        AND (NOT by_instance_admin OR current_instance_admin())
    );

-- What administration itself did, across every household, for the screen that
-- shows it. Keyed on the column rather than on a prefix of action, so a
-- household-scoped writer cannot put a row in this view by naming it well.
-- Reads only: an administrator's own entries are written under a household
-- scope like anyone else's.
CREATE POLICY audit_instance_admin_read ON audit_log
    FOR SELECT
    USING (current_instance_admin() AND by_instance_admin);

-- households keys on id rather than household_id, so it needs its own policy.
-- Creating one is a bootstrap: the row must exist before anyone can be scoped
-- to it, and sign-up runs in a transaction that sets the context to the new id
-- before inserting, so the WITH CHECK is satisfiable.
ALTER TABLE households ENABLE ROW LEVEL SECURITY;
ALTER TABLE households FORCE ROW LEVEL SECURITY;

-- Instance administration reads this list to find a household nobody is left in.
-- Reads only: writing one still requires the household scope, so the mode cannot
-- create or rename a tenant. Nothing a household owns is admitted by it, because
-- every domain table keeps a policy that knows only about current_household_ids().
CREATE POLICY household_read ON households
    FOR SELECT
    USING (
        id = ANY (current_household_ids())
        OR current_maintenance()
        OR current_instance_admin()
    );

CREATE POLICY household_write ON households
    FOR ALL
    USING (id = ANY (current_household_ids()))
    WITH CHECK (id = ANY (current_household_ids()));

-- A user may always read their own membership rows, whatever household scope
-- is set: that read is what discovers the scope. Writes still require it, so a
-- user cannot add themselves to a household they were never invited to.
ALTER TABLE household_members ENABLE ROW LEVEL SECURITY;
ALTER TABLE household_members FORCE ROW LEVEL SECURITY;

CREATE POLICY member_self_read ON household_members
    FOR SELECT
    USING (
        user_id = current_user_id()
        OR household_id = ANY (current_household_ids())
    );

CREATE POLICY member_write ON household_members
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));

-- Reads only: no WITH CHECK, so nothing can be written through it.
CREATE POLICY instance_admin_read ON household_members
    FOR SELECT
    USING (current_instance_admin());

-- The credential-lookup tables. Reads are admitted in lookup mode; writes
-- always require the household scope, so the mode cannot be used to create or
-- alter a capability.
ALTER TABLE ics_feeds ENABLE ROW LEVEL SECURITY;
ALTER TABLE ics_feeds FORCE ROW LEVEL SECURITY;
CREATE POLICY feed_lookup ON ics_feeds
    FOR SELECT
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());
CREATE POLICY feed_write ON ics_feeds
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));

ALTER TABLE completion_tokens ENABLE ROW LEVEL SECURITY;
ALTER TABLE completion_tokens FORCE ROW LEVEL SECURITY;
CREATE POLICY token_lookup ON completion_tokens
    FOR SELECT
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());
CREATE POLICY token_write ON completion_tokens
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));
-- Marking a token used happens on the anonymous completion path, which has no
-- household scope either. It only ever stamps a timestamp on a row already
-- identified by its hash, so it cannot reach anything the caller did not
-- already hold the secret for.
CREATE POLICY token_mark_used ON completion_tokens
    FOR UPDATE
    USING (current_token_lookup())
    WITH CHECK (current_token_lookup());

ALTER TABLE occurrence_tombstones ENABLE ROW LEVEL SECURITY;
ALTER TABLE occurrence_tombstones FORCE ROW LEVEL SECURITY;
CREATE POLICY tombstone_lookup ON occurrence_tombstones
    FOR SELECT
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());
CREATE POLICY tombstone_write ON occurrence_tombstones
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));

-- Watch channels are looked up by the channel id Google sends in a webhook,
-- which arrives before any household is known.
ALTER TABLE watch_channels ENABLE ROW LEVEL SECURITY;
ALTER TABLE watch_channels FORCE ROW LEVEL SECURITY;
CREATE POLICY watch_lookup ON watch_channels
    FOR SELECT
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());
CREATE POLICY watch_write ON watch_channels
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));

-- The OAuth callback arrives with only a state parameter, so the row that says
-- which household the flow belongs to has to be readable before any scope.
ALTER TABLE oauth_states ENABLE ROW LEVEL SECURITY;
ALTER TABLE oauth_states FORCE ROW LEVEL SECURITY;
CREATE POLICY oauth_state_lookup ON oauth_states
    FOR SELECT
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());

-- Consuming a state is a DELETE ... RETURNING on the callback path, which has
-- no household scope yet: the row it deletes is what says which household the
-- flow belongs to. So lookup mode admits the delete, and nothing else. Creating
-- or altering a state still needs the scope, which is what stops the mode being
-- a way to plant one.
CREATE POLICY oauth_state_consume ON oauth_states
    FOR DELETE
    USING (household_id = ANY (current_household_ids()) OR current_token_lookup());
CREATE POLICY oauth_state_write ON oauth_states
    FOR ALL
    USING (household_id = ANY (current_household_ids()))
    WITH CHECK (household_id = ANY (current_household_ids()));


-- +goose Down
DROP TABLE instance_settings;
DROP TABLE oauth_states;
DROP TABLE watch_channels;
DROP TABLE sync_cursors;
DROP TABLE external_events;
DROP TABLE calendar_accounts;
DROP TABLE provider_credentials;
DROP TABLE reminder_log;
DROP TABLE push_subscriptions;
DROP TABLE notification_settings;
DROP TABLE occurrence_tombstones;
DROP TABLE completion_tokens;
DROP TABLE ics_feeds;
DROP TABLE auth_challenges;
DROP TABLE oidc_identities;
DROP TABLE webauthn_credentials;
DROP TABLE admin_household_grants;
DROP TABLE login_attempts;
DROP TABLE auth_tokens;
DROP TABLE api_tokens;
DROP TABLE recovery_codes;
DROP TABLE totp_secrets;
DROP TABLE sessions;
DROP TABLE audit_log;
DROP TABLE outbox_operations;
DROP TABLE jobs;
DROP TABLE attachments;
DROP TABLE completions;
DROP TABLE task_occurrences;
DROP TABLE task_dependencies;
DROP TABLE meter_conditions;
ALTER TABLE tasks DROP CONSTRAINT tasks_current_revision_fkey;
DROP TABLE schedule_revisions;
DROP TABLE tasks;
DROP TABLE meter_readings;
DROP TABLE meters;
DROP TRIGGER assets_no_cycle ON assets;
DROP FUNCTION assets_reject_cycle();
DROP TABLE assets;
DROP TABLE asset_types;
DROP TABLE task_categories;
DROP TABLE household_members;
DROP TABLE credentials;
DROP TABLE users;
DROP TABLE households;
DROP FUNCTION current_instance_admin();
DROP FUNCTION current_maintenance();
DROP FUNCTION current_token_lookup();
DROP FUNCTION current_user_id();
DROP FUNCTION current_household_ids();
DROP TYPE calendar_provider;
DROP TYPE feed_visibility;
DROP TYPE feed_scope;
DROP TYPE token_purpose;
DROP TYPE job_state;
DROP TYPE day_shift;
DROP TYPE completion_source;
DROP TYPE occurrence_state;
DROP TYPE schedule_kind;
DROP TYPE member_role;
