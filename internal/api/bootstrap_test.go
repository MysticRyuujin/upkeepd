package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// withoutAdministrators runs fn against an instance that has none.
//
// Every test in this package shares one database, and the bootstrap decision
// is instance-wide, so "a fresh instance" has to be staged rather than found.
// The accounts are disabled and put back rather than deleted, because other
// tests own them. Safe because nothing here calls t.Parallel.
func withoutAdministrators(t *testing.T, c *client, fn func()) {
	t.Helper()
	ctx := context.Background()

	var restore []uuid.UUID
	if err := c.db.Unscoped(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`UPDATE users SET disabled_at = now()
			 WHERE is_admin AND disabled_at IS NULL RETURNING id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			restore = append(restore, id)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("stage an instance with no administrator: %v", err)
	}

	t.Cleanup(func() {
		if err := c.db.Unscoped(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`UPDATE users SET disabled_at = NULL WHERE id = ANY($1)`, restore)
			return err
		}); err != nil {
			t.Fatalf("restore the administrators: %v", err)
		}
	})

	fn()
}

func adminConfig(email string) config.Admin {
	return config.Admin{Email: email, DisplayName: "Administrator"}
}

func TestBootstrapCreatesAnAdministrator(t *testing.T) {
	c := newTestServer(t)
	email := uuid.NewString() + "@example.com"

	withoutAdministrators(t, c, func() {
		result, err := c.srv.accounts.EnsureBootstrapAdmin(
			context.Background(), adminConfig(email))
		if err != nil {
			t.Fatalf("EnsureBootstrapAdmin: %v", err)
		}
		if !result.Created {
			t.Fatalf("Created = false, want an account to have been made")
		}
		if result.Password == "" {
			t.Fatal("no password was reported, so the operator has no way in")
		}

		// The generated password is the way in, and it works.
		resp, body := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": result.Password,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login with the generated password: %d %v", resp.StatusCode, body)
		}

		_, me := c.do(http.MethodGet, "/api/v1/me", nil)
		user := me["user"].(map[string]any)
		if user["is_admin"] != true {
			t.Errorf("is_admin = %v, want true", user["is_admin"])
		}
		// Logged in full, so it is a way in rather than a credential to keep.
		if user["must_change_password"] != true {
			t.Errorf("must_change_password = %v, want true", user["must_change_password"])
		}
	})
}

func TestBootstrapUsesTheConfiguredPassword(t *testing.T) {
	c := newTestServer(t)
	email := uuid.NewString() + "@example.com"
	const password = "a-configured-long-password"

	withoutAdministrators(t, c, func() {
		cfg := adminConfig(email)
		cfg.Password = password

		result, err := c.srv.accounts.EnsureBootstrapAdmin(context.Background(), cfg)
		if err != nil {
			t.Fatalf("EnsureBootstrapAdmin: %v", err)
		}
		// An operator's own password came from a file. Reporting it back would
		// put it in the log for no reason.
		if result.Password != "" {
			t.Error("a configured password was reported back for logging")
		}

		resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login with the configured password: %d", resp.StatusCode)
		}
		_, me := c.do(http.MethodGet, "/api/v1/me", nil)
		if must := me["user"].(map[string]any)["must_change_password"]; must != false {
			t.Errorf("must_change_password = %v, want false for a chosen password", must)
		}
	})
}

func TestBootstrapRejectsAShortPassword(t *testing.T) {
	c := newTestServer(t)
	cfg := adminConfig(uuid.NewString() + "@example.com")
	cfg.Password = "short"

	// Inside the staged instance, because the password is only read on the
	// path that creates an account. Refusing to start over one that would
	// never be used is its own failure, covered by
	// TestBootstrapIgnoresAStalePasswordForAnExistingAccount.
	withoutAdministrators(t, c, func() {
		if _, err := c.srv.accounts.EnsureBootstrapAdmin(context.Background(), cfg); err == nil {
			t.Fatal("a short UPKEEPD_ADMIN_PASSWORD was accepted")
		}
	})
}

func TestBootstrapPromotesTheConfiguredAccount(t *testing.T) {
	c := newTestServer(t)
	c.register()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	email := me["user"].(map[string]any)["email"].(string)

	result, err := c.srv.accounts.EnsureBootstrapAdmin(
		context.Background(), adminConfig(email))
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	if !result.Promoted {
		t.Errorf("Promoted = false, want the named account to be granted admin")
	}

	_, me = c.do(http.MethodGet, "/api/v1/me", nil)
	if admin := me["user"].(map[string]any)["is_admin"]; admin != true {
		t.Errorf("is_admin = %v, want true", admin)
	}
}

func TestBootstrapRecoversAnInstanceWhoseAdminWasDisabled(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	email := me["user"].(map[string]any)["email"].(string)
	c.grantAdmin(userID)
	_, token := c.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "automation", "scopes": []string{"read"}})

	withoutAdministrators(t, c, func() {
		// The account above is now disabled along with every other admin,
		// which is the state an instance is locked out in. The disable skips
		// token revocation, as an older version's did.
		result, err := c.srv.accounts.EnsureBootstrapAdmin(
			context.Background(), adminConfig(email))
		if err != nil {
			t.Fatalf("EnsureBootstrapAdmin: %v", err)
		}
		if !result.Promoted {
			t.Fatalf("Promoted = false, want the disabled administrator re-enabled")
		}

		resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": "a-long-enough-password",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login after recovery: %d, want the original password to still work",
				resp.StatusCode)
		}
		if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token["token"].(string)); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token from before the disable = %d, want 401", resp.StatusCode)
		}
	})
}

func TestBootstrapDoesNothingWhenAnAdministratorExists(t *testing.T) {
	c := newTestServer(t)
	c.grantAdmin(c.register())

	unknown := uuid.NewString() + "@example.com"
	result, err := c.srv.accounts.EnsureBootstrapAdmin(
		context.Background(), adminConfig(unknown))
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	if result.Created || result.Promoted {
		t.Errorf("result = %+v, want no change on an instance that has an admin", result)
	}

	// No account was made for the configured address, so a later restart
	// cannot hand a way in to somebody who reads the compose file. Asserted
	// against the table rather than by attempting a login: a deliberate
	// failure counts towards the per-address throttle every test here shares.
	var exists bool
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT exists(SELECT 1 FROM users WHERE email_norm = lower($1))`,
			unknown).Scan(&exists)
	}); err != nil {
		t.Fatalf("look for the configured account: %v", err)
	}
	if exists {
		t.Error("an account was created for the configured address anyway")
	}
}

