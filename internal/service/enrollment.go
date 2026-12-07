package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// How long each kind of emailed link stays usable. An invite is a social
// arrangement and can wait a week; a password reset is a live security
// operation and should not.
const (
	InviteLifetime        = 7 * 24 * time.Hour
	PasswordResetLifetime = 2 * time.Hour
	VerifyEmailLifetime   = 24 * time.Hour

	// SecondFactorCodeLifetime is short because the code is only six digits.
	// Its strength is not the code, it is the narrow window plus the password
	// already behind it.
	SecondFactorCodeLifetime = 10 * time.Minute

	// SecondFactorResendInterval stops the endpoint being used to flood
	// somebody's inbox, and stops a fresh code being issued so often that the
	// window it lives in never closes.
	SecondFactorResendInterval = 60 * time.Second

	// LinkResendInterval is how long a password reset or a confirmation link
	// stands before the same account can be sent another.
	LinkResendInterval = 2 * time.Minute

	// MaxLiveInvites bounds the invitations one household can have
	// outstanding, and so the mail one household admin can cause.
	MaxLiveInvites = 20

	// maxPendingResets bounds the password resets in flight. A request past
	// it is dropped, whatever address it names.
	maxPendingResets = 8

	passwordResetTimeout = 30 * time.Second
)

var (
	// ErrInviteInvalid covers expired, consumed, and never-existed alike. A
	// caller cannot tell which, on purpose.
	ErrInviteInvalid  = errors.New("that invitation link is not valid any more")
	ErrAlreadyMember  = errors.New("that person is already in this household")
	ErrWrongRecipient = errors.New("that invitation was sent to a different email address")

	// ErrWrongAccount refuses a confirmation link followed while signed in to
	// an account other than the one that asked for it.
	ErrWrongAccount = errors.New("that link belongs to a different account")

	// ErrCodeJustSent asks the caller to wait rather than sending again.
	ErrCodeJustSent = errors.New("a code was just sent")

	// ErrLinkJustSent is the same answer for a confirmation link.
	ErrLinkJustSent = errors.New("a link was just sent")
)

// Enrollment owns the flows that arrive by email: household invites, password
// resets, and address verification.
type Enrollment struct {
	db      *store.Pool
	mailer  *mail.Sender
	clock   domain.Clock
	baseURL string
	// configuredEmail is the normalized UPKEEPD_ADMIN_EMAIL, or empty.
	configuredEmail string

	// Password resets run after their request has been answered. background
	// is their parent context, and Close cancels it and waits for them.
	background context.Context
	cancel     context.CancelFunc
	resets     chan struct{}
	mu         sync.Mutex
	closed     bool
	inFlight   sync.WaitGroup
}

// WithConfiguredAdmin reserves the address the deployment names as its
// administrator, so no pending address change can be confirmed into it.
func (e *Enrollment) WithConfiguredAdmin(email string) (*Enrollment, error) {
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return nil, fmt.Errorf("configured administrator: %w", err)
	}
	e.configuredEmail = normalized
	return e, nil
}

// NewEnrollment builds the service.
func NewEnrollment(db *store.Pool, mailer *mail.Sender, clock domain.Clock, baseURL string) *Enrollment {
	if clock == nil {
		clock = domain.SystemClock()
	}
	background, cancel := context.WithCancel(context.Background())
	return &Enrollment{
		db: db, mailer: mailer, clock: clock, baseURL: strings.TrimSuffix(baseURL, "/"),
		background: background, cancel: cancel,
		resets: make(chan struct{}, maxPendingResets),
	}
}

// Close stops the password resets still in flight and waits for them.
func (e *Enrollment) Close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.cancel()
	e.inFlight.Wait()
}

// MailConfigured reports whether these flows are available at all.
func (e *Enrollment) MailConfigured() bool { return e.mailer.Configured() }

func (e *Enrollment) requireMail() error {
	if !e.mailer.Configured() {
		// Returned unwrapped so it maps to its own status. Wrapping it as
		// invalid input would blame the caller for the operator not having
		// configured a relay.
		return mail.ErrNotConfigured
	}
	return nil
}

func (e *Enrollment) link(path, secret string) string {
	return fmt.Sprintf("%s/%s#token=%s", e.baseURL, strings.TrimPrefix(path, "/"), secret)
}

