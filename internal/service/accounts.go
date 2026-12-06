package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	// ErrBadCredentials is returned for both a wrong password and an unknown
	// account. Distinguishing them would confirm which addresses have
	// accounts, which is how a credential-stuffing list gets filtered.
	ErrBadCredentials    = errors.New("email address or password is incorrect")
	ErrNeedsSecondFactor = errors.New("two-factor code required")
	ErrEmailTaken        = errors.New("an account with this email already exists")
	// ErrEmailReserved refuses the address UPKEEPD_ADMIN_EMAIL names. Startup
	// promotes whichever account holds it, so nobody may take it in the app.
	ErrEmailReserved  = errors.New("that email address is reserved for this instance's administrator")
	ErrWeakPassword   = errors.New("password is too short")
	ErrSessionInvalid = errors.New("session is not valid")
	ErrTokenScope     = errors.New("API token does not allow this operation")

	// ErrRegistrationClosed and ErrRegistrationNeedsInvite are separate
	// because the answers differ: one is "not here", the other is "not
	// without a link", and only the second tells someone what to go and find.
	// ErrPasswordChangeRequired freezes an account to the change route. The
	// password it holds was generated and logged, so it is a way in rather
	// than a credential, and everything else waits until it is replaced.
	ErrPasswordChangeRequired = errors.New("set a new password before continuing")

	ErrRegistrationClosed      = errors.New("this instance is not open for registration")
	ErrRegistrationNeedsInvite = errors.New("an invitation is required to register here")
)

const (
	TokenScopeRead  = "read"
	TokenScopeWrite = "write"
	TokenScopeAdmin = "admin"
)

// MinPasswordLength follows the NIST guidance: length, not composition rules.
// Forced symbols and digits push people towards predictable substitutions and
// towards writing the result down.
const MinPasswordLength = 12

// Accounts owns registration, login, and sessions.
type Accounts struct {
	db       *store.Pool
	clock    domain.Clock
	throttle auth.Throttle
	cipher   *auth.Cipher
	issuer   string
	// configuredEmail is the normalized UPKEEPD_ADMIN_EMAIL, or empty.
	configuredEmail string
}

// WithConfiguredAdmin reserves the address the deployment names as its
// administrator, so no account can be registered or created with it.
func (a *Accounts) WithConfiguredAdmin(email string) (*Accounts, error) {
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return nil, fmt.Errorf("configured administrator: %w", err)
	}
	a.configuredEmail = normalized
	return a, nil
}

func isReservedEmail(configured, email string) bool {
	return configured != "" && strings.EqualFold(strings.TrimSpace(email), configured)
}

func NewAccounts(db *store.Pool, clock domain.Clock, instanceSecret []byte, issuer string) (*Accounts, error) {
	if clock == nil {
		clock = domain.SystemClock()
	}
	// TOTP seeds get their own key, so a ciphertext cannot be moved between
	// this and the provider-credential store.
	cipher, err := auth.NewCipher(instanceSecret, "totp-seeds")
	if err != nil {
		return nil, err
	}
	return &Accounts{
		db:       db,
		clock:    clock,
		throttle: auth.DefaultThrottle(),
		cipher:   cipher,
		issuer:   issuer,
	}, nil
}

// RegisterInput is one attempt to create an account.
type RegisterInput struct {
	Email       string
	DisplayName string
	Password    string

	// InviteToken is the secret from a household invitation link. Required
	// under the invite policy, and honored under the open one so a single
	// link both creates the account and joins the household.
	InviteToken string
}

// Register creates an account, subject to who this instance lets in.
//
// An invitation is consumed in the same transaction that creates the account,
// so a link cannot be spent twice and a failure leaves neither behind.
func (a *Accounts) Register(
	ctx context.Context, policy config.Access, in RegisterInput,
) (dbgen.User, error) {
	email, err := NormalizeEmail(in.Email)
	if err != nil {
		return dbgen.User{}, err
	}
	if isReservedEmail(a.configuredEmail, email) {
		return dbgen.User{}, ErrEmailReserved
	}
	if len([]rune(in.Password)) < MinPasswordLength {
		return dbgen.User{}, fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, MinPasswordLength)
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName, _, _ = strings.Cut(email, "@")
	}

	switch policy.Registration {
	case config.RegistrationClosed:
		return dbgen.User{}, ErrRegistrationClosed
	case config.RegistrationInvite:
		if in.InviteToken == "" {
			return dbgen.User{}, ErrRegistrationNeedsInvite
		}
	}

	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		return dbgen.User{}, err
	}

	create := func(q *dbgen.Queries) (dbgen.User, error) {
		user, err := q.CreateUser(ctx, dbgen.CreateUserParams{
			Email: email, DisplayName: displayName, IsAdmin: false,
			// Verified only when an emailed link was followed to get here.
			EmailVerified: in.InviteToken != "",
		})
		if err != nil {
			if isUniqueViolation(err) {
				return dbgen.User{}, ErrEmailTaken
			}
			return dbgen.User{}, fmt.Errorf("create user: %w", err)
		}
		return user, q.SetPassword(ctx, dbgen.SetPasswordParams{
			UserID: user.ID, PasswordHash: hash,
		})
	}

	var user dbgen.User
	if in.InviteToken == "" {
		err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
			user, err = create(dbgen.New(tx))
			return err
		})
		if err != nil {
			return dbgen.User{}, err
		}
		return user, nil
	}

	// The token names the household, and nothing can be scoped until it has
	// been read. auth_tokens carries no policy, so reading it needs no scope.
	hashedToken := auth.HashToken(in.InviteToken)
	var invite dbgen.AuthToken
	if err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		invite, err = dbgen.New(tx).GetAuthToken(ctx, hashedToken)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		return err
	}); err != nil {
		return dbgen.User{}, err
	}
	if !validInvite(invite, a.clock.Now()) {
		return dbgen.User{}, ErrInviteInvalid
	}
	if !strings.EqualFold(strings.TrimSpace(*invite.Email), email) {
		return dbgen.User{}, ErrWrongRecipient
	}

	// Household scope for the whole thing: users, credentials and auth_tokens
	// carry no row-level policy, but household_members does, and its write
	// policy demands the scope. Consuming the token beside the membership
	// insert is what makes the link single-use, exactly as AcceptInvite does.
	householdID := *invite.HouseholdID
	err = a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.ConsumeAuthToken(ctx, hashedToken); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInviteInvalid
			}
			return err
		}

		user, err = create(q)
		if err != nil {
			return err
		}

		_, err = q.AddMember(ctx, dbgen.AddMemberParams{
			HouseholdID: householdID,
			UserID:      user.ID,
			Role:        *invite.Role,
		})
		return err
	})
	if err != nil {
		return dbgen.User{}, err
	}
	return user, nil
}

