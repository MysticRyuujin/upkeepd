package service

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// silentRelay accepts connections and never speaks, so a send blocks until its
// context ends. It returns the configuration that points at it.
func silentRelay(t *testing.T) config.SMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	addr := ln.Addr().(*net.TCPAddr)
	return config.SMTP{Host: "127.0.0.1", Port: addr.Port, From: "upkeepd@example.com", TLS: config.TLSNone}
}

// fakeRelay speaks enough SMTP to take one message per connection. With
// reject set it refuses every recipient.
func fakeRelay(t *testing.T, reject bool) config.SMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				lines := bufio.NewScanner(conn)
				say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
				say("220 relay.test")
				inData := false
				for lines.Scan() {
					line := lines.Text()
					switch {
					case inData:
						if line == "." {
							inData = false
							say("250 queued")
						}
					case strings.HasPrefix(line, "RCPT") && reject:
						say("550 no such mailbox")
					case strings.HasPrefix(line, "DATA"):
						inData = true
						say("354 go ahead")
					case strings.HasPrefix(line, "QUIT"):
						say("221 bye")
						return
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return config.SMTP{Host: "127.0.0.1", Port: addr.Port, From: "upkeepd@example.com", TLS: config.TLSNone}
}

// refusingRelay points at a port nothing listens on, so a send fails at once.
func refusingRelay(t *testing.T) config.SMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return config.SMTP{Host: "127.0.0.1", Port: port, From: "upkeepd@example.com", TLS: config.TLSNone}
}

func liveToken(t *testing.T, db *store.Pool, userID uuid.UUID, purpose dbgen.TokenPurpose) (dbgen.AuthToken, bool) {
	t.Helper()
	ctx := context.Background()
	var out dbgen.AuthToken
	err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).GetLiveAuthTokenFor(ctx, dbgen.GetLiveAuthTokenForParams{
			UserID: &userID, Purpose: purpose,
		})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbgen.AuthToken{}, false
	}
	if err != nil {
		t.Fatalf("GetLiveAuthTokenFor: %v", err)
	}
	return out, true
}