// Invite issues an invitation to one email address for one household.
//
// The token names the household and the role, and may precede the account
// existing: someone with no Upkeepd account follows the link, registers, and
// lands inside the household in one pass.
func (e *Enrollment) Invite(
	ctx context.Context, householdID uuid.UUID, inviter dbgen.User, email string, role dbgen.MemberRole,
) (dbgen.AuthToken, error) {
	if err := e.requireMail(); err != nil {
		return dbgen.AuthToken{}, err
	}
	email, err := NormalizeEmail(email)
	if err != nil {
		return dbgen.AuthToken{}, err
	}
	email = strings.ToLower(email)
	switch role {
	case dbgen.MemberRoleOwner, dbgen.MemberRoleAdmin, dbgen.MemberRoleMember:
	default:
		return dbgen.AuthToken{}, badInput("role must be owner, admin, or member")
	}

	secret, hash, err := auth.NewToken()
	if err != nil {
		return dbgen.AuthToken{}, err
	}

	var (
		out    dbgen.AuthToken
		hhName string
	)
	// Household scope, not Unscoped: reading the household and its members
	// goes through the isolation policy, which admits nothing without one.
	// auth_tokens and users carry no policy, so both are reachable here too.
	err = e.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// An existing account already in the household gets a clear answer
		// rather than an invitation that would do nothing when followed.
		if existing, err := q.GetUserByEmail(ctx, email); err == nil {
			if _, err := q.GetMembership(ctx, dbgen.GetMembershipParams{
				HouseholdID: householdID, UserID: existing.ID,
			}); err == nil {
				return ErrAlreadyMember
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		hh, err := q.GetHousehold(ctx, householdID)
		if err != nil {
			return err
		}
		hhName = hh.Name

		// Locked so two invitations sent at once cannot both count one below
		// the limit.
		if err := q.LockHouseholdInvites(ctx, householdID.String()); err != nil {
			return err
		}
		live, err := q.CountLiveHouseholdInvites(ctx, &householdID)
		if err != nil {
			return err
		}
		if live >= MaxLiveInvites {
			return badInput(fmt.Sprintf(
				"this household already has %d invitations waiting. Revoke one, or wait for one to be accepted or to expire",
				MaxLiveInvites))
		}

		out, err = q.CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
			TokenHash:   hash,
			Purpose:     dbgen.TokenPurposeInvite,
			HouseholdID: &householdID,
			Email:       &email,
			Role:        &role,
			ExpiresAt:   pgtype.Timestamptz{Time: e.clock.Now().Add(InviteLifetime), Valid: true},
			CreatedBy:   &inviter.ID,
		})
		return err
	})
	if err != nil {
		return dbgen.AuthToken{}, err
	}

	msg := mail.Invite(hhName, inviter.DisplayName, e.link("invite", secret), int(InviteLifetime/(24*time.Hour)))
	msg.To = email
	if err := e.mailer.Send(ctx, msg); err != nil {
		return dbgen.AuthToken{}, fmt.Errorf("send invitation: %w", err)
	}
	return out, nil
}

// InvitePreview is what the sign-in screen shows before an invitation is
// accepted, so someone knows what they are joining before they register.
type InvitePreview struct {
	HouseholdName string           `json:"household_name"`
	Email         string           `json:"email"`
	Role          dbgen.MemberRole `json:"role"`
	// AccountExists tells the UI whether to ask for a password or offer sign-in.
	AccountExists bool `json:"account_exists"`
}