// LoginInput is one login attempt.
type LoginInput struct {
	Email     string
	Password  string
	IP        netip.Addr
	UserAgent string
}

// LoginResult carries the new session.
type LoginResult struct {
	User dbgen.User
	// SessionSecret goes in the cookie. Only its hash is stored.
	SessionSecret string
	ExpiresAt     time.Time
	// NeedsSecondFactor is true when the session is half-authenticated: the
	// password was right but TOTP is still outstanding.
	NeedsSecondFactor bool
}

// Login verifies a password and opens a session.
func (a *Accounts) Login(ctx context.Context, in LoginInput) (LoginResult, error) {
	var res LoginResult
	var throttled bool

	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		var ip *netip.Addr
		if in.IP.IsValid() {
			ip = &in.IP
		}

		failures, err := q.CountRecentFailures(ctx, dbgen.CountRecentFailuresParams{
			Column1: in.Email,
			Ip:      ip,
			Column3: intervalOf(a.throttle.Window),
		})
		if err != nil {
			return fmt.Errorf("count recent failures: %w", err)
		}
		if err := a.throttle.Allow(failures.ByEmail, failures.ByIp); err != nil {
			// Not recorded as an attempt: a refused request never reached the
			// password, and counting it would let a throttled caller extend
			// their own lockout indefinitely.
			throttled = true
			return err
		}

		user, err := q.GetUserByEmail(ctx, in.Email)
		if errors.Is(err, pgx.ErrNoRows) {
			// Hash anyway, so a missing account and a wrong password take the
			// same time and cannot be told apart by a stopwatch.
			auth.DummyVerify(in.Password)
			return ErrBadCredentials
		}
		if err != nil {
			return err
		}
		// Locked before the credentials are read, so a credential reset cannot
		// run between the password check and the session insert. The account
		// is read again under the lock for its current epoch.
		if err := q.LockUser(ctx, user.ID); err != nil {
			return err
		}
		user, err = q.GetUserByID(ctx, user.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			auth.DummyVerify(in.Password)
			return ErrBadCredentials
		}
		if err != nil {
			return err
		}
		if user.DisabledAt.Valid {
			auth.DummyVerify(in.Password)
			return ErrBadCredentials
		}

		creds, err := q.GetCredentials(ctx, user.ID)
		if err != nil {
			auth.DummyVerify(in.Password)
			return ErrBadCredentials
		}
		if err := auth.VerifyPassword(creds.PasswordHash, in.Password); err != nil {
			return ErrBadCredentials
		}

		// The plaintext is only available here, so this is the one moment a
		// hash made under weaker parameters can be upgraded. In a savepoint,
		// because an opportunistic rewrite must not be able to fail the login
		// it rode in on: a statement error aborts the whole transaction.
		if auth.NeedsRehash(creds.PasswordHash) {
			if fresh, err := auth.HashPassword(in.Password); err == nil {
				_ = attempt(ctx, tx, func(q *dbgen.Queries) error {
					return q.SetPassword(ctx, dbgen.SetPasswordParams{
						UserID: user.ID, PasswordHash: fresh, MustChange: creds.MustChange,
					})
				})
			}
		}

		totp, err := q.GetTOTPSecret(ctx, user.ID)
		mfaRequired := err == nil && totp.ConfirmedAt.Valid
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		secret, hash, err := auth.NewToken()
		if err != nil {
			return err
		}
		expires := auth.SessionExpiry(a.clock.Now())

		if _, err := q.CreateSession(ctx, dbgen.CreateSessionParams{
			TokenHash:    hash,
			UserID:       user.ID,
			ExpiresAt:    pgtype.Timestamptz{Time: expires, Valid: true},
			UserAgent:    truncate(in.UserAgent, 400),
			Ip:           ip,
			MfaSatisfied: !mfaRequired,

			CredentialEpoch: user.CredentialEpoch,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBadCredentials
			}
			return fmt.Errorf("create session: %w", err)
		}

		res = LoginResult{
			User:              user,
			SessionSecret:     secret,
			ExpiresAt:         expires,
			NeedsSecondFactor: mfaRequired,
		}
		return nil
	})

	// Recorded after the transaction, and in one of its own, because the
	// transaction above rolls back on every failure it reports. Writing the
	// attempt inside it recorded nothing at all, which left the throttle
	// counting zero however many guesses arrived.
	//
	// Only a wrong password counts as a failure. A database or a mail relay
	// falling over is not a guess, and recording it as one would let an
	// outage spend the account's whole budget and lock out its owner.
	switch {
	case throttled:
	case err == nil:
		a.recordAttempt(ctx, in, true)
	case errors.Is(err, ErrBadCredentials):
		a.recordAttempt(ctx, in, false)
	}
	return res, err
}

