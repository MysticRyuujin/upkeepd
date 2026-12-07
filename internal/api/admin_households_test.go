package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// orphan strips every membership from a household, reproducing the state that
// nothing else can reach: every household-scoped policy keys on membership, so
// after this the household has no route of its own left.
//
// Scoped to the household, not Unscoped. member_write admits nothing without
// one, so an unscoped delete matches no rows and reports success, and the test
// would then be asserting against a household that still had all its members.
func (c *client) orphan(householdID string) {
	c.t.Helper()
	ctx := context.Background()
	if err := c.db.InHousehold(ctx, uuid.MustParse(householdID), func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`DELETE FROM household_members WHERE household_id = $1`, householdID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			c.t.Fatal("orphan removed no memberships: the household was already empty")
		}
		return nil
	}); err != nil {
		c.t.Fatalf("orphan household: %v", err)
	}
}

// TestAdminReclaimsAnOrphanedHousehold is the whole point of the registry.
func TestAdminReclaimsAnOrphanedHousehold(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(owner)

	// Nobody is left in it. The household's own routes are now unreachable,
	// even to the account that made it.
	c.orphan(householdID)

	resp, _ := c.do(http.MethodGet, "/api/v1/households/"+householdID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("orphaned household still reachable by its own route: %d", resp.StatusCode)
	}

	// The registry can still see it, and says so.
	resp, list := c.doList(http.MethodGet, "/api/v1/admin/households", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list households: %d %v", resp.StatusCode, list)
	}
	var found map[string]any
	for _, row := range list {
		if row["id"] == householdID {
			found = row
		}
	}
	if found == nil {
		t.Fatal("the registry did not list the orphaned household")
	}
	if found["orphaned"] != true {
		t.Errorf("orphaned = %v, want true", found["orphaned"])
	}
	if found["members"].(float64) != 0 {
		t.Errorf("members = %v, want 0", found["members"])
	}

	// Granting a member makes it reachable again.
	resp, body := c.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/members",
		map[string]any{"user_id": owner, "role": "owner"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add member: %d %v", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodGet, "/api/v1/households/"+householdID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("household still unreachable after a grant: %d %v", resp.StatusCode, body)
	}
}

// TestAdminDeletesAnOrphanedHousehold covers the other recovery: a household
// nobody wants back. Its own delete route needs an owner, and there is none.
func TestAdminDeletesAnOrphanedHousehold(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(owner)
	c.orphan(householdID)

	// The name is required, exactly as on the household's own delete route.
	resp, _ := c.do(http.MethodDelete,
		"/api/v1/admin/households/"+householdID+"?confirm_name=Wrong", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete with a wrong name: %d, want 409", resp.StatusCode)
	}

	resp, _ = c.do(http.MethodDelete,
		"/api/v1/admin/households/"+householdID+"?confirm_name=Test+House", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d, want 204", resp.StatusCode)
	}

	_, list := c.doList(http.MethodGet, "/api/v1/admin/households", nil)
	for _, row := range list {
		if row["id"] == householdID {
			t.Fatal("the household survived its delete")
		}
	}
}

// TestAdminAddMemberDoesNotDemoteAnOwner pins the guard on the upsert. AddMember
// is ON CONFLICT DO UPDATE SET role, so adding an existing sole owner as a
// member would silently strip the household of its last owner.
func TestAdminAddMemberDoesNotDemoteAnOwner(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(owner)

	resp, body := c.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/members",
		map[string]any{"user_id": owner, "role": "member"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("adding an existing member: %d %v, want 409", resp.StatusCode, body)
	}

	_, members := c.doList(http.MethodGet,
		"/api/v1/admin/households/"+householdID+"/members", nil)
	if len(members) != 1 || members[0]["role"] != "owner" {
		t.Fatalf("membership changed: %v", members)
	}
}