// PreviewInvite resolves a token without consuming it.
//
// Two transactions, because the token is what names the household: nothing
// can be scoped until it has been read, and auth_tokens carries no policy so
// reading it needs no scope.
func (e *Enrollment) PreviewInvite(ctx context.Context, secret string) (InvitePreview, error) {
	var row dbgen.AuthToken
	if err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetAuthToken(ctx, auth.HashToken(secret))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		return err
	}); err != nil {
		return InvitePreview{}, err
	}
	if !validInvite(row, e.clock.Now()) {
		return InvitePreview{}, ErrInviteInvalid
	}

	out := InvitePreview{Email: *row.Email, Role: *row.Role}
	err := e.db.InHousehold(ctx, *row.HouseholdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		hh, err := q.GetHousehold(ctx, *row.HouseholdID)
		if err != nil {
			return err
		}
		out.HouseholdName = hh.Name

		if _, err := q.GetUserByEmail(ctx, *row.Email); err == nil {
			out.AccountExists = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	return out, err
}

func validInvite(row dbgen.AuthToken, now time.Time) bool {
	return row.Purpose == dbgen.TokenPurposeInvite &&
		!row.ConsumedAt.Valid &&
		row.ExpiresAt.Time.After(now) &&
		row.HouseholdID != nil &&
		row.Email != nil &&
		row.Role != nil
}

// AcceptInvite consumes a token and adds the user to the household.
//
// The email on the token must match the account accepting it, so a forwarded
// invitation cannot be used to join under someone else's address.
func (e *Enrollment) AcceptInvite(ctx context.Context, secret string, user dbgen.User) (uuid.UUID, error) {
	hash := auth.HashToken(secret)

	var row dbgen.AuthToken
	if err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetAuthToken(ctx, hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		return err
	}); err != nil {
		return uuid.Nil, err
	}
	if !validInvite(row, e.clock.Now()) {
		return uuid.Nil, ErrInviteInvalid
	}
	if !strings.EqualFold(strings.TrimSpace(*row.Email), strings.TrimSpace(user.Email)) {
		return uuid.Nil, ErrWrongRecipient
	}

	householdID := *row.HouseholdID
	err := e.db.InHousehold(ctx, householdID, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Consuming in the same transaction as the membership insert is what
		// makes the token single-use. ConsumeAuthToken matches only an
		// unconsumed, unexpired row, so a second acceptance finds nothing and
		// rolls back with no membership added.
		if _, err := q.ConsumeAuthToken(ctx, hash); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInviteInvalid
			}
			return err
		}

		// Never an upsert: an invitation at a lower role, accepted by
		// somebody already in the household, must not demote them.
		if _, err := q.AddMemberIfAbsent(ctx, dbgen.AddMemberIfAbsentParams{
			HouseholdID: householdID,
			UserID:      user.ID,
			Role:        *row.Role,
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAlreadyMember
			}
			return err
		}

		// Following an emailed link proves the address, so verification is
		// implied and there is no reason to send a second message.
		if !user.EmailVerifiedAt.Valid {
			return q.MarkEmailVerified(ctx, user.ID)
		}
		return nil
	})
	return householdID, err
}

// ListInvites returns the outstanding invitations for a household.
func (e *Enrollment) ListInvites(ctx context.Context, householdID uuid.UUID) ([]dbgen.AuthToken, error) {
	var out []dbgen.AuthToken
	err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListHouseholdInvites(ctx, &householdID)
		return err
	})
	return out, err
}