func TestBootstrapLeavesAnExistingPasswordAlone(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	email := me["user"].(map[string]any)["email"].(string)
	c.grantAdmin(userID)

	cfg := adminConfig(email)
	cfg.Password = "a-different-long-password"
	if _, err := c.srv.accounts.EnsureBootstrapAdmin(context.Background(), cfg); err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}

	// A restart must not undo a password the administrator changed in the app.
	resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the original password stopped working: %d", resp.StatusCode)
	}
}

func TestChangePasswordKeepsTheCallerSignedIn(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/auth/password/change", map[string]string{
		"current_password": "a-long-enough-password",
		"new_password":     "an-even-longer-password",
	})
	if resp.StatusCode != http.StatusNoContent {
		c.t.Fatalf("change password: %d %v", resp.StatusCode, body)
	}

	// The session that made the change survives it.
	if resp, _ := c.do(http.MethodGet, "/api/v1/me", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /me after changing the password = %d, want 200", resp.StatusCode)
	}

	resp, _ = c.do(http.MethodPost, "/api/v1/auth/password/change", map[string]string{
		"current_password": "a-long-enough-password",
		"new_password":     "yet-another-long-password",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("reusing the old password = %d, want 401", resp.StatusCode)
	}
}

func TestChangePasswordRejectsAShortOne(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, _ := c.do(http.MethodPost, "/api/v1/auth/password/change", map[string]string{
		"current_password": "a-long-enough-password",
		"new_password":     "short",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a short new password = %d, want 400", resp.StatusCode)
	}
}

func TestChangePasswordClearsTheForcedFlag(t *testing.T) {
	c := newTestServer(t)
	email := uuid.NewString() + "@example.com"

	withoutAdministrators(t, c, func() {
		result, err := c.srv.accounts.EnsureBootstrapAdmin(
			context.Background(), adminConfig(email))
		if err != nil {
			t.Fatalf("EnsureBootstrapAdmin: %v", err)
		}

		c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": result.Password,
		})
		resp, body := c.do(http.MethodPost, "/api/v1/auth/password/change", map[string]string{
			"current_password": result.Password,
			"new_password":     "a-chosen-long-password",
		})
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("change password: %d %v", resp.StatusCode, body)
		}

		_, me := c.do(http.MethodGet, "/api/v1/me", nil)
		if must := me["user"].(map[string]any)["must_change_password"]; must != false {
			t.Errorf("must_change_password = %v after changing it, want false", must)
		}
	})
}