// TestAdminCannotDemoteTheLastOwner keeps the invariant in force for an
// administrator too. Repair is granting an owner, not removing the last one.
func TestAdminCannotDemoteTheLastOwner(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(owner)

	resp, body := c.do(http.MethodPatch,
		"/api/v1/admin/households/"+householdID+"/members/"+owner,
		map[string]any{"role": "member"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("demoting the last owner: %d %v, want 409", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodDelete,
		"/api/v1/admin/households/"+householdID+"/members/"+owner, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("removing the last owner: %d %v, want 409", resp.StatusCode, body)
	}
}

// TestAdminNeedsAGrantToReadHouseholdData is the boundary the whole design
// rests on: the registry is always available, the contents are not.
func TestAdminNeedsAGrantToReadHouseholdData(t *testing.T) {
	c := newTestServer(t)

	// A household belonging to somebody else entirely.
	c.register()
	householdID := c.createHousehold()

	// A second account, an administrator, in no household at all.
	admin := c.secondClient()
	admin.grantAdmin(admin.register())

	// The registry sees that the household exists.
	resp, list := admin.doList(http.MethodGet, "/api/v1/admin/households", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list households: %d", resp.StatusCode)
	}
	var seen bool
	for _, row := range list {
		if row["id"] == householdID {
			seen = true
		}
	}
	if !seen {
		t.Fatal("the registry did not list the household")
	}

	// It does not see what is in it.
	resp, _ = admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/assets", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("assets readable without a grant: %d, want 404", resp.StatusCode)
	}

	// Opening the household requires a reason, and then it does.
	resp, body := admin.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/open", map[string]any{"reason": ""})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("open with no reason: %d %v, want 400", resp.StatusCode, body)
	}

	resp, body = admin.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/open",
		map[string]any{"reason": "Recovering a household after a support request"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("open: %d %v", resp.StatusCode, body)
	}

	resp, body = admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/assets", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("assets unreadable with a grant: %d %v", resp.StatusCode, body)
	}

	// The household's own members can see that it happened, and why.
	_, entries := c.doList(http.MethodGet, "/api/v1/households/"+householdID+"/audit", nil)
	var opened map[string]any
	for _, e := range entries {
		if e["action"] == "admin.household.open" {
			opened = e
		}
	}
	if opened == nil {
		t.Fatal("opening the household left no entry in its own audit log")
	}
	if opened["by_instance_admin"] != true {
		t.Errorf("by_instance_admin = %v, want true", opened["by_instance_admin"])
	}
	detail, _ := opened["detail"].(map[string]any)
	if detail["reason"] != "Recovering a household after a support request" {
		t.Errorf("reason not recorded: %v", detail)
	}

	// Closing it shuts the door again.
	resp, _ = admin.do(http.MethodDelete, "/api/v1/admin/households/"+householdID+"/open", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("close: %d", resp.StatusCode)
	}
	resp, _ = admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/assets", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("assets still readable after closing: %d, want 404", resp.StatusCode)
	}
}

// TestGrantDoesNotCoverWhatOutlivesIt pins the refusals. Each of these would
// leave something behind after the window closed, so each needs real
// membership rather than the grant's owner role.
func TestGrantDoesNotCoverWhatOutlivesIt(t *testing.T) {
	c := newTestServer(t)

	member := c.register()
	householdID := c.createHousehold()

	admin := c.secondClient()
	adminID := admin.register()
	admin.grantAdmin(adminID)

	resp, body := admin.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/open",
		map[string]any{"reason": "Checking a reported problem"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("open: %d %v", resp.StatusCode, body)
	}

	// Reading is fine.
	if resp, _ := admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/tasks", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("tasks unreadable with a grant: %d", resp.StatusCode)
	}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"invite", http.MethodPost, "/invites", map[string]any{"email": "x@example.com", "role": "owner"}},
		{"change a role", http.MethodPatch, "/members/" + member, map[string]any{"role": "member"}},
		{"remove a member", http.MethodDelete, "/members/" + member, nil},
		{"delete the household", http.MethodDelete, "/?confirm_name=Test+House", nil},
		{"export the household", http.MethodGet, "/export", nil},
		// The URL is the credential and a private feed carries completion
		// links, so one minted during the window still reads the agenda and
		// ticks chores off long after the window shut.
		{"create a calendar feed", http.MethodPost, "/feeds",
			map[string]any{"name": "Borrowed", "scope": "household", "visibility": "private"}},
	} {
		resp, body := admin.do(tc.method, "/api/v1/households/"+householdID+tc.path, tc.body)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", tc.name, resp.StatusCode, body)
			continue
		}
		code, _ := body["error"].(map[string]any)["code"]
		if code != "grant_insufficient" {
			t.Errorf("%s: code %v, want grant_insufficient", tc.name, code)
		}
	}
}