// RevokeInvite withdraws an invitation that has not been accepted.
func (e *Enrollment) RevokeInvite(ctx context.Context, householdID uuid.UUID, tokenHash []byte) error {
	return e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		row, err := q.GetAuthToken(ctx, tokenHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Scoped by household so an admin of one cannot revoke another's.
		if row.HouseholdID == nil || *row.HouseholdID != householdID {
			return ErrNotFound
		}
		n, err := q.DeleteAuthToken(ctx, tokenHash)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// StartPasswordReset begins a password reset and returns before it has looked
// the address up.
//
// The lookup, the token, and the send take measurably longer for an address
// that has an account. Run inside the request, that difference tells a caller
// which addresses are registered, whatever the response says.
func (e *Enrollment) StartPasswordReset(log *slog.Logger, email string) error {
	if err := e.requireMail(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	select {
	case e.resets <- struct{}{}:
	default:
		log.Warn("password reset dropped: too many are in flight")
		return nil
	}
	e.inFlight.Add(1)
	go func() {
		defer e.inFlight.Done()
		defer func() { <-e.resets }()
		ctx, cancel := context.WithTimeout(e.background, passwordResetTimeout)
		defer cancel()
		if err := e.RequestPasswordReset(ctx, email); err != nil {
			log.Error("password reset failed", "error", err)
		}
	}()
	return nil
}

// RequestPasswordReset emails a reset link.
//
// It reports success whether or not the address exists. Saying "no such
// account" here turns the form into a way to enumerate who has one.
func (e *Enrollment) RequestPasswordReset(ctx context.Context, email string) error {
	if err := e.requireMail(); err != nil {
		return err
	}
	email = strings.TrimSpace(email)

	var (
		user   dbgen.User
		secret string
		hash   []byte
		found  bool
	)
	err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		u, err := q.GetUserByEmail(ctx, email)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// User row before tokens, the order every other writer of this
		// account's tokens takes.
		if err := q.LockUser(ctx, u.ID); err != nil {
			return err
		}
		u, err = q.GetUserByID(ctx, u.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if u.DisabledAt.Valid {
			return nil
		}

		// Anyone can ask for a reset in somebody else's name, so a repeat
		// sends nothing rather than filling that person's inbox.
		existing, err := q.GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
			UserID: &u.ID, Purpose: dbgen.TokenPurposePasswordReset,
		})
		if err == nil {
			if e.clock.Now().Sub(existing.CreatedAt.Time) < LinkResendInterval {
				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		user, found = u, true

		// One live reset per account: issuing a second should invalidate the
		// first, or a stolen older link stays usable.
		if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &u.ID, Purpose: dbgen.TokenPurposePasswordReset,
		}); err != nil {
			return err
		}

		secret, hash, err = auth.NewToken()
		if err != nil {
			return err
		}
		_, err = q.CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
			TokenHash: hash,
			Purpose:   dbgen.TokenPurposePasswordReset,
			UserID:    &u.ID,
			// The destination, so consuming the link can check that the account
			// still uses the mailbox this was sent to. Changing an address
			// deletes the reset tokens in flight, but that read and this write
			// are separate transactions: a reset requested while the change is
			// in progress survives it, and would open the account from an
			// address it no longer has.
			Email:     &u.Email,
			ExpiresAt: pgtype.Timestamptz{Time: e.clock.Now().Add(PasswordResetLifetime), Valid: true},
		})
		return err
	})
	if err != nil || !found {
		return err
	}

	msg := mail.PasswordReset(user.DisplayName, e.link("reset", secret), int(PasswordResetLifetime/time.Hour))
	msg.To = user.Email
	if err := e.mailer.Send(ctx, msg); err != nil {
		e.discardUnsent(ctx, user.ID, hash)
		return err
	}
	return nil
}

// discardUnsent withdraws a link whose message the relay did not take, so the
// resend interval does not hold back the next attempt for a link nobody got.
//
// A send that ended with its context is left alone: the relay may still have
// accepted the message.
func (e *Enrollment) discardUnsent(ctx context.Context, userID uuid.UUID, hash []byte) {
	if ctx.Err() != nil {
		return
	}
	_ = e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}
		_, err := q.DeleteAuthToken(ctx, hash)
		return err
	})
}

// ResetPassword consumes a reset token and sets a new password.
func (e *Enrollment) ResetPassword(ctx context.Context, secret, password string) error {
	if len([]rune(password)) < MinPasswordLength {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, MinPasswordLength)
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}

	return e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		row, err := q.ConsumeAuthToken(ctx, auth.HashToken(secret))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		if err != nil {
			return err
		}
		if row.Purpose != dbgen.TokenPurposePasswordReset || row.UserID == nil {
			return ErrInviteInvalid
		}

		// Held to the end, so a sign-in with the old password either commits
		// first and is revoked below, or waits and fails.
		if err := q.LockUser(ctx, *row.UserID); err != nil {
			return err
		}

		// Still the address the link was sent to, as on the verification path.
		// Identifying only the user would let a link sent to an old mailbox
		// open the account after the address moved.
		user, err := q.GetUserByID(ctx, *row.UserID)
		if err != nil {
			return err
		}
		if row.Email == nil || !strings.EqualFold(
			strings.TrimSpace(*row.Email), strings.TrimSpace(user.Email)) {
			return ErrInviteInvalid
		}

		// The link proves the mailbox. On an account whose address was never
		// confirmed that is the first proof anybody has given, so whoever set
		// the address up keeps nothing: every credential goes, not only the
		// password.
		if !user.EmailVerifiedAt.Valid {
			if err := resetCredentials(ctx, q, user.ID); err != nil {
				return err
			}
			if err := q.MarkEmailVerified(ctx, user.ID); err != nil {
				return err
			}
		} else {
			// Whoever asked for the reset may be locking someone else out, so
			// every existing session and API token goes with the old password.
			if err := q.RevokeUserSessions(ctx, user.ID); err != nil {
				return err
			}
			if err := q.RevokeUserAPITokens(ctx, user.ID); err != nil {
				return err
			}
			// A sign-in already past its credential check must not open a
			// session after this.
			if err := q.BumpCredentialEpoch(ctx, user.ID); err != nil {
				return err
			}
		}
		return q.SetPassword(ctx, dbgen.SetPasswordParams{
			UserID: user.ID, PasswordHash: hash,
		})
	})
}

