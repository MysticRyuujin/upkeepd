-- name: LockBootstrap :exec
-- Serializes the administrator decision. Two processes starting against one
-- empty database can both see no administrator under READ COMMITTED, so both
-- would create one; the same lock protects demoting or disabling the last one.
SELECT pg_advisory_xact_lock(hashtext('upkeepd.bootstrap_admin'));

-- name: CreateUser :one
-- is_admin is passed in rather than derived from the table being empty. Row
-- order is not an authorization rule: whoever reached an open registration
-- form first should not own the instance. Only EnsureBootstrapAdmin passes
-- true.
INSERT INTO users (email, display_name, is_admin, email_verified_at)
VALUES (
    $1, $2,
    sqlc.arg(is_admin)::boolean,
    CASE WHEN sqlc.arg(email_verified)::boolean THEN now() ELSE NULL END
)
RETURNING *;

-- name: GetUserByEmail :one
SELECT * FROM users WHERE email_norm = lower(btrim($1::text));

-- name: GetUserByID :one
SELECT * FROM users WHERE id = $1;

-- name: LockUser :exec
SELECT 1 FROM users WHERE id = $1 FOR UPDATE;

-- name: SetPassword :exec
INSERT INTO credentials (user_id, password_hash, must_change, updated_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (user_id) DO UPDATE
SET password_hash = EXCLUDED.password_hash,
    must_change   = EXCLUDED.must_change,
    updated_at    = now();

-- name: GetCredentials :one
SELECT * FROM credentials WHERE user_id = $1;

-- name: DeleteCredentials :exec
DELETE FROM credentials WHERE user_id = $1;

-- name: BumpCredentialEpoch :exec
UPDATE users SET credential_epoch = credential_epoch + 1, updated_at = now() WHERE id = $1;

-- name: CreateSession :one
-- Inserts only while the account's credential epoch is the one the sign-in
-- verified against. A sign-in that was in flight when every credential was
-- revoked matches no row and opens nothing.
--
-- FOR SHARE, because a plain read would not wait for a revocation that holds
-- the row: it would see the old epoch and insert after the revocation commits.
-- With the lock it waits, and the condition is checked again on the new row.
INSERT INTO sessions (token_hash, user_id, expires_at, user_agent, ip, mfa_satisfied)
SELECT sqlc.arg(token_hash)::bytea, users.id, sqlc.arg(expires_at)::timestamptz,
       sqlc.narg(user_agent)::text, sqlc.narg(ip)::inet, sqlc.arg(mfa_satisfied)::boolean
FROM users
WHERE users.id = sqlc.arg(user_id)
  AND users.credential_epoch = sqlc.arg(credential_epoch)
FOR SHARE OF users
RETURNING *;

-- name: GetSession :one
-- must_change comes along rather than being read per request: the credential
-- row is already on the join path, and an account holding a password it was
-- told to replace has to be recognised on every request, not only where the
-- interface remembers to ask.
--
-- LEFT JOIN, because an account that only ever signed in through SSO or a
-- passkey has no credentials row at all.
SELECT sqlc.embed(sessions), sqlc.embed(users),
       coalesce(credentials.must_change, false) AS must_change
FROM sessions
JOIN users ON users.id = sessions.user_id
LEFT JOIN credentials ON credentials.user_id = users.id
WHERE sessions.token_hash = sqlc.arg(token_hash)
  AND sessions.revoked_at IS NULL
  AND sessions.expires_at > sqlc.arg(now)::timestamptz
  AND users.disabled_at IS NULL;

-- name: TouchSession :exec
UPDATE sessions SET last_seen_at = now() WHERE token_hash = $1;

-- name: SatisfySessionMFA :exec
UPDATE sessions SET mfa_satisfied = true WHERE token_hash = $1;

-- name: RevokeSession :exec
UPDATE sessions SET revoked_at = now() WHERE token_hash = $1 AND revoked_at IS NULL;

-- name: RevokeUserSessions :exec
UPDATE sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL;

-- name: RevokeUserSessionsExcept :exec
-- Changing a password signs the other devices out. The caller's own session is
-- spared, because a forced change that ends the session performing it leaves
-- the user at a sign-in form wondering whether the change took.
--
-- IS DISTINCT FROM, not <>: an API token carries no session hash, and a plain
-- inequality against NULL matches no row at all, so the change would quietly
-- revoke nothing. Spared sessions are then none, which is right when there is
-- no browser session to keep.
UPDATE sessions
SET revoked_at = now()
WHERE user_id = $1 AND token_hash IS DISTINCT FROM $2 AND revoked_at IS NULL;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE expires_at < now() - interval '30 days';

-- name: RecordLoginAttempt :exec
INSERT INTO login_attempts (email_norm, ip, succeeded)
VALUES (lower(btrim($1::text)), $2, $3);

-- An attempt with no known address has a NULL ip. IS NOT DISTINCT FROM puts
-- all of those in one group, so they are counted and not exempt.
-- name: CountRecentFailures :one
SELECT
    count(*) FILTER (WHERE email_norm = lower(btrim($1::text)))::bigint AS by_email,
    count(*) FILTER (WHERE ip IS NOT DISTINCT FROM $2)::bigint AS by_ip,
    count(*) FILTER (WHERE email_norm = lower(btrim($1::text))
                       AND ip IS NOT DISTINCT FROM $2)::bigint AS by_email_and_ip
FROM login_attempts
WHERE NOT succeeded AND attempted_at > now() - $3::interval;

-- name: DeleteOldLoginAttempts :execrows
DELETE FROM login_attempts WHERE attempted_at < now() - interval '7 days';

-- name: GetTOTPSecret :one
SELECT * FROM totp_secrets WHERE user_id = $1;

-- name: UpsertTOTPSecret :one
INSERT INTO totp_secrets (user_id, secret)
VALUES ($1, $2)
ON CONFLICT (user_id) DO UPDATE
SET secret = EXCLUDED.secret, confirmed_at = NULL, last_used_step = NULL,
    failed_attempts = 0, last_failed_at = NULL
RETURNING *;

-- name: ConfirmTOTP :exec
UPDATE totp_secrets SET confirmed_at = now(), last_used_step = $2 WHERE user_id = $1;

-- Records the step a code belonged to, which is what makes a code single use.
-- name: RecordTOTPStep :exec
UPDATE totp_secrets SET last_used_step = $2 WHERE user_id = $1;

-- name: RecordTOTPFailure :exec
-- The count restarts when the previous failure is older than the window.
UPDATE totp_secrets
SET failed_attempts = CASE
        WHEN last_failed_at > sqlc.arg(window_start)::timestamptz THEN failed_attempts + 1
        ELSE 1
    END,
    last_failed_at = sqlc.arg(now)::timestamptz
WHERE user_id = sqlc.arg(user_id);

-- name: ResetTOTPFailures :exec
UPDATE totp_secrets SET failed_attempts = 0, last_failed_at = NULL
WHERE user_id = $1 AND failed_attempts > 0;

-- name: DeleteTOTPSecret :exec
DELETE FROM totp_secrets WHERE user_id = $1;

-- name: CreateRecoveryCode :exec
INSERT INTO recovery_codes (user_id, code_hash) VALUES ($1, $2);

-- name: DeleteRecoveryCodes :exec
DELETE FROM recovery_codes WHERE user_id = $1;

-- name: ConsumeRecoveryCode :execrows
UPDATE recovery_codes SET used_at = now()
WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL;

-- name: CountRecoveryCodes :one
SELECT count(*)::bigint FROM recovery_codes WHERE user_id = $1 AND used_at IS NULL;

-- name: CreateAPIToken :one
INSERT INTO api_tokens (user_id, name, prefix, token_hash, scopes, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- Found by the clear prefix, then verified against the hash. The prefix alone
-- is useless: it is stored so a token can be listed and revoked without the
-- server ever being able to reproduce it.
-- name: GetAPITokenByPrefix :one
-- must_change for the same reason as GetSession: a token minted before the
-- password was replaced must not be a way to keep using the account without
-- replacing it.
SELECT sqlc.embed(api_tokens), sqlc.embed(users),
       coalesce(credentials.must_change, false) AS must_change
FROM api_tokens
JOIN users ON users.id = api_tokens.user_id
LEFT JOIN credentials ON credentials.user_id = users.id
WHERE api_tokens.prefix = sqlc.arg(prefix)
  AND api_tokens.revoked_at IS NULL
  AND (api_tokens.expires_at IS NULL
       OR api_tokens.expires_at > sqlc.arg(now)::timestamptz)
  AND users.disabled_at IS NULL;

-- name: TouchAPIToken :exec
UPDATE api_tokens SET last_used_at = now() WHERE id = $1;

-- name: ListAPITokens :many
SELECT * FROM api_tokens
WHERE user_id = $1 AND revoked_at IS NULL
ORDER BY created_at DESC;

-- name: RevokeAPIToken :execrows
UPDATE api_tokens SET revoked_at = now()
WHERE user_id = $1 AND id = $2 AND revoked_at IS NULL;

-- name: RevokeUserAPITokens :exec
UPDATE api_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL;

-- Disabling an account revokes its tokens. An account disabled before it did
-- can still hold live ones, which enabling the account would bring back.
-- name: RevokeDisabledUsersAPITokens :exec
UPDATE api_tokens SET revoked_at = now()
WHERE revoked_at IS NULL
  AND user_id IN (SELECT id FROM users WHERE disabled_at IS NOT NULL);

-- name: AddWebAuthnCredential :one
INSERT INTO webauthn_credentials
    (user_id, credential_id, public_key, sign_count, name, transports,
     aaguid, attestation_type, backup_eligible, backup_state, discoverable)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: ListWebAuthnCredentials :many
SELECT * FROM webauthn_credentials WHERE user_id = $1 ORDER BY created_at;

-- name: CountWebAuthnCredentials :one
SELECT count(*) FROM webauthn_credentials WHERE user_id = $1;

-- name: RenameWebAuthnCredential :execrows
UPDATE webauthn_credentials SET name = $3 WHERE user_id = $1 AND id = $2;

-- Clone detection reads the counter before this runs, so the update only has
-- to keep the high-water mark. greatest() rather than a plain assignment
-- because an authenticator that keeps no counter reports zero every time, and
-- that must not walk the stored value back down.
-- name: RecordWebAuthnUse :execrows
UPDATE webauthn_credentials
SET sign_count = greatest(sign_count, $3), last_used_at = now()
WHERE user_id = $1 AND credential_id = $2;

-- name: DeleteWebAuthnCredential :execrows
DELETE FROM webauthn_credentials WHERE user_id = $1 AND id = $2;

-- name: DeleteUserWebAuthnCredentials :exec
DELETE FROM webauthn_credentials WHERE user_id = $1;

-- name: LinkOIDCIdentity :one
INSERT INTO oidc_identities (user_id, issuer, subject, email)
VALUES ($1, $2, $3, $4)
ON CONFLICT (issuer, subject) DO UPDATE
SET email = EXCLUDED.email, last_login_at = now()
RETURNING *;

-- name: TouchOIDCIdentity :execrows
-- Never inserts: an identity that was revoked must stay revoked.
UPDATE oidc_identities
SET email = sqlc.arg(email), last_login_at = now()
WHERE issuer = sqlc.arg(issuer) AND subject = sqlc.arg(subject)
  AND user_id = sqlc.arg(user_id);

-- name: GetOIDCIdentity :one
SELECT sqlc.embed(oidc_identities), sqlc.embed(users)
FROM oidc_identities
JOIN users ON users.id = oidc_identities.user_id
WHERE oidc_identities.issuer = $1 AND oidc_identities.subject = $2
  AND users.disabled_at IS NULL;

-- name: ListUsers :many
SELECT
    sqlc.embed(users),
    (SELECT count(*) FROM household_members m WHERE m.user_id = users.id) AS household_count,
    (SELECT max(s.last_seen_at) FROM sessions s WHERE s.user_id = users.id)::timestamptz AS last_seen_at,
    -- Enrolled, not merely started: an unconfirmed secret is a setup somebody
    -- abandoned, and resetting it would clear nothing they rely on.
    EXISTS (
        SELECT 1 FROM totp_secrets t
        WHERE t.user_id = users.id AND t.confirmed_at IS NOT NULL
    ) AS second_factor
FROM users
ORDER BY users.created_at;

-- name: CountUsers :one
SELECT count(*) FROM users;

-- name: CountAdmins :one
-- Administrators who can actually sign in. Counting a disabled one as cover
-- lets the last usable administrator be demoted, disabled, or deleted, and
-- leaves an instance nobody can get into.
SELECT count(*) FROM users WHERE is_admin AND disabled_at IS NULL;

-- name: SetUserAdmin :one
UPDATE users SET is_admin = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: SetUserDisabled :one
UPDATE users
SET disabled_at = CASE WHEN sqlc.arg(disabled)::boolean THEN now() ELSE NULL END,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: MarkEmailVerified :exec
UPDATE users SET email_verified_at = now(), updated_at = now() WHERE id = $1;

-- name: DeleteUser :execrows
DELETE FROM users WHERE id = $1;

-- Single-use tokens that arrive by email: invites, password resets, and
-- address verification. The hash is the primary key, so a token is only ever
-- looked up by presenting it.

-- name: CreateAuthToken :one
INSERT INTO auth_tokens
    (token_hash, purpose, user_id, household_id, email, role, expires_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: GetAuthToken :one
SELECT * FROM auth_tokens WHERE token_hash = $1;

-- name: ConsumeAuthToken :one
UPDATE auth_tokens SET consumed_at = now()
WHERE token_hash = $1 AND consumed_at IS NULL AND expires_at > now()
RETURNING *;

-- The live token of one kind for one account, newest first.
--
-- Looked up by account rather than by hash because an emailed sign-in code is
-- six digits: it has to be stored under a password hash, whose salt makes the
-- stored value unpredictable, so it cannot be its own lookup key.
-- name: GetLiveAuthTokenFor :one
SELECT * FROM auth_tokens
WHERE user_id = $1 AND purpose = $2 AND consumed_at IS NULL AND expires_at > now()
ORDER BY created_at DESC
LIMIT 1;

-- name: IncrementAuthTokenAttempts :exec
UPDATE auth_tokens SET attempts = attempts + 1 WHERE token_hash = $1;

-- name: ListHouseholdInvites :many
SELECT * FROM auth_tokens
WHERE household_id = $1 AND purpose = 'invite' AND consumed_at IS NULL
ORDER BY created_at DESC;

-- Invitations that could still be accepted. ListHouseholdInvites also returns
-- expired rows, which must not count against the limit.
-- name: CountLiveHouseholdInvites :one
SELECT count(*) FROM auth_tokens
WHERE household_id = $1 AND purpose = 'invite'
  AND consumed_at IS NULL AND expires_at > now();

-- Serializes the invitation limit check for one household.
-- name: LockHouseholdInvites :exec
SELECT pg_advisory_xact_lock(hashtext('upkeepd.household_invites'), hashtext($1::text));

-- name: DeleteAuthToken :execrows
DELETE FROM auth_tokens WHERE token_hash = $1;

-- name: DeleteAuthTokensFor :execrows
DELETE FROM auth_tokens WHERE user_id = $1 AND purpose = $2;

-- name: DeleteExpiredAuthTokens :execrows
DELETE FROM auth_tokens WHERE expires_at < now() OR consumed_at IS NOT NULL;

-- Short-lived challenge state for an OIDC sign-in. The PKCE verifier and the
-- nonce live in payload; neither may be replayed, so consuming deletes.

-- name: CreateAuthChallenge :exec
INSERT INTO auth_challenges (challenge_hash, kind, user_id, payload, expires_at, browser_hash)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ConsumeAuthChallenge :one
DELETE FROM auth_challenges
WHERE challenge_hash = $1 AND kind = $2 AND expires_at > now()
RETURNING *;

-- name: DeleteExpiredAuthChallenges :execrows
DELETE FROM auth_challenges WHERE expires_at < now();

-- name: CountOIDCIdentities :one
SELECT count(*) FROM oidc_identities WHERE user_id = $1;

-- name: DeleteUserOIDCIdentities :exec
DELETE FROM oidc_identities WHERE user_id = $1;

-- name: UpdateProfile :one
UPDATE users SET display_name = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateEmail :one
-- Changing an address un-verifies it: the new one has proved nothing yet.
UPDATE users
SET email = $2, email_verified_at = NULL, pending_email = NULL, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: SetPendingEmail :one
UPDATE users SET pending_email = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: ConfirmPendingEmail :exec
UPDATE users
SET email = pending_email, pending_email = NULL, email_verified_at = now(), updated_at = now()
WHERE id = $1 AND pending_email IS NOT NULL;

-- name: SetEmailSecondFactor :exec
UPDATE users SET email_second_factor = $2, updated_at = now() WHERE id = $1;

-- name: SetAvatar :exec
UPDATE users
SET avatar_path = $2, avatar_content_type = $3, avatar_updated_at = now(), updated_at = now()
WHERE id = $1;

-- name: ClearAvatar :execrows
-- The caller reads the stored path first, in the same transaction. RETURNING
-- would give the post-update row, whose avatar_path is the null just written,
-- so the file on disk would never be removed.
UPDATE users
SET avatar_path = NULL, avatar_content_type = NULL, avatar_updated_at = NULL, updated_at = now()
WHERE id = $1;

-- name: GetInstanceSetting :one
SELECT * FROM instance_settings WHERE name = $1;

-- Serializes the writers of one setting. A row lock cannot do it: the row may
-- not exist yet, and the save decides from what it read whether the stored
-- secret may stay.
-- name: LockInstanceSetting :exec
SELECT pg_advisory_xact_lock(hashtext('upkeepd.instance_setting'), hashtext(sqlc.arg(name)::text));

-- name: UpsertInstanceSetting :one
-- Returns no row when keep_secret is asked for and nothing is stored: there is
-- no secret to keep, and inserting would save the setting without one.
INSERT INTO instance_settings (name, config, secret, updated_by)
SELECT sqlc.arg(name), sqlc.arg(config), sqlc.arg(secret), sqlc.arg(updated_by)
WHERE NOT sqlc.arg(keep_secret)::boolean
   OR EXISTS (SELECT 1 FROM instance_settings s WHERE s.name = sqlc.arg(name))
ON CONFLICT (name) DO UPDATE
SET config = EXCLUDED.config,
    -- keep_secret leaves the stored one alone, so an admin can edit a field
    -- without retyping the password.
    secret = CASE WHEN sqlc.arg(keep_secret)::boolean
                  THEN instance_settings.secret ELSE EXCLUDED.secret END,
    updated_by = EXCLUDED.updated_by,
    updated_at = now()
RETURNING *;

-- name: DeleteInstanceSetting :execrows
DELETE FROM instance_settings WHERE name = $1;
