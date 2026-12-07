package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	// ErrNotAdmin is the refusal for an instance-admin endpoint.
	ErrNotAdmin = errors.New("this action needs an instance administrator")
	// ErrGrantInsufficient refuses an action that an administrator's temporary
	// access into a household does not cover. Membership changes, deletion,
	// whole-household export and connecting an integration all outlive the
	// grant, so they need somebody who is really in the household.
	ErrGrantInsufficient = errors.New(
		"opening a household does not cover this action; it needs a member of the household")
	// ErrLastAdmin stops an instance locking itself out of its own admin
	// screen, which would need SQL to undo.
	ErrLastAdmin = errors.New("this instance must keep at least one administrator")
	// ErrSelfTarget blocks the two operations nobody should perform on
	// themselves: disabling, and giving up the last admin flag.
	ErrSelfTarget = errors.New("you cannot do that to your own account")
	// ErrConfiguredAdmin protects the account named by UPKEEPD_ADMIN_EMAIL.
	// Startup restores it only when no administrator is left, so an account
	// removed in the app stays removed while the deployment still names it.
	// The deployment owns it: change the setting to retire it.
	ErrConfiguredAdmin = errors.New(
		"this administrator is set by UPKEEPD_ADMIN_EMAIL; change that setting to retire it")
)

// Admin owns instance-wide account and household administration.
//
// Two tiers, and the difference matters. Accounts and the household registry
// are always available: the account list, the household list, and who is in
// each one. None of that reads a task, an asset, or an attachment, because the
// scope it runs under admits no domain table.
//
// Reading a household's contents is a separate act. OpenHousehold records an
// expiring grant with the reason that was typed, and writes an entry into that
// household's own audit log, so its members can see who came in. Without a live
// grant an administrator is refused exactly like anybody else.
//
// The registry exists because a household whose last member is gone is
// otherwise unreachable: every household policy keys on membership, so nothing
// can list it, grant it a member, or delete it.
type Admin struct {
	db    *store.Pool
	clock domain.Clock
	// configuredEmail is the normalized UPKEEPD_ADMIN_EMAIL, or empty.
	configuredEmail string
}

// NewAdmin builds the admin service.
func NewAdmin(db *store.Pool, clock domain.Clock) *Admin {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Admin{db: db, clock: clock}
}

// WithConfiguredAdmin protects the account the deployment names as its
// administrator from being demoted, disabled, or deleted in the app.
func (a *Admin) WithConfiguredAdmin(email string) (*Admin, error) {
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return nil, fmt.Errorf("configured administrator: %w", err)
	}
	a.configuredEmail = normalized
	return a, nil
}

func (a *Admin) isConfigured(email string) bool {
	return a.configuredEmail != "" && email == a.configuredEmail
}

