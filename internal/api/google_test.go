package api

import (
	"net/http"
	"testing"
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