func (a *Accounts) recordAttempt(ctx context.Context, in LoginInput, ok bool) {
	var ip *netip.Addr
	if in.IP.IsValid() {
		ip = &in.IP
	}
	// Best effort: failing to record an attempt must not turn a wrong password
	// into a server error, which would itself distinguish the two cases. The
	// context outlives a cancelled request for the same reason: an attempt
	// that goes unrecorded is a guess that went uncounted.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = a.db.Unscoped(recordCtx, func(tx pgx.Tx) error {
		return dbgen.New(tx).RecordLoginAttempt(recordCtx, dbgen.RecordLoginAttemptParams{
			Column1:   in.Email,
			Ip:        ip,
			Succeeded: ok,
		})
	})
}

// Session is an authenticated caller.
type Session struct {
	User         dbgen.User
	TokenHash    []byte
	MFASatisfied bool
	APIToken     bool
	Scopes       []string

	// MustChangePassword freezes the account to the password-change route.
	// Set when a generated bootstrap password is still in place, which is a
	// password that has been written to a log in full.
	MustChangePassword bool
}

func (s Session) Allows(scope string) bool {
	if !s.APIToken {
		return true
	}
	// A token stored with no scopes predates them being required. It reads as
	// read and write rather than as everything: the admin scope covers the
	// routes that change who can get in, and a token minted before anyone
	// chose that was never a deliberate grant of it.
	if len(s.Scopes) == 0 {
		return scope == TokenScopeRead || scope == TokenScopeWrite
	}
	for _, candidate := range s.Scopes {
		if candidate == TokenScopeAdmin || candidate == scope ||
			(candidate == TokenScopeWrite && scope == TokenScopeRead) {
			return true
		}
	}
	return false
}

// Authenticate resolves a session cookie.
func (a *Accounts) Authenticate(ctx context.Context, secret string) (Session, error) {
	hash := auth.HashToken(secret)
	var out Session
	var idle bool

	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Expiry is written from the service clock, so it is read against
		// the same clock rather than the database's now().
		row, err := q.GetSession(ctx, dbgen.GetSessionParams{
			TokenHash: hash,
			Now:       pgtype.Timestamptz{Time: a.clock.Now(), Valid: true},
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionInvalid
		}
		if err != nil {
			return err
		}

		// A session left open on a shared machine should not last a month.
		if auth.SessionIdle(row.Session.LastSeenAt.Time, a.clock.Now()) {
			idle = true
			return nil
		}
		// In a savepoint: stamping the last-seen time is bookkeeping, and a
		// failure must not reject a session that is perfectly valid.
		_ = attempt(ctx, tx, func(q *dbgen.Queries) error {
			return q.TouchSession(ctx, hash)
		})

		out = Session{
			User:               row.User,
			TokenHash:          hash,
			MFASatisfied:       row.Session.MfaSatisfied,
			MustChangePassword: row.MustChange,
		}
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	// Revoked in its own transaction, because the one above has to commit for
	// the revocation to stick: returning the error from inside it would roll
	// the revocation back and leave the row to be re-examined on every
	// request from here on.
	if idle {
		if err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
			return dbgen.New(tx).RevokeSession(ctx, hash)
		}); err != nil {
			return Session{}, err
		}
		return Session{}, ErrSessionInvalid
	}
	return out, nil
}

// Logout revokes one session.
func (a *Accounts) Logout(ctx context.Context, secret string) error {
	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).RevokeSession(ctx, auth.HashToken(secret))
	})
}

// LogoutEverywhere revokes every session for a user, for the "sign out all
// devices" control and after a password change.
func (a *Accounts) LogoutEverywhere(ctx context.Context, userID uuid.UUID) error {
	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).RevokeUserSessions(ctx, userID)
	})
}

// resetCredentials revokes every way into an account.
//
// For an account whose address was never confirmed, at the moment somebody
// else proves they hold that address. Whoever created the account may have
// kept a session, a token, a passkey, or a linked identity, and the prover
// must not share the account with them.
//
// The epoch moves so that a sign-in already past its credential check cannot
// open a session afterwards.
func resetCredentials(ctx context.Context, q *dbgen.Queries, userID uuid.UUID) error {
	if err := q.LockUser(ctx, userID); err != nil {
		return err
	}
	for _, revoke := range []func(context.Context, uuid.UUID) error{
		q.RevokeUserSessions,
		q.RevokeUserAPITokens,
		q.DeleteUserWebAuthnCredentials,
		q.DeleteRecoveryCodes,
		q.DeleteTOTPSecret,
		q.DeleteCredentials,
		q.DeleteUserOIDCIdentities,
		q.BumpCredentialEpoch,
	} {
		if err := revoke(ctx, userID); err != nil {
			return err
		}
	}
	return nil
}

// requireEpoch locks the account and confirms that its credentials have not
// been revoked since user was read, which is when the request authenticated.
// A request that was already in flight must not add a credential to an
// account that has just been taken from whoever sent it.
func requireEpoch(ctx context.Context, q *dbgen.Queries, user dbgen.User) (dbgen.User, error) {
	if err := q.LockUser(ctx, user.ID); err != nil {
		return dbgen.User{}, err
	}
	current, err := q.GetUserByID(ctx, user.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return dbgen.User{}, ErrSessionInvalid
	}
	if err != nil {
		return dbgen.User{}, err
	}
	if current.CredentialEpoch != user.CredentialEpoch {
		return dbgen.User{}, ErrSessionInvalid
	}
	return current, nil
}