func backdateTokens(t *testing.T, db *store.Pool, userID uuid.UUID, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE auth_tokens SET created_at = $2 WHERE user_id = $1`,
			userID, time.Now().Add(-age))
		return err
	}); err != nil {
		t.Fatalf("backdate tokens: %v", err)
	}
}

// The request must be answered before the address is looked up. A known
// address costs a token and a send, and a relay can take seconds to answer.
func TestPasswordResetIsStartedWithoutWaiting(t *testing.T) {
	db := testDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	email := uuid.NewString() + "@example.com"
	user := makeUser(t, db, email)
	e := NewEnrollment(db, mail.Static(silentRelay(t)), nil, "https://upkeepd.test")

	start := time.Now()
	if err := e.StartPasswordReset(log, email); err != nil {
		t.Fatalf("StartPasswordReset: %v", err)
	}
	if err := e.StartPasswordReset(log, uuid.NewString()+"@example.com"); err != nil {
		t.Fatalf("StartPasswordReset for an unknown address: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("StartPasswordReset took %s, want it to return at once", took)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, ok := liveToken(t, db, user.ID, dbgen.TokenPurposePasswordReset); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no reset token was issued in the background")
		}
		time.Sleep(20 * time.Millisecond)
	}

	closed := make(chan struct{})
	go func() {
		e.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the reset in flight")
	}

	if err := e.StartPasswordReset(log, email); err != nil {
		t.Errorf("StartPasswordReset after Close = %v, want nil", err)
	}
}

func TestPasswordResetsInFlightAreBounded(t *testing.T) {
	db := testDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	e := NewEnrollment(db, mail.Static(silentRelay(t)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)

	users := make([]dbgen.User, maxPendingResets+3)
	for i := range users {
		users[i] = makeUser(t, db, uuid.NewString()+"@example.com")
		if err := e.StartPasswordReset(log, users[i].Email); err != nil {
			t.Fatalf("StartPasswordReset: %v", err)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	issued := 0
	for time.Now().Before(deadline) {
		issued = 0
		for _, u := range users {
			if _, ok := liveToken(t, db, u.ID, dbgen.TokenPurposePasswordReset); ok {
				issued++
			}
		}
		if issued >= maxPendingResets {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if issued != maxPendingResets {
		t.Errorf("%d resets ran, want %d and the rest dropped", issued, maxPendingResets)
	}
}

func TestPasswordResetIsNotIssuedTwiceInTwoMinutes(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	email := uuid.NewString() + "@example.com"
	user := makeUser(t, db, email)
	e := NewEnrollment(db, mail.Static(fakeRelay(t, false)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)

	if err := e.RequestPasswordReset(ctx, email); err != nil {
		t.Fatalf("RequestPasswordReset: %v", err)
	}
	first, ok := liveToken(t, db, user.ID, dbgen.TokenPurposePasswordReset)
	if !ok {
		t.Fatal("the first request issued no token")
	}

	if err := e.RequestPasswordReset(ctx, email); err != nil {
		t.Errorf("a repeated request = %v, want it skipped without an error", err)
	}
	second, _ := liveToken(t, db, user.ID, dbgen.TokenPurposePasswordReset)
	if string(second.TokenHash) != string(first.TokenHash) {
		t.Error("a second reset token was issued inside the interval")
	}

	backdateTokens(t, db, user.ID, LinkResendInterval+time.Second)
	if err := e.RequestPasswordReset(ctx, email); err != nil {
		t.Fatalf("RequestPasswordReset after the interval: %v", err)
	}
	third, _ := liveToken(t, db, user.ID, dbgen.TokenPurposePasswordReset)
	if string(third.TokenHash) == string(first.TokenHash) {
		t.Error("no new reset token was issued after the interval")
	}
}

func TestVerificationIsNotSentTwiceInTwoMinutes(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	user := makeUser(t, db, uuid.NewString()+"@example.com")
	e := NewEnrollment(db, mail.Static(fakeRelay(t, false)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)

	if err := e.SendVerification(ctx, user); err != nil {
		t.Fatalf("SendVerification: %v", err)
	}
	if err := e.SendVerification(ctx, user); !errors.Is(err, ErrLinkJustSent) {
		t.Errorf("a repeated request = %v, want ErrLinkJustSent", err)
	}

	backdateTokens(t, db, user.ID, LinkResendInterval+time.Second)
	if err := e.SendVerification(ctx, user); err != nil {
		t.Errorf("a request after the interval = %v", err)
	}
}

// An address change mails a link as SendVerification does, so the same
// interval applies. A withdrawal between two changes must not reset it.
func TestAnEmailChangeIsNotMailedTwiceInTwoMinutes(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	user := makeUser(t, db, uuid.NewString()+"@example.com")
	e := NewEnrollment(db, mail.Static(fakeRelay(t, false)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)
	profiles, err := NewProfiles(db, nil, t.TempDir())
	if err != nil {
		t.Fatalf("NewProfiles: %v", err)
	}
	change := func(to string) (dbgen.User, error) {
		return profiles.Update(ctx, user, nil, &to, true)
	}

	first := uuid.NewString() + "@example.com"
	pending, err := change(first)
	if err != nil {
		t.Fatalf("first change: %v", err)
	}
	if err := e.SendVerification(ctx, pending); err != nil {
		t.Fatalf("SendVerification: %v", err)
	}

	if _, err := change(uuid.NewString() + "@example.com"); !errors.Is(err, ErrLinkJustSent) {
		t.Errorf("a second change = %v, want ErrLinkJustSent", err)
	}

	withdrawn, err := change(user.Email)
	if err != nil {
		t.Fatalf("withdraw the change: %v", err)
	}
	if withdrawn.PendingEmail != nil {
		t.Errorf("pending address after a withdrawal = %q, want none", *withdrawn.PendingEmail)
	}
	if _, err := change(uuid.NewString() + "@example.com"); !errors.Is(err, ErrLinkJustSent) {
		t.Errorf("a change after a withdrawal = %v, want ErrLinkJustSent", err)
	}

	backdateTokens(t, db, user.ID, LinkResendInterval+time.Second)
	later := uuid.NewString() + "@example.com"
	pending, err = change(later)
	if err != nil {
		t.Fatalf("a change after the interval: %v", err)
	}
	if pending.PendingEmail == nil || *pending.PendingEmail != later {
		t.Errorf("pending address = %v, want %s", pending.PendingEmail, later)
	}
	if _, ok := liveToken(t, db, user.ID, dbgen.TokenPurposeEmailVerify); ok {
		t.Error("the link for the earlier address is still live")
	}
}

// The interval limits mail that was sent. A message the relay refused reached
// nobody, so its link must not make the next attempt wait.
func TestALinkTheRelayRefusedDoesNotBlockARetry(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	user := makeUser(t, db, uuid.NewString()+"@example.com")
	e := NewEnrollment(db, mail.Static(fakeRelay(t, true)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)

	for attempt := range 2 {
		err := e.SendVerification(ctx, user)
		if err == nil || errors.Is(err, ErrLinkJustSent) {
			t.Fatalf("SendVerification attempt %d = %v, want the relay's refusal", attempt+1, err)
		}
	}
	if _, ok := liveToken(t, db, user.ID, dbgen.TokenPurposeEmailVerify); ok {
		t.Error("an undelivered confirmation link is still live")
	}

	if err := e.RequestPasswordReset(ctx, user.Email); err == nil {
		t.Fatal("RequestPasswordReset = nil, want the relay's refusal")
	}
	if _, ok := liveToken(t, db, user.ID, dbgen.TokenPurposePasswordReset); ok {
		t.Error("an undelivered reset link is still live")
	}
}

func TestLiveInvitationsPerHouseholdAreCapped(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	owner := makeUser(t, db, uuid.NewString()+"@example.com")
	hh, err := NewHouseholds(db).Create(ctx, NewHouseholdInput{
		Name: "Invites", Timezone: "UTC", OwnerID: owner.ID,
	})
	if err != nil {
		t.Fatalf("create household: %v", err)
	}
	e := NewEnrollment(db, mail.Static(refusingRelay(t)), nil, "https://upkeepd.test")
	t.Cleanup(e.Close)

	plant := func(expires time.Time, consumed bool) {
		t.Helper()
		_, hash, err := auth.NewToken()
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		email := uuid.NewString() + "@example.com"
		role := dbgen.MemberRoleMember
		if err := db.Unscoped(ctx, func(tx pgx.Tx) error {
			if _, err := dbgen.New(tx).CreateAuthToken(ctx, dbgen.CreateAuthTokenParams{
				TokenHash: hash, Purpose: dbgen.TokenPurposeInvite,
				HouseholdID: &hh.ID, Email: &email, Role: &role,
				ExpiresAt: pgtype.Timestamptz{Time: expires, Valid: true},
			}); err != nil {
				return err
			}
			if consumed {
				_, err := tx.Exec(ctx, `UPDATE auth_tokens SET consumed_at = now() WHERE token_hash = $1`, hash)
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("plant invitation: %v", err)
		}
	}
	invite := func() error {
		_, err := e.Invite(ctx, hh.ID, owner, uuid.NewString()+"@example.com", dbgen.MemberRoleMember)
		return err
	}

	const live, expired, accepted = false, false, true
	for range MaxLiveInvites {
		plant(time.Now().Add(-time.Hour), expired)
		plant(time.Now().Add(time.Hour), accepted)
	}
	for range MaxLiveInvites - 1 {
		plant(time.Now().Add(time.Hour), live)
	}

	// The relay refuses, so an admitted invitation fails at the send, after
	// its row is committed.
	if err := invite(); errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invitation %d was refused: %v", MaxLiveInvites, err)
	}
	if err := invite(); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("invitation %d = %v, want ErrInvalidInput", MaxLiveInvites+1, err)
	}
}