// linkJustSent returns ErrLinkJustSent when a confirmation link was issued to
// the account inside LinkResendInterval. The caller holds the user row lock.
func linkJustSent(ctx context.Context, q *dbgen.Queries, userID uuid.UUID, now time.Time) error {
	existing, err := q.GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
		UserID: &userID, Purpose: dbgen.TokenPurposeEmailVerify,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if now.Sub(existing.CreatedAt.Time) < LinkResendInterval {
		return ErrLinkJustSent
	}
	return nil
}

// SendVerification emails an address-confirmation link.
//
// The link goes to the pending address when a change is waiting, and to the
// current one otherwise.
func (e *Enrollment) SendVerification(ctx context.Context, user dbgen.User) error {
	if err := e.requireMail(); err != nil {
		return err
	}
	to := user.Email
	if user.PendingEmail != nil {
		to = *user.PendingEmail
	} else if user.EmailVerifiedAt.Valid {
		return badInput("that address is already confirmed")
	}

	secret, hash, err := auth.NewToken()
	if err != nil {
		return err
	}
	if err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		// User row before tokens, the order every other writer of this
		// account's tokens takes, so none of them can deadlock with this one.
		if err := q.LockUser(ctx, user.ID); err != nil {
			return err
		}
		if err := linkJustSent(ctx, q, user.ID, e.clock.Now()); err != nil {
			return err
		}
		if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &user.ID, Purpose: dbgen.TokenPurposeEmailVerify,
		}); err != nil {
			return err
		}
		// The address goes on the token, and consuming it checks the account
		// still carries that address, as its own or as the pending one. A link
		// is proof that somebody reads one mailbox; without the binding, following an old link after the
		// address changed would mark the new one confirmed on the strength of
		// reading the old one.
		_, err = q.CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
			TokenHash: hash,
			Purpose:   dbgen.TokenPurposeEmailVerify,
			UserID:    &user.ID,
			Email:     &to,
			ExpiresAt: pgtype.Timestamptz{Time: e.clock.Now().Add(VerifyEmailLifetime), Valid: true},
		})
		return err
	}); err != nil {
		return err
	}

	msg := mail.VerifyEmail(user.DisplayName, e.link("verify", secret), int(VerifyEmailLifetime/time.Hour))
	msg.To = to
	if err := e.mailer.Send(ctx, msg); err != nil {
		e.discardUnsent(ctx, user.ID, hash)
		return err
	}
	return nil
}

// VerifyEmail consumes a verification token for the signed-in account.
//
// The link alone is not enough. It proves that somebody reads the mailbox, not
// that the reader owns the account: anyone can put another person's address on
// their own account and have the link sent there. So the account that asked
// must also be the one signed in when the link is followed.
//
// A pending address becomes the account's address here. Any other link
// confirms the address the account already has.
func (e *Enrollment) VerifyEmail(ctx context.Context, secret string, userID uuid.UUID) error {
	return e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// The user row first and the token second, the order
		// Profiles.UpdateEmail takes them in.
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}

		row, err := q.ConsumeAuthToken(ctx, auth.HashToken(secret))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInviteInvalid
		}
		if err != nil {
			return err
		}
		if row.Purpose != dbgen.TokenPurposeEmailVerify || row.UserID == nil || row.Email == nil {
			return ErrInviteInvalid
		}
		// Returned before anything else is written, so the rollback leaves
		// the link usable by the account it belongs to.
		if *row.UserID != userID {
			return ErrWrongAccount
		}

		user, err := q.GetUserByID(ctx, userID)
		if err != nil {
			return err
		}
		sent := strings.TrimSpace(*row.Email)

		if user.PendingEmail != nil && strings.EqualFold(sent, strings.TrimSpace(*user.PendingEmail)) {
			// The change may have been asked for before this address was the
			// configured one.
			if isReservedEmail(e.configuredEmail, sent) {
				return ErrEmailReserved
			}
			if err := q.ConfirmPendingEmail(ctx, userID); err != nil {
				// Another account took the address while this change
				// waited. That account keeps it.
				if isUniqueViolation(err) {
					return ErrEmailTaken
				}
				return err
			}
			// A password reset sent to the old mailbox should not still open
			// the account.
			_, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
				UserID: &userID, Purpose: dbgen.TokenPurposePasswordReset,
			})
			return err
		}

		// Still the address the link was sent to. An account that has moved on
		// has proved nothing about where it moved to.
		if !strings.EqualFold(sent, strings.TrimSpace(user.Email)) {
			return ErrInviteInvalid
		}
		return q.MarkEmailVerified(ctx, userID)
	})
}