// TestBootstrapWorksWithTheShippedDefaults is the case every other test here
// skips by naming an address: an operator who sets no UPKEEPD_ADMIN_* at all.
// The default address has to pass NormalizeEmail, or the server refuses to
// start on a fresh instance.
func TestBootstrapWorksWithTheShippedDefaults(t *testing.T) {
	c := newTestServer(t)

	withoutAdministrators(t, c, func() {
		var loaded config.Admin
		loadDefaultAdmin(t, &loaded)

		// Not asserted as Created: the package shares one database, so a
		// second run finds the account this one made and promotes it. What
		// matters is that it does not fail, and that an administrator who can
		// sign in exists afterwards.
		if _, err := c.srv.accounts.EnsureBootstrapAdmin(context.Background(), loaded); err != nil {
			t.Fatalf("EnsureBootstrapAdmin with the shipped defaults: %v", err)
		}

		var admin bool
		if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(),
				`SELECT is_admin AND disabled_at IS NULL FROM users
				 WHERE email_norm = lower($1)`, config.DefaultAdminEmail).Scan(&admin)
		}); err != nil {
			t.Fatalf("look for the default administrator: %v", err)
		}
		if !admin {
			t.Error("the default address is not an enabled administrator afterwards")
		}
	})
}

// TestBootstrapIgnoresAStalePasswordForAnExistingAccount covers the restart
// case: the environment still carries a password that is too short, but the
// account already exists so it would never be used. Refusing to start there
// locks the operator out of an instance that was working.
func TestBootstrapIgnoresAStalePasswordForAnExistingAccount(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	email := me["user"].(map[string]any)["email"].(string)
	c.grantAdmin(userID)

	cfg := adminConfig(email)
	cfg.Password = "short"

	if _, err := c.srv.accounts.EnsureBootstrapAdmin(context.Background(), cfg); err != nil {
		t.Fatalf("a stale password blocked startup for an existing account: %v", err)
	}
}

// TestAGeneratedPasswordFreezesTheAccount is the part a screen cannot do. The
// password was written to a log, so anything still holding it must be able to
// replace it and nothing else, whether or not it uses the browser.
func TestAGeneratedPasswordFreezesTheAccount(t *testing.T) {
	c := newTestServer(t)
	email := uuid.NewString() + "@example.com"

	withoutAdministrators(t, c, func() {
		result, err := c.srv.accounts.EnsureBootstrapAdmin(
			context.Background(), adminConfig(email))
		if err != nil {
			t.Fatalf("EnsureBootstrapAdmin: %v", err)
		}
		c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": result.Password,
		})

		frozen := []struct{ method, path string }{
			{http.MethodGet, "/api/v1/admin/accounts"},
			{http.MethodPost, "/api/v1/tokens"},
			{http.MethodGet, "/api/v1/agenda"},
			{http.MethodPost, "/api/v1/households"},
			{http.MethodPatch, "/api/v1/me"},
		}
		for _, route := range frozen {
			resp, body := c.do(route.method, route.path, map[string]any{})
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s = %d, want 403 while a change is outstanding",
					route.method, route.path, resp.StatusCode)
				continue
			}
			if code := body["error"].(map[string]any)["code"]; code != "password_change_required" {
				t.Errorf("%s %s code = %v, want password_change_required",
					route.method, route.path, code)
			}
		}

		// The two that stay open, or there is no way out of the freeze.
		if resp, _ := c.do(http.MethodGet, "/api/v1/me", nil); resp.StatusCode != http.StatusOK {
			t.Errorf("GET /me while frozen = %d, want 200", resp.StatusCode)
		}
		resp, body := c.do(http.MethodPost, "/api/v1/auth/password/change", map[string]string{
			"current_password": result.Password,
			"new_password":     "a-chosen-long-password",
		})
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("change password while frozen = %d %v", resp.StatusCode, body)
		}

		// Thawed.
		if resp, _ := c.do(http.MethodGet, "/api/v1/agenda", nil); resp.StatusCode != http.StatusOK {
			t.Errorf("GET /agenda after the change = %d, want 200", resp.StatusCode)
		}
	})
}

