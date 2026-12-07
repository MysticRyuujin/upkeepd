package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Bootstrap reports what EnsureBootstrapAdmin did, so the caller can say so at
// startup. Password is set only when one was generated: an operator's own
// password is never handed back to be logged.
type Bootstrap struct {
	Created  bool
	Promoted bool
	Email    string
	Password string
}

// EnsureBootstrapAdmin guarantees the instance has an administrator who can
// sign in.
//
// The test is "no enabled administrator", not "no users". An instance whose
// only administrator was demoted, disabled, or deleted is one nobody can
// administer, and counting users would leave it that way; keyed on
// administrators, a restart is the way back in.
func (a *Accounts) EnsureBootstrapAdmin(ctx context.Context, cfg config.Admin) (Bootstrap, error) {
	email, err := NormalizeEmail(cfg.Email)
	if err != nil {
		return Bootstrap{}, fmt.Errorf("bootstrap administrator: %w", err)
	}

	password := cfg.Password
	generated := password == ""
	if generated {
		if password, err = auth.GeneratePassword(); err != nil {
			return Bootstrap{}, err
		}
	}

	displayName := cfg.DisplayName
	if displayName == "" {
		displayName = "Administrator"
	}

	var out Bootstrap
	err = a.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// The same lock SetAdmin and SetDisabled take. Two containers starting
		// against one empty database would otherwise both find no
		// administrator and both create one.
		if err := q.LockBootstrap(ctx); err != nil {
			return fmt.Errorf("lock bootstrap: %w", err)
		}
		// Before the re-enable below, which would otherwise revive the tokens
		// of an administrator disabled by an older version.
		if err := q.RevokeDisabledUsersAPITokens(ctx); err != nil {
			return fmt.Errorf("revoke tokens of disabled accounts: %w", err)
		}

		admins, err := q.CountAdmins(ctx)
		if err != nil {
			return fmt.Errorf("count administrators: %w", err)
		}

		existing, err := q.GetUserByEmail(ctx, email)
		switch {
		case err == nil:
			// Nothing to do for an account that already administers a healthy
			// instance. The password is deliberately not reset: the operator
			// changing it in the app must not be undone by the next restart.
			if admins > 0 && existing.IsAdmin && !existing.DisabledAt.Valid {
				return nil
			}
			if existing.DisabledAt.Valid && admins == 0 {
				if _, err := q.SetUserDisabled(ctx, dbgen.SetUserDisabledParams{
					ID: existing.ID, Disabled: false,
				}); err != nil {
					return fmt.Errorf("enable administrator: %w", err)
				}
			}
			if !existing.IsAdmin {
				if _, err := q.SetUserAdmin(ctx, dbgen.SetUserAdminParams{
					ID: existing.ID, IsAdmin: true,
				}); err != nil {
					return fmt.Errorf("promote administrator: %w", err)
				}
			}
			out = Bootstrap{Promoted: true, Email: existing.Email}
			return nil

		case errors.Is(err, pgx.ErrNoRows):
			if admins > 0 {
				return nil
			}
		default:
			return fmt.Errorf("look up administrator: %w", err)
		}

		// Checked here rather than up front: the password is used only when
		// the account is being created, and refusing to start over a stale
		// value that nothing would have read locks the operator out of an
		// instance that was working.
		if !generated && len([]rune(password)) < MinPasswordLength {
			return fmt.Errorf(
				"%w: UPKEEPD_ADMIN_PASSWORD needs at least %d characters",
				ErrWeakPassword, MinPasswordLength)
		}

		hash, err := auth.HashPassword(password)
		if err != nil {
			return err
		}

		// Verified on creation: there is no mailbox to confirm for a local
		// bootstrap address, and an unverified administrator cannot use the
		// screens that would fix it.
		user, err := q.CreateUser(ctx, dbgen.CreateUserParams{
			Email:         email,
			DisplayName:   displayName,
			IsAdmin:       true,
			EmailVerified: true,
		})
		if err != nil {
			return fmt.Errorf("create administrator: %w", err)
		}
		if err := q.SetPassword(ctx, dbgen.SetPasswordParams{
			UserID: user.ID, PasswordHash: hash,
			// A generated password has been written to a log. It is a way in,
			// not a credential to keep.
			MustChange: generated,
		}); err != nil {
			return fmt.Errorf("set administrator password: %w", err)
		}

		out = Bootstrap{Created: true, Email: user.Email}
		if generated {
			out.Password = password
		}
		return nil
	})
	if err != nil {
		return Bootstrap{}, err
	}
	return out, nil
}