// PasswordMustChange reports whether the account is holding a password it was
// told to replace, which is how a generated bootstrap password is retired.
//
// Read only where it is acted on rather than carried on every Session: it is
// one row, and loading it per request would cost a query on every call to
// authenticate a token that can never be subject to it.
func (a *Accounts) PasswordMustChange(ctx context.Context, userID uuid.UUID) bool {
	var must bool
	_ = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		creds, err := dbgen.New(tx).GetCredentials(ctx, userID)
		if err != nil {
			return err
		}
		must = creds.MustChange
		return nil
	})
	return must
}

// ChangePassword replaces a signed-in user's own password.
//
// The emailed reset was the only way to set a new password, which leaves an
// account whose password is known but whose mailbox is not reachable with no
// way out. A forced change after a generated bootstrap password is exactly
// that case.
func (a *Accounts) ChangePassword(ctx context.Context, sess Session, current, next string) error {
	if len([]rune(next)) < MinPasswordLength {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, MinPasswordLength)
	}

	hash, err := auth.HashPassword(next)
	if err != nil {
		return err
	}

	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := requireEpoch(ctx, q, sess.User); err != nil {
			return err
		}

		creds, err := q.GetCredentials(ctx, sess.User.ID)
		if err != nil {
			// An account that has only ever signed in through SSO or a passkey
			// has no password to confirm, and none can be set here: the reset
			// flow proves the mailbox, which is what would authorize it.
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrBadCredentials
			}
			return err
		}
		if err := auth.VerifyPassword(creds.PasswordHash, current); err != nil {
			return ErrBadCredentials
		}

		if err := q.SetPassword(ctx, dbgen.SetPasswordParams{
			UserID: sess.User.ID, PasswordHash: hash, MustChange: false,
		}); err != nil {
			return err
		}

		// Every other device, but not this one: a forced change that signs the
		// user out at the moment they complete it reads as a failure.
		return q.RevokeUserSessionsExcept(ctx, dbgen.RevokeUserSessionsExceptParams{
			UserID: sess.User.ID, TokenHash: sess.TokenHash,
		})
	})
}

// uniqueViolationCode is SQLSTATE 23505.
const uniqueViolationCode = "23505"

func isUniqueViolation(err error) bool {
	// Read off the driver's error rather than matched in its message, which is
	// a formatting detail and carries whatever text the server was configured
	// to produce.
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode
}

// truncate bounds a string for a text column.
//
// Cut on a rune boundary: Postgres rejects an invalid byte sequence outright,
// so slicing through a multi-byte character turns a long User-Agent header
// into a failed login rather than a shortened record.
func truncate(s string, n int) *string {
	if s == "" {
		return nil
	}
	if len(s) > n {
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	if s == "" {
		return nil
	}
	return &s
}

func intervalOf(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: int64(d / time.Microsecond), Valid: true}
}

// TOTPEnrolment is a pending second-factor setup.
type TOTPEnrolment struct {
	Secret string
	URI    string
	// QR is the URI as a scannable PNG data URI. Typing a base32 seed into a
	// phone is where enrolment goes wrong, so the code is the primary path and
	// the seed is the fallback.
	QR string
}

// BeginTOTP generates a secret and stores it unconfirmed.
//
// It stays unconfirmed until the user proves they can produce a code. Marking
// it active on generation would lock out anyone whose authenticator failed to
// save the secret.
func (a *Accounts) BeginTOTP(ctx context.Context, user dbgen.User) (TOTPEnrolment, error) {
	enrol, err := auth.NewTOTPSecret(a.issuer, user.Email)
	if err != nil {
		return TOTPEnrolment{}, err
	}

	// The user id is the associated data, so a seed lifted from one row cannot
	// be pasted into another and still decrypt.
	sealed, err := a.cipher.Encrypt([]byte(enrol.Secret), user.ID[:])
	if err != nil {
		return TOTPEnrolment{}, err
	}

	err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := requireEpoch(ctx, q, user); err != nil {
			return err
		}
		_, err := q.UpsertTOTPSecret(ctx, dbgen.UpsertTOTPSecretParams{
			UserID: user.ID, Secret: sealed,
		})
		return err
	})
	if err != nil {
		return TOTPEnrolment{}, err
	}

	qr, err := auth.TOTPQRCode(enrol.URI)
	if err != nil {
		return TOTPEnrolment{}, err
	}
	return TOTPEnrolment{Secret: enrol.Secret, URI: enrol.URI, QR: qr}, nil
}

// recoveryCodeCount is how many are issued at once. Ten is enough to keep a
// printed copy useful for years without making the set tedious to store.
const recoveryCodeCount = 10

const emailCodeMaxAttempts int16 = 5

// A wrong second-factor code is counted on the account. Five inside the window
// refuse every further code until the window has passed.
const (
	secondFactorMaxFailures   int32 = 5
	secondFactorFailureWindow       = 15 * time.Minute
)