// TestAFrozenAccountCannotMintATokenToEscape closes the obvious way around the
// freeze: create a token, then use the token instead of the browser.
func TestAFrozenAccountCannotMintATokenToEscape(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "before", "scopes": []string{"read", "write", "admin"},
	})
	token := body["token"].(string)

	// The flag an administrator's reset, or a generated bootstrap password,
	// would leave behind.
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE credentials SET must_change = true WHERE user_id = $1`, userID)
		return err
	}); err != nil {
		t.Fatalf("set must_change: %v", err)
	}

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/agenda", token); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a token minted before the freeze = %d, want 403", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "escape", "scopes": []string{"read"},
	}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("minting a new token while frozen = %d, want 403", resp.StatusCode)
	}
}

// loadDefaultAdmin fills in what config.Load would produce with no
// UPKEEPD_ADMIN_* set, without reaching for the whole configuration loader.
func loadDefaultAdmin(t *testing.T, into *config.Admin) {
	t.Helper()
	*into = config.Admin{
		Email:       config.DefaultAdminEmail,
		DisplayName: "Administrator",
	}
}

// Startup promotes whichever account holds UPKEEPD_ADMIN_EMAIL, so no account
// may take that address in the app.
func TestTheConfiguredAdminAddressIsReserved(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()

	// An administrator already exists, so startup creates nothing and the
	// configured address is free for the taking.
	operator := c.secondClient()
	operator.grantAdmin(operator.register())

	configured := "admin-" + uuid.NewString() + "@upkeepd.local"
	if _, err := c.srv.accounts.WithConfiguredAdmin(configured); err != nil {
		t.Fatalf("WithConfiguredAdmin: %v", err)
	}
	if _, err := c.srv.profiles.WithConfiguredAdmin(configured); err != nil {
		t.Fatalf("WithConfiguredAdmin: %v", err)
	}

	c.register()
	for _, address := range []string{configured, "  " + strings.ToUpper(configured)} {
		resp, body := c.do(http.MethodPatch, "/api/v1/me", map[string]any{"email": address})
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("change email to %q = %d %v, want 409", address, resp.StatusCode, body)
		}
		if code := body["error"].(map[string]any)["code"]; code != "email_reserved" {
			t.Errorf("code = %v, want email_reserved", code)
		}
	}

	if resp, body := c.secondClient().do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": configured, "display_name": "Mallory", "password": "a-long-enough-password",
	}); resp.StatusCode != http.StatusConflict {
		t.Errorf("register with the configured address = %d %v, want 409", resp.StatusCode, body)
	}

	if _, _, err := c.srv.accounts.LinkOIDC(ctx, auth.Claims{
		Issuer: "https://idp.example", Subject: "mallory-" + uuid.NewString(),
		Email: configured, EmailVerified: true,
	}, true, config.Access{Registration: config.RegistrationOpen}, ""); !errors.Is(err, service.ErrEmailReserved) {
		t.Errorf("SSO sign-up with the configured address = %v, want ErrEmailReserved", err)
	}

	result, err := c.srv.accounts.EnsureBootstrapAdmin(ctx, adminConfig(configured))
	if err != nil {
		t.Fatalf("EnsureBootstrapAdmin: %v", err)
	}
	if result.Promoted {
		t.Error("a restart promoted an account, so one took the configured address")
	}
	if admin := c.me()["is_admin"]; admin != false {
		t.Errorf("is_admin = %v, want false", admin)
	}
}