// TestHouseholdAdminRoutesRefuseAnAPIToken keeps a long-lived credential from
// carrying access to every household. Refused at the routes that issue a grant
// as well as at the ones that use it, or excluding it from one would be a
// formality.
func TestHouseholdAdminRoutesRefuseAnAPIToken(t *testing.T) {
	c := newTestServer(t)

	userID := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(userID)

	resp, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "automation", "scopes": []string{"read", "write", "admin"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create token: %d %v", resp.StatusCode, body)
	}
	token := body["token"].(string)

	// The account routes still work from a token: administering accounts is
	// not the same thing as reaching into a household.
	if resp, _ := c.bearer(http.MethodGet, "/api/v1/admin/accounts", token); resp.StatusCode != http.StatusOK {
		t.Errorf("account list from a token: %d, want 200", resp.StatusCode)
	}

	for _, path := range []string{
		"/api/v1/admin/households",
		"/api/v1/admin/audit",
		"/api/v1/admin/households/" + householdID,
	} {
		if resp, _ := c.bearer(http.MethodGet, path, token); resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s from a token: %d, want 403", path, resp.StatusCode)
		}
	}

	resp, _ = c.bearer(http.MethodPost, "/api/v1/admin/households/"+householdID+"/open", token)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("opening a household from a token: %d, want 403", resp.StatusCode)
	}
}

// TestAdminAuditRecordsWhatAdministrationDid covers the instance-wide log,
// including the one entry that has to outlive its household.
func TestAdminAuditRecordsWhatAdministrationDid(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(owner)
	c.orphan(householdID)

	if resp, body := c.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/members",
		map[string]any{"user_id": owner, "role": "owner"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add member: %d %v", resp.StatusCode, body)
	}

	// The log is instance-wide and the test database is shared, so match on
	// this household rather than on the action alone: another test's entries
	// would otherwise satisfy the assertion.
	if _, ok := c.adminAudit(householdID)["admin.member.add"]; !ok {
		t.Error("adding a member left no audit entry")
	}

	if resp, _ := c.do(http.MethodDelete,
		"/api/v1/admin/households/"+householdID+"?confirm_name=Test+House", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete household: %d", resp.StatusCode)
	}

	after := c.adminAudit(householdID)

	// Everything keyed on the household went with it, which is the point of
	// the cascade: the household's history is part of the household.
	if _, ok := after["admin.member.add"]; ok {
		t.Error("the member entry outlived its household, so the cascade did not run")
	}

	// The record of the deletion has to survive it, so it is written with no
	// household id at all and carries the identity in its detail instead.
	deleted, ok := after["admin.household.delete"]
	if !ok {
		t.Fatal("the household delete left no audit entry: it was cascaded away")
	}
	if deleted["household_id"] != nil {
		t.Errorf("household_id = %v, want null so the row survives", deleted["household_id"])
	}
	detail, _ := deleted["detail"].(map[string]any)
	if detail["household_name"] != "Test House" {
		t.Errorf("the deleted household's name is not in the detail: %v", detail)
	}
}

// adminAudit reads the instance-wide log and keeps only the entries about one
// household, keyed by action.
func (c *client) adminAudit(householdID string) map[string]map[string]any {
	c.t.Helper()
	_, entries := c.doList(http.MethodGet, "/api/v1/admin/audit", nil)
	out := map[string]map[string]any{}
	for _, e := range entries {
		detail, _ := e["detail"].(map[string]any)
		if e["household_id"] == householdID || detail["household_id"] == householdID {
			out[e["action"].(string)] = e
		}
	}
	return out
}

// TestAGrantExpires is what makes the window a window. Without this the
// difference between "opened for an hour" and "opened" is a comment.
func TestAGrantExpires(t *testing.T) {
	c := newTestServer(t)

	c.register()
	householdID := c.createHousehold()

	admin := c.secondClient()
	admin.grantAdmin(admin.register())

	resp, body := admin.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/open",
		map[string]any{"reason": "Investigating a support request"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("open: %d %v", resp.StatusCode, body)
	}

	if resp, _ := admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/tasks", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("tasks unreadable inside the window: %d", resp.StatusCode)
	}

	// Still open just before the hour is up, shut just after. The service
	// clock decides, not the database's, which is what makes this testable at
	// all rather than a sleep.
	c.clock.Advance(59 * time.Minute)
	if resp, _ := admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/tasks", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("grant ended early: %d, want 200", resp.StatusCode)
	}

	c.clock.Advance(2 * time.Minute)
	if resp, _ := admin.do(http.MethodGet, "/api/v1/households/"+householdID+"/tasks", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("grant outlived its expiry: %d, want 404", resp.StatusCode)
	}
}