// issueRecoveryCodes replaces the account's set and returns the new one.
//
// Replaces rather than adds: the point of regenerating is that the old set may
// be in someone else's hands, and leaving it usable would defeat that.
func issueRecoveryCodes(ctx context.Context, q *dbgen.Queries, userID uuid.UUID) ([]string, error) {
	if err := q.LockUser(ctx, userID); err != nil {
		return nil, err
	}
	if err := q.DeleteRecoveryCodes(ctx, userID); err != nil {
		return nil, err
	}
	codes := make([]string, 0, recoveryCodeCount)
	for range recoveryCodeCount {
		plain, hash, err := auth.RecoveryCode()
		if err != nil {
			return nil, err
		}
		if err := q.CreateRecoveryCode(ctx, dbgen.CreateRecoveryCodeParams{
			UserID: userID, CodeHash: hash,
		}); err != nil {
			return nil, err
		}
		codes = append(codes, plain)
	}
	return codes, nil
}

// TOTPStatus is what the settings screen needs to show the real state.
//
// Without it the screen can only offer to set up an enrolment that may already
// exist, which reads as the setup having failed.
type TOTPStatus struct {
	Enabled     bool       `json:"enabled"`
	ConfirmedAt *time.Time `json:"confirmed_at"`
	// RecoveryCodesRemaining counts the unused ones, so the screen can prompt
	// for a fresh set before somebody runs out.
	RecoveryCodesRemaining int64 `json:"recovery_codes_remaining"`
	// EmailBackup is the account's own choice about the emailed fallback,
	// independent of whether the instance can send mail at all.
	EmailBackup bool `json:"email_backup"`
}

// TOTPState reports whether two-factor authentication is on for an account.
func (a *Accounts) TOTPState(ctx context.Context, userID uuid.UUID) (TOTPStatus, error) {
	var out TOTPStatus
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		user, err := q.GetUserByID(ctx, userID)
		if err != nil {
			return err
		}
		out.EmailBackup = user.EmailSecondFactor

		row, err := q.GetTOTPSecret(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// A row with no confirmation is an enrolment somebody started and
		// abandoned. It is not protecting the account, so it does not count as
		// on: reporting otherwise would offer "turn off" for something that
		// was never turned on.
		if !row.ConfirmedAt.Valid {
			return nil
		}
		out.Enabled = true
		confirmed := row.ConfirmedAt.Time
		out.ConfirmedAt = &confirmed

		out.RecoveryCodesRemaining, err = q.CountRecoveryCodes(ctx, userID)
		return err
	})
	return out, err
}

// ErrEmailFactorDisabled reports an emailed code asked for by an account that
// has turned the fallback off.
var ErrEmailFactorDisabled = errors.New("this account does not accept a code by email")

// SetEmailSecondFactor turns the emailed fallback on or off for an account.
//
// Turning it off retires any code already in flight. Leaving one live would
// mean the setting took effect on the next sign-in rather than this one, which
// is not what somebody switching it off is asking for.
func (a *Accounts) SetEmailSecondFactor(ctx context.Context, userID uuid.UUID, enabled bool) error {
	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}

		if err := q.SetEmailSecondFactor(ctx, dbgen.SetEmailSecondFactorParams{
			ID: userID, EmailSecondFactor: enabled,
		}); err != nil {
			return err
		}
		if enabled {
			return nil
		}
		_, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &userID, Purpose: dbgen.TokenPurposeSecondFactor,
		})
		return err
	})
}

// RegenerateRecoveryCodes issues a fresh set and invalidates the old one.
//
// Needed because the codes are shown once: somebody who loses the set, or
// leaves the page before saving it, otherwise has no way back to a usable one.
func (a *Accounts) RegenerateRecoveryCodes(ctx context.Context, userID uuid.UUID) ([]string, error) {
	var codes []string
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}

		row, err := q.GetTOTPSecret(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !row.ConfirmedAt.Valid) {
			return ErrTOTPNotEnrolled
		}
		if err != nil {
			return err
		}
		codes, err = issueRecoveryCodes(ctx, q, userID)
		return err
	})
	return codes, err
}

// ConfirmTOTP activates a pending enrolment and returns the recovery codes.
//
// The codes are shown once. Only their hashes are kept, so a lost set cannot
// be recovered and has to be regenerated.
func (a *Accounts) ConfirmTOTP(ctx context.Context, user dbgen.User, code string) ([]string, error) {
	var codes []string

	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := requireEpoch(ctx, q, user); err != nil {
			return err
		}

		row, err := q.GetTOTPSecret(ctx, user.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no enrolment in progress", ErrTOTPNotEnrolled)
		}
		if err != nil {
			return err
		}

		secret, err := a.cipher.Decrypt(row.Secret, user.ID[:])
		if err != nil {
			return err
		}

		var last int64
		if row.LastUsedStep != nil {
			last = *row.LastUsedStep
		}
		step, err := auth.VerifyTOTP(string(secret), code, a.clock.Now(), last)
		if err != nil {
			return err
		}

		if err := q.ConfirmTOTP(ctx, dbgen.ConfirmTOTPParams{
			UserID: user.ID, LastUsedStep: &step,
		}); err != nil {
			return err
		}

		codes, err = issueRecoveryCodes(ctx, q, user.ID)
		return err
	})
	return codes, err
}

// ErrTOTPNotEnrolled reports a second-factor step for an account with none.
var ErrTOTPNotEnrolled = errors.New("two-factor authentication is not set up")

// ErrEmailCodeExhausted reports a live emailed code that has taken its full
// budget of failed attempts. Waiting does not help, so it is separate from a
// throttle: the account needs a fresh code. The authenticator and recovery
// codes still work, because both are checked before this point.
var ErrEmailCodeExhausted = errors.New("that emailed code has been used up")

