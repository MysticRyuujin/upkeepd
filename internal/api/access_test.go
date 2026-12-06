package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/config"
)

func inviteOnly() config.AccessEnv {
	return config.AccessEnv{
		Registration:      config.RegistrationInvite,
		HouseholdCreation: config.HouseholdCreationAnyone,
	}
}

// register posts a registration without logging in, so a refusal can be read.
func (c *client) tryRegister(email string, invite string) (*http.Response, map[string]any) {
	c.t.Helper()
	body := map[string]any{
		"email": email, "display_name": "Invited", "password": "a-long-enough-password",
	}
	if invite != "" {
		body["invite_token"] = invite
	}
	return c.do(http.MethodPost, "/api/v1/auth/register", body)
}

func TestRegistrationClosedRefusesEveryone(t *testing.T) {
	c := newTestServerWithAccess(t, config.AccessEnv{
		Registration:      config.RegistrationClosed,
		HouseholdCreation: config.HouseholdCreationAnyone,
	})

	resp, body := c.tryRegister(uuid.NewString()+"@example.com", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("register on a closed instance = %d %v, want 403", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "registration_closed" {
		t.Errorf("code = %v, want registration_closed", code)
	}
}

func TestInviteOnlyRefusesRegistrationWithoutOne(t *testing.T) {
	c := newTestServerWithAccess(t, inviteOnly())

	resp, body := c.tryRegister(uuid.NewString()+"@example.com", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("register with no invitation = %d %v, want 403", resp.StatusCode, body)
	}
	// Distinct from registration_closed: this one tells the person what to
	// go and find.
	if code := body["error"].(map[string]any)["code"]; code != "registration_needs_invite" {
		t.Errorf("code = %v, want registration_needs_invite", code)
	}
}

// setUpInvite builds a household on an open instance and returns an invitation
// into it, plus a client pointed at the same database with invites required.
func setUpInvite(t *testing.T, email string) (*client, string) {
	t.Helper()
	host := newTestServer(t)
	host.register()
	hh := host.createHousehold()
	invite := host.seedInvite(hh, email, "member")

	guest := newTestServerWithAccess(t, inviteOnly())
	return guest, invite
}

func TestInviteRegistersAndJoinsInOneStep(t *testing.T) {
	email := uuid.NewString() + "@example.com"
	guest, invite := setUpInvite(t, email)

	resp, body := guest.tryRegister(email, invite)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register with an invitation = %d %v, want 201", resp.StatusCode, body)
	}

	guest.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	_, me := guest.do(http.MethodGet, "/api/v1/me", nil)

	households := me["households"].([]any)
	if len(households) != 1 {
		t.Fatalf("households = %v, want the invited one", households)
	}
	if role := households[0].(map[string]any)["role"]; role != "member" {
		t.Errorf("role = %v, want the role the invitation named", role)
	}
	// Following an emailed link proves the address, so no second message.
	if verified := me["user"].(map[string]any)["email_verified"]; verified != true {
		t.Errorf("email_verified = %v, want true", verified)
	}
}

func TestInviteCannotBeUsedByAnotherAddress(t *testing.T) {
	guest, invite := setUpInvite(t, uuid.NewString()+"@example.com")

	resp, body := guest.tryRegister(uuid.NewString()+"@example.com", invite)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("register under a different address = %d %v, want 403", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "invite_wrong_recipient" {
		t.Errorf("code = %v, want invite_wrong_recipient", code)
	}
}

func TestInviteIsSpentByTheRegistrationThatUsedIt(t *testing.T) {
	email := uuid.NewString() + "@example.com"
	guest, invite := setUpInvite(t, email)

	if resp, body := guest.tryRegister(email, invite); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first registration = %d %v", resp.StatusCode, body)
	}

	resp, body := guest.tryRegister(uuid.NewString()+"@example.com", invite)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("replayed invitation = %d %v, want 410", resp.StatusCode, body)
	}
}

