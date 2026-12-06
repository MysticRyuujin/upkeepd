package api

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// TestGoogleCredentialsNeedAnAdministrator pins who may set the instance-wide
// Google OAuth client.
//
// This used to be enforced by the row itself: whoever wrote it first owned it,
// and everybody else was refused. That was standing in for an authorisation
// check the route did not have, and it was the wrong shape twice over. Any
// signed-in member could get there first, and once they had, no administrator
// could take it back.
//
// The route requires an instance administrator now, so the rule is simply that:
// administrators may, members may not, and one administrator may rotate what
// another set.
func TestGoogleCredentialsNeedAnAdministrator(t *testing.T) {
	c := newTestServer(t)

	configure := func(c *client, secret string) int {
		resp, _ := c.do(http.MethodPut, "/api/v1/integrations/google", map[string]string{
			"client_id": "client-id", "client_secret": secret,
		})
		return resp.StatusCode
	}

	first := c.secondClient()
	first.grantAdmin(first.register())
	if got := configure(first, "first-secret"); got != http.StatusNoContent {
		t.Fatalf("an administrator could not configure the client: %d", got)
	}

	// An ordinary member is refused, which is the hostile case.
	member := c.secondClient()
	member.register()
	if got := configure(member, "hostile-replacement"); got != http.StatusForbidden {
		t.Errorf("a member replaced the instance Google client: %d, want 403", got)
	}

	// A different administrator may rotate them. The old ownership rule
	// refused this, which left an instance stuck with whatever the first
	// writer set, and unable to rotate a secret that had leaked.
	second := c.secondClient()
	second.grantAdmin(second.register())
	if got := configure(second, "rotated-secret"); got != http.StatusNoContent {
		t.Errorf("a second administrator could not rotate the client: %d, want 204", got)
	}
}

// The state parameter travels in a URL, and a URL can be given to somebody
// else. The callback connects nothing unless the browser it arrives in is
// signed in as the user who started the flow.
func TestGoogleCallbackNeedsTheUserWhoStarted(t *testing.T) {
	c := newTestServer(t)
	admin := c.secondClient()
	admin.grantAdmin(admin.register())
	if resp, _ := admin.do(http.MethodPut, "/api/v1/integrations/google", map[string]string{
		"client_id": "client-id", "client_secret": "client-secret",
	}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("configure = %d", resp.StatusCode)
	}

	userID := uuid.MustParse(c.register())
	hh := c.createHousehold()
	target, err := c.srv.google.BeginAuth(
		context.Background(), uuid.MustParse(hh), userID, dbgen.CalendarSurfaceTasks)
	if err != nil {
		t.Fatalf("BeginAuth: %v", err)
	}
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	callback := "/api/v1/oauth/google/callback?code=a-code&state=" + url.QueryEscape(parsed.Query().Get("state"))

	if resp, _ := c.secondClient().fetch(http.MethodGet, callback); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("callback with no session = %d, want 401", resp.StatusCode)
	}
	victim := c.secondClient()
	victim.register()
	if resp, _ := victim.fetch(http.MethodGet, callback); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback in another user's session = %d, want 400", resp.StatusCode)
	}

	// Neither refusal spent the state, so the user who started can finish.
	var states int
	if err := c.db.InHousehold(context.Background(), []string{hh}, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT count(*) FROM oauth_states WHERE user_id = $1`, userID).Scan(&states)
	}); err != nil {
		t.Fatalf("count states: %v", err)
	}
	if states != 1 {
		t.Errorf("the flow has %d live states after two refused callbacks, want 1", states)
	}
}
