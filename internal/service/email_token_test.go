package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// issueToken plants an emailed credential directly, so the test can say which
// mailbox it was sent to without configuring a relay.
func issueToken(
	t *testing.T, db *store.Pool, purpose dbgen.TokenPurpose, userID uuid.UUID, sentTo *string,
) string {
	t.Helper()
	ctx := context.Background()

	secret, hash, err := auth.NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
			TokenHash: hash,
			Purpose:   purpose,
			UserID:    &userID,
			Email:     sentTo,
			ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		})
		return err
	}); err != nil {
		t.Fatalf("CreateAuthToken: %v", err)
	}
	return secret
}

func changeEmail(t *testing.T, db *store.Pool, userID uuid.UUID, to string) {
	t.Helper()
	ctx := context.Background()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).UpdateEmail(ctx, dbgen.UpdateEmailParams{ID: userID, Email: to})
		return err
	}); err != nil {
		t.Fatalf("UpdateEmail: %v", err)
	}
}

func enrollment(db *store.Pool) *Enrollment {
	return NewEnrollment(db, nil, nil, "https://upkeepd.test")
}

// TestResetLinkIsBoundToTheAddressItWasSentTo closes the window that changing
// an address leaves open.
//
// UpdateEmail deletes the reset tokens in flight, but reading the account and
// writing the new address are not the same transaction as issuing a reset. A
// reset requested while the change is in progress survives it, and without the
// destination stored on the token nothing afterwards can tell.
func TestResetLinkIsBoundToTheAddressItWasSentTo(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	old := uuid.NewString() + "@example.com"
	user := makeUser(t, db, old)

	secret := issueToken(t, db, dbgen.TokenPurposePasswordReset, user.ID, &old)
	changeEmail(t, db, user.ID, uuid.NewString()+"@example.com")

	err := enrollment(db).ResetPassword(ctx, secret, "a-long-enough-password")
	if !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("ResetPassword after an address change = %v, want ErrInviteInvalid", err)
	}
}

// A reset token with no destination cannot be trusted either: it predates the
// binding, and nothing can say where it went.
func TestResetLinkWithNoRecordedAddressIsRefused(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	user := makeUser(t, db, uuid.NewString()+"@example.com")
	secret := issueToken(t, db, dbgen.TokenPurposePasswordReset, user.ID, nil)

	err := enrollment(db).ResetPassword(ctx, secret, "a-long-enough-password")
	if !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("ResetPassword with an unbound token = %v, want ErrInviteInvalid", err)
	}
}

// The ordinary case still works, or the guard would be a lockout.
func TestResetLinkWorksForTheAddressItWasSentTo(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	address := uuid.NewString() + "@example.com"
	user := makeUser(t, db, address)
	secret := issueToken(t, db, dbgen.TokenPurposePasswordReset, user.ID, &address)

	if err := enrollment(db).ResetPassword(ctx, secret, "a-long-enough-password"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
}

// The same rule on the verification path, which had it first.
func TestVerificationIsBoundToTheAddressItWasSentTo(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	old := uuid.NewString() + "@example.com"
	user := makeUser(t, db, old)

	secret := issueToken(t, db, dbgen.TokenPurposeEmailVerify, user.ID, &old)
	changeEmail(t, db, user.ID, uuid.NewString()+"@example.com")

	if err := enrollment(db).VerifyEmail(ctx, secret, user.ID); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("VerifyEmail after an address change = %v, want ErrInviteInvalid", err)
	}
}