// TestFailedRegistrationLeavesNoAccount covers the transaction: the invitation
// and the account are written together, so a refusal cannot leave one behind.
func TestFailedRegistrationLeavesNoAccount(t *testing.T) {
	email := uuid.NewString() + "@example.com"
	guest, invite := setUpInvite(t, email)

	// Too short, so it fails after the invitation has been read.
	resp, _ := guest.do(http.MethodPost, "/api/v1/auth/register", map[string]any{
		"email": email, "display_name": "Invited",
		"password": "short", "invite_token": invite,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("short password = %d, want 400", resp.StatusCode)
	}

	var exists bool
	if err := guest.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT exists(SELECT 1 FROM users WHERE email_norm = lower($1))`,
			email).Scan(&exists)
	}); err != nil {
		t.Fatalf("look for the account: %v", err)
	}
	if exists {
		t.Error("a failed registration left an account behind")
	}

	// And the invitation still works.
	if resp, body := guest.tryRegister(email, invite); resp.StatusCode != http.StatusCreated {
		t.Fatalf("retry with the same invitation = %d %v, want 201", resp.StatusCode, body)
	}
}

func TestAuthOptionsReportsTheRegistrationMode(t *testing.T) {
	c := newTestServerWithAccess(t, inviteOnly())

	_, body := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if mode := body["registration"]; mode != config.RegistrationInvite {
		t.Errorf("registration = %v, want %q", mode, config.RegistrationInvite)
	}
}

func TestHouseholdCreationCanBeLimitedToAdmins(t *testing.T) {
	c := newTestServerWithAccess(t, config.AccessEnv{
		Registration:      config.RegistrationOpen,
		HouseholdCreation: config.HouseholdCreationAdmins,
	})
	userID := c.register()

	// Both doors, or the import is a way around the one that is guarded.
	create := map[string]any{"name": "Not allowed", "timezone": "UTC"}
	for name, call := range map[string]func() *http.Response{
		"create": func() *http.Response {
			resp, _ := c.do(http.MethodPost, "/api/v1/households", create)
			return resp
		},
		"import": func() *http.Response {
			resp, _ := c.do(http.MethodPost, "/api/v1/households/import",
				map[string]any{"household": create})
			return resp
		},
	} {
		t.Run(name, func(t *testing.T) {
			// ErrForbidden reads as not_found, so an id cannot be probed.
			if resp := call(); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s as a plain user = %d, want 404", name, resp.StatusCode)
			}
		})
	}

	c.grantAdmin(userID)
	if resp, body := c.do(http.MethodPost, "/api/v1/households", create); resp.StatusCode != http.StatusCreated {
		t.Errorf("create as an administrator = %d %v, want 201", resp.StatusCode, body)
	}
}

// seedAccess stores an access policy the way the admin screen would, for the
// tests that need an instance to be open before they can create an account on
// it. Written directly because saving it needs an administrator, and making
// one needs an account.
func (c *client) seedAccess(registration, householdCreation string) {
	c.t.Helper()
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`INSERT INTO instance_settings (name, config) VALUES ('access', $1)
			 ON CONFLICT (name) DO UPDATE SET config = EXCLUDED.config`,
			map[string]string{
				"registration":       registration,
				"household_creation": householdCreation,
			})
		return err
	}); err != nil {
		c.t.Fatalf("seed access: %v", err)
	}
}

func TestAdminChangesTheAccessPolicy(t *testing.T) {
	c := newTestServerWithAccess(t, config.AccessEnv{})
	c.seedAccess(config.RegistrationOpen, config.HouseholdCreationAnyone)
	c.grantAdmin(c.register())

	resp, body := c.do(http.MethodPut, "/api/v1/admin/settings/access", map[string]any{
		"registration": "closed", "household_creation": "admins",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save access = %d %v", resp.StatusCode, body)
	}
	access := body["access"].(map[string]any)
	if access["registration"] != "closed" || access["household_creation"] != "admins" {
		t.Errorf("access = %v, want what was just saved", access)
	}
	if access["registration_from_env"] != false {
		t.Errorf("registration_from_env = %v, want false when nothing pins it", access["registration_from_env"])
	}

	// It took effect, rather than only being stored.
	if resp, _ := c.tryRegister(uuid.NewString()+"@example.com", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("register after closing = %d, want 403", resp.StatusCode)
	}
}

func TestAnEnvironmentPinLocksOnlyItsOwnField(t *testing.T) {
	// Pinned open, so an account can still be made to administer with.
	c := newTestServerWithAccess(t, config.AccessEnv{Registration: config.RegistrationOpen})
	c.grantAdmin(c.register())

	_, over := c.do(http.MethodGet, "/api/v1/admin", nil)
	shown := over["access"].(map[string]any)
	if shown["registration_from_env"] != true || shown["household_creation_from_env"] != false {
		t.Errorf("from_env flags = %v, want registration pinned and household creation free", shown)
	}

	resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/access", map[string]any{
		"registration": "closed", "household_creation": "anyone",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("changing the pinned field = %d, want 400", resp.StatusCode)
	}

	resp, body := c.do(http.MethodPut, "/api/v1/admin/settings/access", map[string]any{
		"registration": "open", "household_creation": "admins",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("changing the free field = %d %v, want 200", resp.StatusCode, body)
	}
	if hc := body["access"].(map[string]any)["household_creation"]; hc != "admins" {
		t.Errorf("household_creation = %v, want admins", hc)
	}
}
