package api

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// totpCode derives what an authenticator app would show for a secret, so a
// test can complete an enrolment the way a person does.
func totpCode(t *testing.T, c *client, secret string) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, c.srv.clock.Now(), totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		t.Fatalf("derive code: %v", err)
	}
	return code
}

// makeAdmin grants the instance-admin flag directly.
//
// Tests share one database, so which account won the bootstrap admin race
// depends on what ran first. Granting it here is what lets a test about
// administration actually run rather than skip.
func (c *client) makeAdmin(userID string) {
	c.t.Helper()
	if err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE users SET is_admin = true WHERE id = $1`, uuid.MustParse(userID))
		return err
	}); err != nil {
		c.t.Fatalf("grant admin: %v", err)
	}
}

// enrolTOTP turns on two-factor authentication and returns the recovery codes.
func (c *client) enrolTOTP() []string {
	c.t.Helper()

	resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/begin", nil)
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}
	secret, _ := body["secret"].(string)
	if secret == "" {
		c.t.Fatal("no secret was issued")
	}

	code := totpCode(c.t, c, secret)

	resp, body = c.do(http.MethodPost, "/api/v1/auth/2fa/confirm", map[string]any{"code": code})
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("confirm = %d %v", resp.StatusCode, body)
	}
	raw, _ := body["recovery_codes"].([]any)
	codes := make([]string, 0, len(raw))
	for _, v := range raw {
		codes = append(codes, v.(string))
	}
	return codes
}

func totpState(c *client) map[string]any {
	c.t.Helper()
	resp, body := c.do(http.MethodGet, "/api/v1/auth/2fa", nil)
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("status = %d %v", resp.StatusCode, body)
	}
	return body
}

// TestTOTPStatusSurvivesTheScreen is the bug this endpoint exists for. The
// settings panel keeps no state across a navigation, so an enrolment it cannot
// ask about reads as one that silently failed, and invites enrolling twice.
func TestTOTPStatusSurvivesTheScreen(t *testing.T) {
	c := newTestServer(t)
	c.register()

	before := totpState(c)
	if before["enabled"] != false {
		t.Errorf("enabled = %v before enrolling, want false", before["enabled"])
	}

	codes := c.enrolTOTP()
	if len(codes) != 10 {
		t.Fatalf("got %d recovery codes, want 10", len(codes))
	}

	// The state a fresh page load sees.
	after := totpState(c)
	if after["enabled"] != true {
		t.Errorf("enabled = %v after confirming, want true", after["enabled"])
	}
	if after["confirmed_at"] == nil {
		t.Error("confirmed_at is null after confirming")
	}
	if after["recovery_codes_remaining"] != float64(10) {
		t.Errorf("recovery_codes_remaining = %v, want 10", after["recovery_codes_remaining"])
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/auth/2fa", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("disable = %d", resp.StatusCode)
	}
	if off := totpState(c); off["enabled"] != false {
		t.Errorf("enabled = %v after turning off, want false", off["enabled"])
	}
}

// TestUnconfirmedEnrolmentIsNotOn keeps an abandoned setup from being reported
// as protection. It is a row in the table, but nothing is checking it.
func TestUnconfirmedEnrolmentIsNotOn(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/begin", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}
	if state := totpState(c); state["enabled"] != false {
		t.Errorf("enabled = %v for an unconfirmed enrolment, want false", state["enabled"])
	}
}

// TestRegenerateRecoveryCodesRetiresTheOldSet covers the way out of a lost set.
// Codes are shown once, so without this a set left unsaved is unrecoverable.
func TestRegenerateRecoveryCodesRetiresTheOldSet(t *testing.T) {
	c := newTestServer(t)
	c.register()

	// Refused before there is anything to regenerate for.
	if resp, _ := c.do(
		http.MethodPost, "/api/v1/auth/2fa/recovery-codes", nil,
	); resp.StatusCode != http.StatusConflict {
		t.Errorf("regenerate with no enrolment = %d, want 409", resp.StatusCode)
	}

	original := c.enrolTOTP()

	resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/recovery-codes", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("regenerate = %d %v", resp.StatusCode, body)
	}
	raw, _ := body["recovery_codes"].([]any)
	if len(raw) != 10 {
		t.Fatalf("got %d codes, want 10", len(raw))
	}

	fresh := map[string]bool{}
	for _, v := range raw {
		fresh[v.(string)] = true
	}
	for _, old := range original {
		if fresh[old] {
			t.Errorf("%q survived the regeneration", old)
		}
	}
	if state := totpState(c); state["recovery_codes_remaining"] != float64(10) {
		t.Errorf("remaining = %v after regenerating, want 10", state["recovery_codes_remaining"])
	}

	// The old set has to stop working, or regenerating would widen the way in
	// rather than replace it.
	c.mustNeedSecondFactor()
	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": original[0],
	}); resp.StatusCode == http.StatusNoContent {
		t.Error("a retired recovery code still signed in")
	}
}

// mustNeedSecondFactor signs out and back in, landing on a half-authenticated
// session: the state the second-factor endpoints are for.
func (c *client) mustNeedSecondFactor() {
	c.t.Helper()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	email := me["user"].(map[string]any)["email"].(string)

	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/logout", nil); resp.StatusCode != http.StatusNoContent {
		c.t.Fatalf("logout = %d", resp.StatusCode)
	}
	resp, body := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("login = %d %v", resp.StatusCode, body)
	}
	if body["second_factor_required"] != true {
		c.t.Fatalf("second_factor_required = %v, want true", body["second_factor_required"])
	}
}

// TestEmailedCodeIsOfferedOnlyWithARelay keeps the sign-in screen from showing
// a fallback that cannot work. The test server has no relay configured, which
// is the ordinary state of a fresh instance.
func TestEmailedCodeIsOfferedOnlyWithARelay(t *testing.T) {
	c := newTestServer(t)
	c.register()
	c.enrolTOTP()

	// The account's own setting is reported separately from what the instance
	// can do, so the screen can tell "you turned this off" from "this server
	// cannot send mail". Read while the session is still whole: the status
	// endpoint is not reachable half-authenticated.
	if state := totpState(c); state["email_backup"] != true {
		t.Errorf("email_backup = %v, want true even with no relay", state["email_backup"])
	}

	c.mustNeedSecondFactor()

	resp, body := c.do(http.MethodGet, "/api/v1/auth/2fa/options", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("options = %d %v", resp.StatusCode, body)
	}
	if body["email"] != false {
		t.Errorf("email = %v with no relay, want false", body["email"])
	}

	// And asking for one anyway says why, rather than accepting a message
	// nobody can send.
	resp, body = c.do(http.MethodPost, "/api/v1/auth/2fa/email", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("send = %d %v, want 503", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "mail_not_configured" {
		t.Errorf("code = %v, want mail_not_configured", code)
	}
}

// TestEmailBackupIsTheAccountsChoice covers the switch that lets somebody keep
// their second factor out of their mailbox.
func TestEmailBackupIsTheAccountsChoice(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	c.enrolTOTP()

	// On by default: the alternative to a fallback is being locked out.
	if state := totpState(c); state["email_backup"] != true {
		t.Errorf("email_backup = %v by default, want true", state["email_backup"])
	}

	resp, body := c.do(http.MethodPatch, "/api/v1/auth/2fa", map[string]any{
		"email_backup": false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable = %d %v", resp.StatusCode, body)
	}
	if body["email_backup"] != false {
		t.Errorf("email_backup = %v after turning it off, want false", body["email_backup"])
	}
	if state := totpState(c); state["email_backup"] != false {
		t.Errorf("email_backup = %v on reload, want false", state["email_backup"])
	}

	// The choice outlives the enrolment it was made under. Somebody who
	// refused the fallback must not get it back on a new phone.
	if resp, _ := c.do(http.MethodDelete, "/api/v1/auth/2fa", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("disable 2fa = %d", resp.StatusCode)
	}
	c.enrolTOTP()
	if state := totpState(c); state["email_backup"] != false {
		t.Errorf("email_backup = %v after re-enrolling, want it still false", state["email_backup"])
	}

	// And a code already in flight is retired, so the setting takes effect on
	// this sign-in rather than the next.
	c.plantEmailedCode(userID, "424242")
	if resp, body := c.do(http.MethodPatch, "/api/v1/auth/2fa", map[string]any{
		"email_backup": false,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("disable again = %d %v", resp.StatusCode, body)
	}
	c.mustNeedSecondFactor()
	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": "424242",
	}); resp.StatusCode == http.StatusNoContent {
		t.Error("a code issued before the fallback was turned off still worked")
	}
}

// TestEmailedCodeCompletesASignIn covers the fallback end to end, through the
// same verify endpoint the app code uses.
func TestEmailedCodeCompletesASignIn(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	c.enrolTOTP()
	c.mustNeedSecondFactor()

	code := c.plantEmailedCode(userID, "424242")

	// A wrong code must not pass, and must not consume the right one.
	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": "123456",
	}); resp.StatusCode == http.StatusNoContent {
		t.Fatal("a wrong emailed code was accepted")
	}

	if resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": code,
	}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("verify = %d %v", resp.StatusCode, body)
	}
	// Now fully authenticated.
	if resp, _ := c.do(http.MethodGet, "/api/v1/me", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("me after verifying = %d", resp.StatusCode)
	}

	// Single use: the same code must not open a second session.
	c.mustNeedSecondFactor()
	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": code,
	}); resp.StatusCode == http.StatusNoContent {
		t.Error("an emailed code worked twice")
	}
}

func TestEmailedCodeAttemptLimit(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	recovery := c.enrolTOTP()
	c.mustNeedSecondFactor()
	c.plantEmailedCode(userID, "424242")

	for range 5 {
		resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
			"code": "wrong",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("wrong code = %d, want 400", resp.StatusCode)
		}
	}

	resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": "wrong",
	})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("attempt past limit = %d %v, want 429", resp.StatusCode, body)
	}
	// Its own code rather than a bare throttle: waiting does not bring this
	// code back, and the way out is to send a new one.
	if code := body["error"].(map[string]any)["code"]; code != "email_code_exhausted" {
		t.Errorf("code = %v, want email_code_exhausted", code)
	}

	// The spent emailed code does not lock the account. Recovery codes and the
	// authenticator are both checked before it, and still work.
	if resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": recovery[0],
	}); resp.StatusCode != http.StatusNoContent {
		t.Errorf("recovery code after the emailed one is spent = %d %v, want 204", resp.StatusCode, body)
	}
}

func TestConcurrentRecoveryCodeRegenerationLeavesOneSet(t *testing.T) {
	c := newTestServer(t)
	userID := uuid.MustParse(c.register())
	c.enrolTOTP()

	const requests = 4
	start := make(chan struct{})
	errs := make(chan error, requests)
	var ready sync.WaitGroup
	ready.Add(requests)
	for range requests {
		go func() {
			ready.Done()
			<-start
			_, err := c.srv.accounts.RegenerateRecoveryCodes(context.Background(), userID)
			errs <- err
		}()
	}
	ready.Wait()
	close(start)

	for range requests {
		if err := <-errs; err != nil {
			t.Fatalf("regenerate: %v", err)
		}
	}

	var remaining int64
	if err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		var err error
		remaining, err = dbgen.New(tx).CountRecoveryCodes(context.Background(), userID)
		return err
	}); err != nil {
		t.Fatalf("count recovery codes: %v", err)
	}
	if remaining != 10 {
		t.Errorf("recovery codes = %d, want 10", remaining)
	}
}

func TestDisablingTOTPRetiresEmailedCodes(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	c.enrolTOTP()
	c.plantEmailedCode(userID, "424242")

	if resp, body := c.do(http.MethodDelete, "/api/v1/auth/2fa", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("disable = %d %v", resp.StatusCode, body)
	}
	c.enrolTOTP()
	c.mustNeedSecondFactor()

	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
		"code": "424242",
	}); resp.StatusCode == http.StatusNoContent {
		t.Error("a code issued before disabling two-factor authentication still worked")
	}
}

// plantEmailedCode writes the token the mailer would have sent, so the
// verification path can be exercised without a relay.
func (c *client) plantEmailedCode(userID, code string) string {
	c.t.Helper()

	sealed, err := auth.HashPassword(code)
	if err != nil {
		c.t.Fatalf("hash code: %v", err)
	}
	id := uuid.MustParse(userID)

	if err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).CreateAuthToken(context.Background(), dbgen.CreateAuthTokenParams{
			TokenHash: []byte(sealed),
			Purpose:   dbgen.TokenPurposeSecondFactor,
			UserID:    &id,
			// Real time, not the harness's fixed clock: the query that finds
			// this row compares against the database's now().
			ExpiresAt: pgtype.Timestamptz{
				Time:  time.Now().Add(service.SecondFactorCodeLifetime),
				Valid: true,
			},
		})
		return err
	}); err != nil {
		c.t.Fatalf("plant code: %v", err)
	}
	return code
}

// TestAdminResetsALockedOutAccount covers the way back in for somebody who
// lost both their authenticator and their recovery codes.
func TestAdminResetsALockedOutAccount(t *testing.T) {
	admin := newTestServer(t)
	admin.makeAdmin(admin.register())

	locked := newTestServer(t)
	lockedID := locked.register()
	lockedEmail := emailOf(t, locked)
	locked.enrolTOTP()
	locked.mustNeedSecondFactor()

	resp, body := admin.do(http.MethodDelete, "/api/v1/admin/accounts/"+lockedID+"/2fa", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset = %d %v", resp.StatusCode, body)
	}
	if body["was_enrolled"] != true {
		t.Errorf("was_enrolled = %v, want true", body["was_enrolled"])
	}

	// Signing in now needs the password alone.
	if resp, _ := locked.do(http.MethodPost, "/api/v1/auth/logout", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout = %d", resp.StatusCode)
	}
	resp, body = locked.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": lockedEmail, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d %v", resp.StatusCode, body)
	}
	if body["second_factor_required"] != false {
		t.Errorf("second_factor_required = %v after a reset, want false", body["second_factor_required"])
	}

	// Reporting honestly on an account that had nothing to reset.
	resp, body = admin.do(http.MethodDelete, "/api/v1/admin/accounts/"+lockedID+"/2fa", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second reset = %d %v", resp.StatusCode, body)
	}
	if body["was_enrolled"] != false {
		t.Errorf("was_enrolled = %v on an account with none, want false", body["was_enrolled"])
	}
}

// TestResettingSomebodyElsesSecondFactorNeedsAnAdmin is the authorization
// boundary: this endpoint hands out a way into another person's account.
func TestResettingSomebodyElsesSecondFactorNeedsAnAdmin(t *testing.T) {
	victim := newTestServer(t)
	victimID := victim.register()
	victim.enrolTOTP()

	attacker := newTestServer(t)
	attacker.register()

	resp, _ := attacker.do(http.MethodDelete, "/api/v1/admin/accounts/"+victimID+"/2fa", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("reset by a non-admin = %d, want 403", resp.StatusCode)
	}

	// And the victim's enrolment is untouched.
	if state := totpState(victim); state["enabled"] != true {
		t.Errorf("enabled = %v after a refused reset, want true", state["enabled"])
	}
}

// emailOf reads the signed-in account's address, for a test that has to sign
// back in after signing out.
func emailOf(t *testing.T, c *client) string {
	t.Helper()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	return me["user"].(map[string]any)["email"].(string)
}

// A six-digit code has a million values and the password is already behind
// it, so wrong ones are counted on the account.
func TestWrongSecondFactorCodesAreLimited(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/begin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}
	secret := body["secret"].(string)
	if resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/confirm", map[string]any{
		"code": totpCode(t, c, secret),
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm = %d %v", resp.StatusCode, body)
	}
	c.mustNeedSecondFactor()

	verify := func(code string) int {
		resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{"code": code})
		return resp.StatusCode
	}

	for i := range 5 {
		if got := verify("not-a-code"); got != http.StatusBadRequest {
			t.Fatalf("wrong code %d = %d, want 400", i+1, got)
		}
	}
	if got := verify("not-a-code"); got != http.StatusTooManyRequests {
		t.Fatalf("sixth wrong code = %d, want 429", got)
	}

	// The right code is refused too, or the limit would only slow a guesser
	// down by the codes they got wrong.
	c.clock.Advance(time.Minute)
	if got := verify(totpCode(t, c, secret)); got != http.StatusTooManyRequests {
		t.Fatalf("correct code inside the lockout = %d, want 429", got)
	}

	c.clock.Advance(15 * time.Minute)
	if got := verify(totpCode(t, c, secret)); got != http.StatusNoContent {
		t.Fatalf("correct code after the lockout = %d, want 204", got)
	}
}

// A success clears the count, so occasional typos do not add up to a lockout.
func TestSecondFactorSuccessClearsTheFailureCount(t *testing.T) {
	c := newTestServer(t)
	c.register()
	recovery := c.enrolTOTP()

	for round := range 2 {
		c.mustNeedSecondFactor()
		for range 4 {
			if resp, _ := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
				"code": "not-a-code",
			}); resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("round %d: wrong code = %d, want 400", round, resp.StatusCode)
			}
		}
		if resp, body := c.do(http.MethodPost, "/api/v1/auth/2fa/verify", map[string]any{
			"code": recovery[round],
		}); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("round %d: recovery code = %d %v, want 204", round, resp.StatusCode, body)
		}
	}
}
