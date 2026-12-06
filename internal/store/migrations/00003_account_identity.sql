-- +goose Up
ALTER TABLE users
    -- An address the account has asked to move to. It becomes email only when
    -- the link mailed to it is followed. Not unique on purpose: an unconfirmed
    -- claim must not block the account that really holds the address.
    ADD COLUMN pending_email text,
    -- Incremented when every credential on the account is revoked. A sign-in
    -- records the value it verified against, and the session insert matches
    -- nothing when the value has moved.
    ADD COLUMN credential_epoch integer NOT NULL DEFAULT 0;

-- A six-digit code has a million values, so wrong ones are counted.
ALTER TABLE totp_secrets
    ADD COLUMN failed_attempts integer NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
    ADD COLUMN last_failed_at timestamptz;

-- Hash of a cookie set when an SSO sign-in starts, so the callback completes
-- only in the browser that started it.
ALTER TABLE auth_challenges ADD COLUMN browser_hash bytea;

-- +goose Down
ALTER TABLE auth_challenges DROP COLUMN browser_hash;
ALTER TABLE totp_secrets
    DROP COLUMN last_failed_at,
    DROP COLUMN failed_attempts;
ALTER TABLE users
    DROP COLUMN credential_epoch,
    DROP COLUMN pending_email;