// VerifySecondFactor completes a half-authenticated session.
//
// One entry point for three kinds of code, because from the screen's point of
// view they are one thing: something you type to finish signing in. Trying
// them in turn rather than asking which is which means somebody who has fallen
// back to a recovery code or an emailed one does not first have to tell the
// interface what they are about to paste.
func (a *Accounts) VerifySecondFactor(ctx context.Context, sessionSecret string, user dbgen.User, code string) error {
	var verificationErr error
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, user.ID); err != nil {
			return err
		}

		row, err := q.GetTOTPSecret(ctx, user.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTOTPNotEnrolled
		}
		if err != nil {
			return err
		}

		// Counted apart from the login throttle: this budget is spent only by
		// somebody who already has the password, so wrong passwords from a
		// stranger cannot lock the owner out of their second factor.
		now := a.clock.Now()
		locked := row.FailedAttempts >= secondFactorMaxFailures &&
			now.Sub(row.LastFailedAt.Time) < secondFactorFailureWindow

		verificationErr, err = a.checkSecondFactor(ctx, q, sessionSecret, user, row, code, locked)
		if err != nil {
			return err
		}
		switch {
		case verificationErr == nil:
			return q.ResetTOTPFailures(ctx, user.ID)
		case locked:
			// Not counted: a refused attempt that extended the lockout would
			// let whoever is guessing keep the owner out for as long as they
			// cared to.
			return nil
		default:
			// The failure is carried out in verificationErr and the
			// transaction returns nil, so the count commits.
			return q.RecordTOTPFailure(ctx, dbgen.RecordTOTPFailureParams{
				UserID:      user.ID,
				Now:         pgtype.Timestamptz{Time: now, Valid: true},
				WindowStart: pgtype.Timestamptz{Time: now.Add(-secondFactorFailureWindow), Valid: true},
			})
		}
	})
	if err != nil {
		return err
	}
	return verificationErr
}

// checkSecondFactor tries a code as an app code, a recovery code, and an
// emailed code, in that order. wrongCode reports a code that matched nothing;
// err is a failure of the check itself.
//
// locked skips the app code, which is the one kind short enough to guess. A
// recovery code is not, and an emailed code has its own budget, so both stay
// open as the way back in for an owner whose account somebody else locked.
func (a *Accounts) checkSecondFactor(
	ctx context.Context, q *dbgen.Queries, sessionSecret string,
	user dbgen.User, row dbgen.TotpSecret, code string, locked bool,
) (wrongCode, err error) {
	secret, err := a.cipher.Decrypt(row.Secret, user.ID[:])
	if err != nil {
		return nil, err
	}
	var last int64
	if row.LastUsedStep != nil {
		last = *row.LastUsedStep
	}

	totpErr := auth.ErrThrottled
	if !locked {
		var step int64
		step, totpErr = auth.VerifyTOTP(string(secret), code, a.clock.Now(), last)
		if totpErr == nil {
			if err := q.RecordTOTPStep(ctx, dbgen.RecordTOTPStepParams{
				UserID: user.ID, LastUsedStep: &step,
			}); err != nil {
				return nil, err
			}
			return nil, q.SatisfySessionMFA(ctx, auth.HashToken(sessionSecret))
		}
	}

	// Fall back to a recovery code. Each is single use: the update only
	// matches a row that has not been consumed.
	n, err := q.ConsumeRecoveryCode(ctx, dbgen.ConsumeRecoveryCodeParams{
		UserID:   user.ID,
		CodeHash: auth.HashToken(auth.NormalizeRecoveryCode(code)),
	})
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, q.SatisfySessionMFA(ctx, auth.HashToken(sessionSecret))
	}

	// Then an emailed code, for somebody who has neither their
	// authenticator nor their recovery codes to hand. Fetched by account
	// because it is stored under a salted password hash, which cannot be
	// its own lookup key.
	emailed, err := q.GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
		UserID: &user.ID, Purpose: dbgen.TokenPurposeSecondFactor,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return totpErr, nil
	}
	if err != nil {
		return nil, err
	}
	// Every value that reaches here is a guess at the emailed code, so
	// every one costs an attempt, including a mistyped app code. Both are
	// six digits in the same box, so nothing can tell them apart, and
	// exempting the ones that look like a failed app code would leave the
	// million-guess space with no bound at all.
	//
	// The cost is that fumbling the authenticator spends the emailed code.
	// A distinct error rather than a bare throttle, because the way out is
	// to send a new code, not to wait.
	if emailed.Attempts >= emailCodeMaxAttempts {
		return ErrEmailCodeExhausted, nil
	}
	if err := q.IncrementAuthTokenAttempts(ctx, emailed.TokenHash); err != nil {
		return nil, err
	}
	if err := auth.VerifyPassword(string(emailed.TokenHash), strings.TrimSpace(code)); err != nil {
		return totpErr, nil
	}
	// Consuming in the same transaction is what makes it single use: a
	// second attempt with the same code matches nothing.
	if _, err := q.ConsumeAuthToken(ctx, emailed.TokenHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return totpErr, nil
		}
		return nil, err
	}
	return nil, q.SatisfySessionMFA(ctx, auth.HashToken(sessionSecret))
}

// DisableTOTP removes the second factor and its recovery codes.
func (a *Accounts) DisableTOTP(ctx context.Context, userID uuid.UUID) error {
	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}
		if err := q.DeleteRecoveryCodes(ctx, userID); err != nil {
			return err
		}
		if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &userID, Purpose: dbgen.TokenPurposeSecondFactor,
		}); err != nil {
			return err
		}
		return q.DeleteTOTPSecret(ctx, userID)
	})
}

