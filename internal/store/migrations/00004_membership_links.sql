-- +goose Up
-- Completion links carry the epoch they were derived at. Raising a household's
-- epoch withdraws every link issued before it, which is the only way to take
-- back a URL that has already been copied out of a feed or a calendar.
ALTER TABLE households ADD COLUMN link_epoch integer NOT NULL DEFAULT 0;
ALTER TABLE completion_tokens ADD COLUMN link_epoch integer NOT NULL DEFAULT 0;

-- Set when the member who connected the account leaves the household. Sync
-- writes nothing more to it; a cleanup job removes what was written and then
-- the row itself.
ALTER TABLE calendar_accounts ADD COLUMN revoked_at timestamptz;

-- Deleting a user used to delete the calendar accounts they connected, and
-- with them the credentials the cleanup job needs to take the user's events
-- back out of the provider. The row now outlives its user, revoked, until
-- that job has run.
ALTER TABLE calendar_accounts ALTER COLUMN user_id DROP NOT NULL;
ALTER TABLE calendar_accounts DROP CONSTRAINT calendar_accounts_user_id_fkey;
ALTER TABLE calendar_accounts ADD CONSTRAINT calendar_accounts_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE SET NULL;

-- The origin of a CalDAV calendar home that is not on the server the user
-- typed. It is the only other origin the account's password may be sent to.
ALTER TABLE calendar_accounts ADD COLUMN home_origin text;

-- Accounts connected before this column existed keep the origin they already
-- use, so they do not have to be connected again. A migration has no household
-- scope, so forced row-level security would hide every row from this update;
-- it is lifted for the statement, inside the migration's transaction.
ALTER TABLE calendar_accounts NO FORCE ROW LEVEL SECURITY;
UPDATE calendar_accounts
SET home_origin = substring(target_calendar_id from '^https?://[^/]+')
WHERE provider = 'caldav' AND target_calendar_id ~ '^https?://';
ALTER TABLE calendar_accounts FORCE ROW LEVEL SECURITY;

-- +goose Down
ALTER TABLE calendar_accounts DROP COLUMN home_origin;
DELETE FROM calendar_accounts WHERE user_id IS NULL;
ALTER TABLE calendar_accounts DROP CONSTRAINT calendar_accounts_user_id_fkey;
ALTER TABLE calendar_accounts ADD CONSTRAINT calendar_accounts_user_id_fkey
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE;
ALTER TABLE calendar_accounts ALTER COLUMN user_id SET NOT NULL;
ALTER TABLE calendar_accounts DROP COLUMN revoked_at;
ALTER TABLE completion_tokens DROP COLUMN link_epoch;
ALTER TABLE households DROP COLUMN link_epoch;