// TestAGrantDoesNotDisturbRealMembership covers the other half of the boundary.
//
// The refusals above are keyed on the caller not really belonging here. An
// administrator who is genuinely a member of a household must keep everything
// their own role gives them, whether or not they also hold a grant: reading the
// effective role instead of the real one locked them out of their own household
// the moment they opened it.

func TestAGrantDoesNotDisturbRealMembership(t *testing.T) {
	c := newTestServer(t)

	// Sam owns the household. The administrator is a household admin in it,
	// which is a real membership below owner: a grant that overwrote that
	// rank would lock them out of their own routes.
	sam := c.register()
	householdID := c.createHousehold()

	admin := c.secondClient()
	adminID := admin.register()
	admin.grantAdmin(adminID)

	c.grantAdmin(sam)
	if resp, body := c.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/members",
		map[string]any{"user_id": adminID, "role": "admin"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add the administrator as a household admin: %d %v", resp.StatusCode, body)
	}

	// A household admin may list members. This is the baseline.
	if resp, _ := admin.doList(http.MethodGet, "/api/v1/households/"+householdID+"/members", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("a household admin could not list members before any grant: %d", resp.StatusCode)
	}

	// Opening it is redundant for somebody who is already in it, and must
	// change nothing about what they may do.
	if resp, body := admin.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/open",
		map[string]any{"reason": "Making sure a grant does not lock me out"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("open: %d %v", resp.StatusCode, body)
	}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
		want   int
	}{
		{"list members", http.MethodGet, "/members", nil, http.StatusOK},
		{"create a feed", http.MethodPost, "/feeds",
			map[string]any{"name": "Mine", "scope": "household", "visibility": "private"},
			http.StatusCreated},
	} {
		resp, body := admin.do(tc.method, "/api/v1/households/"+householdID+tc.path, tc.body)
		if resp.StatusCode != tc.want {
			t.Errorf("%s as a real household admin holding a grant: %d %v, want %d",
				tc.name, resp.StatusCode, body, tc.want)
		}
	}
}

// TestOnlyAnAdministratorSetsTheGoogleClient covers instance-wide credentials.
//
// The mail relay and single sign-on both sit behind requireAdmin. This did not:
// any signed-in member of any household could replace the OAuth client the
// whole instance uses. Pointing it at a client they controlled would hand them
// the next household's calendar authorisation, because the consent screen the
// household sees belongs to whoever owns the client.
func TestOnlyAnAdministratorSetsTheGoogleClient(t *testing.T) {
	c := newTestServer(t)
	// The first account on an instance becomes its administrator, so the
	// ordinary member has to be a later one or this passes for the wrong
	// reason on a fresh database.
	c.register()

	member := c.secondClient()
	member.register()
	member.createHousehold()

	// An ordinary member of their own household, and nothing more.
	body := map[string]any{"client_id": "borrowed.apps.googleusercontent.com", "client_secret": "GOCSPX-borrowed"}
	if resp, out := member.do(http.MethodPut, "/api/v1/integrations/google", body); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a non-administrator set the instance Google client: %d %v, want 403", resp.StatusCode, out)
	}

	// The guide stays readable, because a household admin uses it to decide
	// whether connecting is even on offer.
	if resp, _ := member.do(http.MethodGet, "/api/v1/integrations/google", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("the setup guide is not readable by a household admin: %d", resp.StatusCode)
	}

	// An instance administrator may.
	admin := c.secondClient()
	admin.grantAdmin(admin.register())
	if resp, out := admin.do(http.MethodPut, "/api/v1/integrations/google", body); resp.StatusCode != http.StatusNoContent {
		t.Errorf("an administrator could not set the Google client: %d %v", resp.StatusCode, out)
	}
}