// APIToken is a newly issued token. The secret is returned once.
type APIToken struct {
	ID     uuid.UUID
	Name   string
	Secret string
}

// CreateAPIToken issues a token for scripts and add-ons.
//
// The secret is shown once and only its hash is stored, so a lost token is
// revoked and replaced rather than recovered. The clear prefix exists so a
// token can be listed and revoked without the server being able to reproduce
// it, and so a leaked token can be traced to the one that leaked.
func (a *Accounts) CreateAPIToken(
	ctx context.Context, user dbgen.User, name string, scopes []string, expires time.Time,
) (APIToken, error) {
	if strings.TrimSpace(name) == "" {
		name = "API token"
	}
	var err error
	name, err = requiredText(name, "name", 100)
	if err != nil {
		return APIToken{}, err
	}
	secret, lookup, hash, err := auth.NewAPIToken()
	if err != nil {
		return APIToken{}, err
	}
	seen := make(map[string]struct{}, len(scopes))
	normalized := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.TrimSpace(strings.ToLower(scope))
		switch scope {
		case TokenScopeRead, TokenScopeWrite, TokenScopeAdmin:
		default:
			return APIToken{}, fmt.Errorf("%w: unsupported API token scope %q", ErrInvalidInput, scope)
		}
		if _, ok := seen[scope]; !ok {
			seen[scope] = struct{}{}
			normalized = append(normalized, scope)
		}
	}
	if len(normalized) == 0 {
		// Checked here as well as at the handler: an unscoped token used to
		// mean full access, and the shape that produced one must not survive
		// anywhere. sqlc always sends the column, so a table default would
		// not catch it either.
		return APIToken{}, fmt.Errorf(
			"%w: name at least one of %s, %s, or %s",
			ErrInvalidInput, TokenScopeRead, TokenScopeWrite, TokenScopeAdmin)
	}
	scopes = normalized

	var expiry pgtype.Timestamptz
	if !expires.IsZero() {
		expiry = pgtype.Timestamptz{Time: expires, Valid: true}
	}

	var row dbgen.ApiToken
	err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := requireEpoch(ctx, q, user); err != nil {
			return err
		}
		var err error
		row, err = q.CreateAPIToken(ctx, dbgen.CreateAPITokenParams{
			UserID: user.ID, Name: name, Prefix: lookup,
			TokenHash: hash, Scopes: scopes, ExpiresAt: expiry,
		})
		return err
	})
	if err != nil {
		return APIToken{}, err
	}
	return APIToken{ID: row.ID, Name: row.Name, Secret: secret}, nil
}

// AuthenticateAPIToken resolves a presented token.
func (a *Accounts) AuthenticateAPIToken(ctx context.Context, presented string) (Session, error) {
	lookup, err := auth.SplitAPIToken(presented)
	if err != nil {
		return Session{}, ErrSessionInvalid
	}

	var out Session
	err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		row, err := q.GetAPITokenByPrefix(ctx, dbgen.GetAPITokenByPrefixParams{
			Prefix: lookup,
			Now:    pgtype.Timestamptz{Time: a.clock.Now(), Valid: true},
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionInvalid
		}
		if err != nil {
			return err
		}
		// The prefix only narrows the row. The full secret is what
		// authenticates, compared in constant time.
		if !auth.EqualTokens(row.ApiToken.TokenHash, auth.HashToken(presented)) {
			return ErrSessionInvalid
		}

		if err := q.TouchAPIToken(ctx, row.ApiToken.ID); err != nil {
			return err
		}
		out = Session{
			User:               row.User,
			APIToken:           true,
			Scopes:             row.ApiToken.Scopes,
			MustChangePassword: row.MustChange,
			// A token is a credential in its own right, so it carries no
			// second-factor obligation: there is no browser to prompt.
			MFASatisfied: true,
		}
		return nil
	})
	return out, err
}

// ListAPITokens returns a user's tokens, without their secrets.
func (a *Accounts) ListAPITokens(ctx context.Context, userID uuid.UUID) ([]dbgen.ApiToken, error) {
	var out []dbgen.ApiToken
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListAPITokens(ctx, userID)
		return err
	})
	return out, err
}

