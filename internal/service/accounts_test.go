package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// The upgrade of an old hash at login rewrites the credential row. It must
// carry must_change across: dropping it would let a generated bootstrap
// password, once it needed rehashing, stop being one that has to be replaced.
func TestLoginRehashKeepsTheForcedChange(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	const password = "a-long-enough-password"
	salt := []byte("0123456789abcdef")
	weak := fmt.Sprintf("$argon2id$v=%d$m=1024,t=1,p=1$%s$%s", argon2.Version,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(argon2.IDKey([]byte(password), salt, 1, 1024, 1, 32)))
	if !auth.NeedsRehash(weak) {
		t.Fatal("the planted hash would not be upgraded, so this tests nothing")
	}

	user := makeUser(t, db, uuid.NewString()+"@example.com")
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).SetPassword(ctx, dbgen.SetPasswordParams{
			UserID: user.ID, PasswordHash: weak, MustChange: true,
		})
	}); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}

	accounts, err := NewAccounts(db, nil, make([]byte, 32), "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}
	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: password}); err != nil {
		t.Fatalf("Login: %v", err)
	}

	var creds dbgen.Credential
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		creds, err = dbgen.New(tx).GetCredentials(ctx, user.ID)
		return err
	}); err != nil {
		t.Fatalf("GetCredentials: %v", err)
	}
	if creds.PasswordHash == weak {
		t.Fatal("the hash was not upgraded, so this tests nothing")
	}
	if !creds.MustChange {
		t.Error("must_change was cleared by the rehash")
	}
}

// A request that authenticated before its account was disabled must not
// create a token after it, even once the account is enabled again.
func TestTokenRequestAcrossADisableIsRefused(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	admin := makeUser(t, db, uuid.NewString()+"@example.com")
	makeAdmin(t, db, admin.ID)
	user := makeUser(t, db, uuid.NewString()+"@example.com")

	accounts, err := NewAccounts(db, nil, make([]byte, 32), "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}
	for _, disabled := range []bool{true, false} {
		if err := NewAdmin(db, nil).UpdateAccount(ctx, admin.ID, user.ID, nil, &disabled); err != nil {
			t.Fatalf("disabled %v: %v", disabled, err)
		}
	}

	_, err = accounts.CreateAPIToken(ctx, user, "automation", []string{TokenScopeRead}, time.Time{})
	if !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("token request across a disable = %v, want ErrSessionInvalid", err)
	}
}
