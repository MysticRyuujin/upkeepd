package service

import (
	"context"
	"crypto/rand"
	"errors"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

const throttlePassword = "a-long-enough-password"

func makeUserWithPassword(t *testing.T, db *store.Pool) dbgen.User {
	t.Helper()
	ctx := context.Background()
	hash, err := auth.HashPassword(throttlePassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	user := makeUser(t, db, uuid.NewString()+"@example.com")
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).SetPassword(ctx, dbgen.SetPasswordParams{UserID: user.ID, PasswordHash: hash})
	}); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	return user
}

// Every test shares one database, so each test uses addresses of its own.
func randomAddr(t *testing.T) netip.Addr {
	t.Helper()
	b := [16]byte{0x20, 0x01, 0x0d, 0xb8}
	if _, err := rand.Read(b[4:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return netip.AddrFrom16(b)
}

func plantFailures(t *testing.T, db *store.Pool, email string, addrs ...*netip.Addr) {
	t.Helper()
	ctx := context.Background()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		for _, addr := range addrs {
			if err := dbgen.New(tx).RecordLoginAttempt(ctx, dbgen.RecordLoginAttemptParams{
				Column1: email, Ip: addr,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("RecordLoginAttempt: %v", err)
	}
}

func TestFailedLoginsBlockOnlyTheirOwnAddress(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	user := makeUserWithPassword(t, db)
	accounts, err := NewAccounts(db, nil, make([]byte, 32), "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}

	stranger, owner := randomAddr(t), randomAddr(t)
	for range auth.DefaultThrottle().MaxPerAccountAddress {
		_, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: "not-the-right-password", IP: stranger})
		if !errors.Is(err, ErrBadCredentials) {
			t.Fatalf("wrong password = %v, want ErrBadCredentials", err)
		}
	}

	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword, IP: stranger}); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("login from the address that failed = %v, want ErrThrottled", err)
	}
	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword, IP: owner}); err != nil {
		t.Errorf("login from another address = %v, want success", err)
	}
}

func TestFailedLoginsFromManyAddressesBlockTheAccount(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	user := makeUserWithPassword(t, db)
	accounts, err := NewAccounts(db, nil, make([]byte, 32), "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}

	budget := int(auth.DefaultThrottle().MaxPerAccount)
	addrs := make([]*netip.Addr, budget)
	for i := range addrs {
		addr := randomAddr(t)
		addrs[i] = &addr
	}

	plantFailures(t, db, user.Email, addrs[1:]...)
	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword, IP: randomAddr(t)}); err != nil {
		t.Fatalf("login one failure below the account budget = %v, want success", err)
	}

	plantFailures(t, db, user.Email, addrs[0])
	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword, IP: randomAddr(t)}); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("login at the account budget = %v, want ErrThrottled", err)
	}
}

func TestFailedLoginsWithNoAddressShareOneBudget(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	user := makeUserWithPassword(t, db)
	accounts, err := NewAccounts(db, nil, make([]byte, 32), "upkeepd.test")
	if err != nil {
		t.Fatalf("NewAccounts: %v", err)
	}

	for range auth.DefaultThrottle().MaxPerAccountAddress {
		plantFailures(t, db, user.Email, nil)
	}

	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword}); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("login with no address = %v, want ErrThrottled", err)
	}
	if _, err := accounts.Login(ctx, LoginInput{Email: user.Email, Password: throttlePassword, IP: randomAddr(t)}); err != nil {
		t.Errorf("login from a known address = %v, want success", err)
	}
}