// RevokeAPIToken withdraws a token.
func (a *Accounts) RevokeAPIToken(ctx context.Context, userID, tokenID uuid.UUID) error {
	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).RevokeAPIToken(ctx, dbgen.RevokeAPITokenParams{
			UserID: userID, ID: tokenID,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// LinkOIDC finds or creates the account behind a verified identity token.
//
// Linking is keyed on issuer and subject, not on the email address: a subject
// is stable where an address is not, so somebody who changes their email keeps
// their account rather than silently getting a second one.
//
// An unverified address is refused outright. Matching an existing local
// account on one would let anyone who can set their own email at the provider
// take that account over.
//
// allowSignup false means an identity with no account here is turned away
// rather than given one, which is what a private instance wants: the provider
// may have far more users than this Upkeepd should.
// The bool reports whether the account was created by this call rather than
// found. The caller needs it because an invitation is what authorized a new
// account, and a new account whose invitation then fails to apply is left
// outside the household it was invited to.
func (a *Accounts) LinkOIDC(
	ctx context.Context, claims auth.Claims, allowSignup bool,
	policy config.Access, invite string,
) (dbgen.User, bool, error) {
	var user dbgen.User
	var created bool

	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Already linked: the ordinary case, and the cheapest.
		identity := dbgen.GetOIDCIdentityParams{Issuer: claims.Issuer, Subject: claims.Subject}
		if row, err := q.GetOIDCIdentity(ctx, identity); err == nil {
			// Read again under the account's lock. A credential reset deletes
			// the identity under the same lock, and a sign-in that read it
			// just before must not put it back.
			if err := q.LockUser(ctx, row.User.ID); err != nil {
				return err
			}
			row, err = q.GetOIDCIdentity(ctx, identity)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSessionInvalid
			}
			if err != nil {
				return err
			}
			user = row.User
			n, err := q.TouchOIDCIdentity(ctx, dbgen.TouchOIDCIdentityParams{
				UserID: user.ID, Issuer: claims.Issuer,
				Subject: claims.Subject, Email: strPtr(claims.Email),
			})
			if err == nil && n == 0 {
				return ErrSessionInvalid
			}
			return err
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if claims.Email == "" || !claims.EmailIsVerified() {
			return auth.ErrEmailUnverified
		}

		// A local account with the same verified address is the same person.
		existing, err := q.GetUserByEmail(ctx, claims.Email)
		switch {
		case err == nil:
			// The address is what the provider vouched for, so the account
			// must still hold it once the row is locked. Without a mail relay
			// an address changes at once, and a change between the read above
			// and the lock would have this claim confirm a different address.
			if err := q.LockUser(ctx, existing.ID); err != nil {
				return err
			}
			existing, err = q.GetUserByID(ctx, existing.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrSessionInvalid
			}
			if err != nil {
				return err
			}
			if !strings.EqualFold(strings.TrimSpace(existing.Email), strings.TrimSpace(claims.Email)) {
				return ErrSessionInvalid
			}
			if existing.DisabledAt.Valid {
				return ErrBadCredentials
			}
			user = existing
			// Nobody has proved this address for the local account, so
			// whoever set it may not be the person the provider just vouched
			// for. Their credentials go before the identity is linked.
			if !existing.EmailVerifiedAt.Valid {
				if err := resetCredentials(ctx, q, existing.ID); err != nil {
					return err
				}
				if err := q.MarkEmailVerified(ctx, existing.ID); err != nil {
					return err
				}
				if user, err = q.GetUserByID(ctx, existing.ID); err != nil {
					return err
				}
			}
		case errors.Is(err, pgx.ErrNoRows):
			if !allowSignup {
				return ErrSSOSignupClosed
			}
			if isReservedEmail(a.configuredEmail, claims.Email) {
				return ErrEmailReserved
			}
			if err := a.signupAllowed(ctx, policy, invite, claims.Email); err != nil {
				return err
			}
			// The provider asserted the address and that assertion was just
			// verified, so there is nothing left for a confirmation mail to
			// establish.
			user, err = q.CreateUser(ctx, dbgen.CreateUserParams{
				Email: claims.Email, DisplayName: claims.DisplayName(),
				IsAdmin: false, EmailVerified: true,
			})
			if err != nil {
				return fmt.Errorf("create user from sso: %w", err)
			}
			created = true
		default:
			return err
		}

		_, err = q.LinkOIDCIdentity(ctx, dbgen.LinkOIDCIdentityParams{
			UserID: user.ID, Issuer: claims.Issuer,
			Subject: claims.Subject, Email: strPtr(claims.Email),
		})
		return err
	})
	return user, created, err
}

// signupAllowed decides whether an unrecognized identity may become an account.
//
// The invitation is only checked here, never consumed: the callback accepts it
// through AcceptInvite once there is a session to accept it as. Consuming it
// in both places would leave the new account with no household and a warning
// in the log.
func (a *Accounts) signupAllowed(
	ctx context.Context, policy config.Access, invite, email string,
) error {
	switch policy.Registration {
	case config.RegistrationClosed:
		return ErrRegistrationClosed
	case config.RegistrationInvite:
	default:
		return nil
	}

	if invite == "" {
		return ErrRegistrationNeedsInvite
	}

	var row dbgen.AuthToken
	if err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetAuthToken(ctx, auth.HashToken(invite))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		return err
	}); err != nil {
		return err
	}
	if !validInvite(row, a.clock.Now()) {
		return ErrInviteInvalid
	}
	// The provider asserted this address and the assertion was just verified,
	// so matching it against the invitation is meaningful.
	if !strings.EqualFold(strings.TrimSpace(*row.Email), strings.TrimSpace(email)) {
		return ErrWrongRecipient
	}
	return nil
}

// StartSession opens a session for an already authenticated user, used by the
// SSO and passkey paths where no password was involved.
//
// user must be the row read when the credential was verified. Its epoch is
// what the insert is conditional on, so ErrSessionInvalid means the account's
// credentials were revoked in between.
func (a *Accounts) StartSession(ctx context.Context, user dbgen.User, ip netip.Addr, userAgent string) (LoginResult, error) {
	secret, hash, err := auth.NewToken()
	if err != nil {
		return LoginResult{}, err
	}
	expires := auth.SessionExpiry(a.clock.Now())

	var addr *netip.Addr
	if ip.IsValid() {
		addr = &ip
	}

	err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateSession(ctx, dbgen.CreateSessionParams{
			TokenHash: hash,
			UserID:    user.ID,
			ExpiresAt: pgtype.Timestamptz{Time: expires, Valid: true},
			UserAgent: truncate(userAgent, 400),
			Ip:        addr,
			// The provider already performed whatever second factor it
			// requires, so demanding another here would be theatre.
			MfaSatisfied: true,

			CredentialEpoch: user.CredentialEpoch,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSessionInvalid
		}
		return err
	})
	if err != nil {
		return LoginResult{}, err
	}
	return LoginResult{User: user, SessionSecret: secret, ExpiresAt: expires}, nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