// SendSecondFactorCode emails a sign-in code to the account's own address.
//
// A backup for somebody who cannot reach their authenticator app, so it is
// only offered to an account that has one: on an account with no second factor
// there is nothing to back up, and emailing a code would be an extra way in
// rather than a second lock.
//
// Sending lives here because this service owns the relay; the code is checked
// in Accounts.VerifySecondFactor, alongside the app code and the recovery
// codes it stands in for, so the sign-in screen has one box rather than three.
//
// This is deliberately weaker than an authenticator app: it reduces the second
// factor to whoever can read the mailbox. That is the trade the feature makes,
// and it is why it is a fallback rather than the default.
func (e *Enrollment) SendSecondFactorCode(ctx context.Context, user dbgen.User) error {
	if err := e.requireMail(); err != nil {
		return err
	}
	// The account's own choice. Somebody who turned this off did so to keep
	// their second factor out of their mailbox, so the endpoint refuses rather
	// than quietly sending anyway.
	if !user.EmailSecondFactor {
		return ErrEmailFactorDisabled
	}

	var code string
	if err := e.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, user.ID); err != nil {
			return err
		}
		fresh, err := q.GetUserByID(ctx, user.ID)
		if err != nil {
			return err
		}
		if !fresh.EmailSecondFactor {
			return ErrEmailFactorDisabled
		}
		user = fresh
		totp, err := q.GetTOTPSecret(ctx, user.ID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !totp.ConfirmedAt.Valid) {
			return ErrTOTPNotEnrolled
		}
		if err != nil {
			return err
		}

		existing, err := q.GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
			UserID: &user.ID, Purpose: dbgen.TokenPurposeSecondFactor,
		})
		if err == nil {
			if e.clock.Now().Sub(existing.CreatedAt.Time) < SecondFactorResendInterval {
				return ErrCodeJustSent
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		code, err = auth.EmailCode()
		if err != nil {
			return err
		}
		// Stored under a password hash, not the plain digest every other token
		// here uses. Those are 256-bit secrets with no dictionary to search; six
		// digits is a million guesses, which is nothing against a stolen table
		// unless the hash itself is slow.
		sealed, err := auth.HashPassword(code)
		if err != nil {
			return err
		}

		// One live code per account: a second one must retire the first, or
		// every send widens the window instead of moving it.
		if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &user.ID, Purpose: dbgen.TokenPurposeSecondFactor,
		}); err != nil {
			return err
		}

		_, err = q.CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
			TokenHash: []byte(sealed),
			Purpose:   dbgen.TokenPurposeSecondFactor,
			UserID:    &user.ID,
			ExpiresAt: pgtype.Timestamptz{
				Time: e.clock.Now().Add(SecondFactorCodeLifetime), Valid: true,
			},
		})
		return err
	}); err != nil {
		return err
	}

	msg := mail.SecondFactorCode(
		user.DisplayName, code, int(SecondFactorCodeLifetime/time.Minute))
	msg.To = user.Email
	return e.mailer.Send(ctx, msg)
}

// SendTestMessage proves the relay works, for the admin settings screen.
func (e *Enrollment) SendTestMessage(ctx context.Context, to string) error {
	if err := e.requireMail(); err != nil {
		return err
	}
	msg := mail.Test(e.baseURL)
	msg.To = to
	return e.mailer.Send(ctx, msg)
}