// AccountSummary is one row of the account list.
type AccountSummary struct {
	ID          uuid.UUID `json:"id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	IsAdmin     bool      `json:"is_admin"`
	// Set for the UPKEEPD_ADMIN_EMAIL account, which the app refuses to
	// demote, disable, or delete.
	ConfiguredAdmin bool `json:"configured_admin"`
	Disabled        bool `json:"disabled"`
	EmailVerified   bool `json:"email_verified"`
	// Whether a TOTP enrolment was completed, so the admin screen can offer a
	// reset only where there is something to reset.
	SecondFactor   bool       `json:"second_factor"`
	HouseholdCount int64      `json:"household_count"`
	CreatedAt      time.Time  `json:"created_at"`
	LastSeenAt     *time.Time `json:"last_seen_at"`
}

// ListAccounts returns every account on the instance.
func (a *Admin) ListAccounts(ctx context.Context) ([]AccountSummary, error) {
	var out []AccountSummary
	// Instance-admin scope, not Unscoped: the household count reads through
	// household_members, which is policy-protected and returns nothing without
	// one. Unscoped would report zero for everybody.
	//
	// No acting user, because this writes nothing that needs to name one.
	err := a.db.AsInstanceAdmin(ctx, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := dbgen.New(tx).ListUsers(ctx)
		if err != nil {
			return err
		}
		out = make([]AccountSummary, 0, len(rows))
		for _, r := range rows {
			summary := AccountSummary{
				ID:              r.User.ID,
				Email:           r.User.Email,
				DisplayName:     r.User.DisplayName,
				IsAdmin:         r.User.IsAdmin,
				ConfiguredAdmin: a.isConfigured(r.User.Email),
				Disabled:        r.User.DisabledAt.Valid,
				EmailVerified:   r.User.EmailVerifiedAt.Valid,
				SecondFactor:    r.SecondFactor,
				HouseholdCount:  r.HouseholdCount,
				CreatedAt:       r.User.CreatedAt.Time,
			}
			if r.LastSeenAt.Valid {
				seen := r.LastSeenAt.Time
				summary.LastSeenAt = &seen
			}
			out = append(out, summary)
		}
		return nil
	})
	return out, err
}

// InstanceStats is the header of the admin screen.
type InstanceStats struct {
	Users          int64 `json:"users"`
	Admins         int64 `json:"admins"`
	MailConfigured bool  `json:"mail_configured"`
	SSOConfigured  bool  `json:"sso_configured"`
}

// Stats counts what the admin screen shows.
func (a *Admin) Stats(ctx context.Context) (InstanceStats, error) {
	var out InstanceStats
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		users, err := q.CountUsers(ctx)
		if err != nil {
			return err
		}
		admins, err := q.CountAdmins(ctx)
		if err != nil {
			return err
		}
		out.Users, out.Admins = users, admins
		return nil
	})
	return out, err
}

// UpdateAccount grants or revokes instance administration, locks or unlocks
// the account, or both. A nil field is left alone. Both changes apply in one
// transaction, so a refused one does not leave the other behind.
func (a *Admin) UpdateAccount(ctx context.Context, actor, target uuid.UUID, admin, disabled *bool) error {
	// Standing down as the only admin is the same mistake as removing the
	// last one, and it is easier to make.
	if actor == target && (admin != nil && !*admin || disabled != nil && *disabled) {
		return ErrSelfTarget
	}

	return a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// The same lock registration takes to decide the first administrator.
		// Counting admins and then writing are two statements, and without it
		// two demotions of the last two both see a count of two and both
		// succeed, leaving an instance nobody can administer. Disabling the
		// last administrator is the same invariant.
		if err := q.LockBootstrap(ctx); err != nil {
			return err
		}

		// The demotion first: after it the account no longer counts as an
		// administrator, so disabling it in the same request is not refused
		// for leaving one fewer.
		if admin != nil {
			if err := a.setAdmin(ctx, q, target, *admin); err != nil {
				return err
			}
		}
		if disabled != nil {
			return a.setDisabled(ctx, q, target, *disabled)
		}
		return nil
	})
}

func (a *Admin) setAdmin(ctx context.Context, q *dbgen.Queries, target uuid.UUID, admin bool) error {
	if !admin {
		user, err := q.GetUserByID(ctx, target)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if a.isConfigured(user.Email) {
			return ErrConfiguredAdmin
		}
		// A disabled administrator is not one of the counted, so demoting
		// that account leaves the count where it was.
		if user.IsAdmin && !user.DisabledAt.Valid {
			admins, err := q.CountAdmins(ctx)
			if err != nil {
				return err
			}
			if admins <= 1 {
				return ErrLastAdmin
			}
		}
	}

	_, err := q.SetUserAdmin(ctx, dbgen.SetUserAdminParams{ID: target, IsAdmin: admin})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// setDisabled locks or unlocks an account.
//
// Disabling revokes live sessions and API tokens as well as barring login.
// Leaving them running would mean a disabled account keeps working until its
// cookie expires, which is not what anyone means by disabled. Enabling restores
// none of them, so the startup re-enable of an administrator cannot revive one.
func (a *Admin) setDisabled(ctx context.Context, q *dbgen.Queries, target uuid.UUID, disabled bool) error {
	if disabled {
		user, err := q.GetUserByID(ctx, target)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if a.isConfigured(user.Email) {
			return ErrConfiguredAdmin
		}
		if user.IsAdmin {
			admins, err := q.CountAdmins(ctx)
			if err != nil {
				return err
			}
			if admins <= 1 {
				return ErrLastAdmin
			}
		}
	}

	_, err := q.SetUserDisabled(ctx, dbgen.SetUserDisabledParams{ID: target, Disabled: disabled})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !disabled {
		return nil
	}
	if err := q.RevokeUserSessions(ctx, target); err != nil {
		return err
	}
	if err := q.RevokeUserAPITokens(ctx, target); err != nil {
		return err
	}
	// A request already past its credential check must not add a credential
	// after this.
	return q.BumpCredentialEpoch(ctx, target)
}

// ResetSecondFactor clears an account's two-factor enrolment.
//
// The lockout this exists for is ordinary: somebody replaces a phone without
// moving their authenticator across, and their recovery codes are in the same
// place. Nobody but an administrator can get them back in, and the alternative
// is deleting the account.
//
// It clears the authenticator secret, the recovery codes, and any emailed code
// still live, so nothing survives that would keep the old device working. It
// deliberately leaves passkeys alone: those are a way in rather than a lock on
// one, and wiping them would take away the credential the person may still
// have. Removing one of those is theirs to do, from their own settings.
//
// Sessions are left alone too. This is lockout recovery, not a response to a
// stolen password, and signing the account out of every device it is already
// trusted on would be an unrelated punishment.
//
// It reports whether anything was actually on, so the screen can say "already
// off" rather than claiming to have done something.
func (a *Admin) ResetSecondFactor(ctx context.Context, target uuid.UUID) (bool, error) {
	var wasOn bool
	err := a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if _, err := q.GetUserByID(ctx, target); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		row, err := q.GetTOTPSecret(ctx, target)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		default:
			wasOn = row.ConfirmedAt.Valid
		}

		if err := q.DeleteRecoveryCodes(ctx, target); err != nil {
			return err
		}
		if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
			UserID: &target, Purpose: dbgen.TokenPurposeSecondFactor,
		}); err != nil {
			return err
		}
		return q.DeleteTOTPSecret(ctx, target)
	})
	return wasOn, err
}

// DeleteAccount removes a user permanently.
//
// Their households are not deleted with them, so an account that is the sole
// owner of one is refused: the cascade on household_members would leave that
// household with nobody able to administer it. Hand ownership over first.
//
// In every household they belong to, the account leaves as a removed member
// does: its feeds, the completion links it saw, its assignments, and the
// calendar accounts it connected are withdrawn in the same transaction. The
// cascade alone deleted the membership rows and left all of that standing.
func (a *Admin) DeleteAccount(ctx context.Context, actor, target uuid.UUID, enqueue EnqueueCleanupInTx) error {
	if actor == target {
		return ErrSelfTarget
	}

	// The transaction that withdraws the memberships needs every one of those
	// households in its scope, and a scope is fixed when the transaction
	// opens. So the list is read first, and read again under a lock on the
	// user row: a membership added in between sends this round again.
	for range 3 {
		var households []uuid.UUID
		err := a.db.AsInstanceAdmin(ctx, actor, func(tx pgx.Tx) error {
			var err error
			households, err = memberHouseholds(ctx, dbgen.New(tx), target)
			return err
		})
		if err != nil {
			return err
		}
		err = a.deleteAccountIn(ctx, actor, target, households, enqueue)
		if !errors.Is(err, errMembershipsMoved) {
			return err
		}
	}
	return fmt.Errorf("delete account: %w", errMembershipsMoved)
}

var errMembershipsMoved = errors.New("the account's memberships changed while it was being deleted")

// memberHouseholds lists a user's households in a fixed order, so two deletions
// take their locks in the same sequence.
func memberHouseholds(ctx context.Context, q *dbgen.Queries, userID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.ListHouseholdIDsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.HouseholdID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return ids, nil
}

func (a *Admin) deleteAccountIn(
	ctx context.Context, actor, target uuid.UUID, households []uuid.UUID, enqueue EnqueueCleanupInTx,
) error {
	// Instance-admin scope, not Unscoped, for the same reason ListAccounts
	// needs it: the sole-ownership guard below reads household_members, which
	// is policy-protected and returns nothing without a scope. Unscoped, the
	// guard would count zero for everybody and delete the only owner of a
	// household, cascading their membership away and leaving the household
	// with no member at all. users carries no policy of its own, so widening
	// the scope admits membership reads and nothing else.
	//
	// The household scope on top of it is for the withdrawals, which write
	// household tables.
	return a.db.Tx(ctx, store.Scope{UserID: actor, InstanceAdmin: true, HouseholdIDs: households}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Deleting the last administrator is the same invariant as demoting
		// them, so it contends on the same lock.
		if err := q.LockBootstrap(ctx); err != nil {
			return err
		}

		user, err := q.GetUserByID(ctx, target)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if a.isConfigured(user.Email) {
			return ErrConfiguredAdmin
		}
		if user.IsAdmin {
			admins, err := q.CountAdmins(ctx)
			if err != nil {
				return err
			}
			if admins <= 1 {
				return ErrLastAdmin
			}
		}

		// household_members cascades on user_id, so deleting the sole owner of
		// a household would orphan it: nobody left to invite, change roles, or
		// delete it. The membership service refuses the same thing; deleting
		// the account outright must not be a way around that guard.
		orphaned, err := q.CountSoleOwnerships(ctx, target)
		if err != nil {
			return err
		}
		if orphaned > 0 {
			return fmt.Errorf("%w: they are the only owner of %d household(s). Hand ownership over first.",
				ErrLastOwner, orphaned)
		}

		// A membership row holds a key share lock on its user, so from here
		// none can be added, and the list read next is the one deleted below.
		if err := q.LockUser(ctx, target); err != nil {
			return err
		}
		current, err := memberHouseholds(ctx, q, target)
		if err != nil {
			return err
		}
		if !slices.Equal(current, households) {
			return errMembershipsMoved
		}
		for _, householdID := range households {
			if err := revokeMember(ctx, tx, householdID, target, enqueue); err != nil {
				return err
			}
		}

		n, err := q.DeleteUser(ctx, target)
		if err != nil {
			return fmt.Errorf("delete account: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}
