package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// putImage uploads an avatar the way the browser does.
func (c *client) putImage(path, filename, content string) (*http.Response, map[string]any) {
	c.t.Helper()

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("image", filename)
	if err != nil {
		c.t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		c.t.Fatalf("write part: %v", err)
	}
	_ = w.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, c.server.URL+path, &buf)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("PUT %s: %v", path, err)
	}
	defer resp.Body.Close()

	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

// A one-pixel PNG, so the upload path sees real image bytes rather than text
// with an image content type.
const onePixelPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde"

func TestRenameYourself(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, body := c.do(http.MethodPatch, "/api/v1/me", map[string]any{
		"display_name": "Renamed Person",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename = %d %v", resp.StatusCode, body)
	}
	if body["display_name"] != "Renamed Person" {
		t.Errorf("display_name = %v", body["display_name"])
	}

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if got := me["user"].(map[string]any)["display_name"]; got != "Renamed Person" {
		t.Errorf("after reload display_name = %v", got)
	}

	if resp, _ := c.do(http.MethodPatch, "/api/v1/me", map[string]any{
		"display_name": "   ",
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("blank name = %d, want 400", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodPatch, "/api/v1/me", map[string]any{}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty patch = %d, want 400", resp.StatusCode)
	}
}

func TestRefusedEmailChangeLeavesTheNameAlone(t *testing.T) {
	c := newTestServer(t)
	taken := c.registerEmail()

	other := c.secondClient()
	other.register()
	_, before := other.do(http.MethodGet, "/api/v1/me", nil)
	name := before["user"].(map[string]any)["display_name"]

	resp, body := other.do(http.MethodPatch, "/api/v1/me", map[string]any{
		"display_name": "Renamed Person",
		"email":        taken,
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("name and a taken address = %d %v, want 409", resp.StatusCode, body)
	}

	_, after := other.do(http.MethodGet, "/api/v1/me", nil)
	if got := after["user"].(map[string]any)["display_name"]; got != name {
		t.Errorf("display_name = %v after a refused request, want %v", got, name)
	}
}

// TestChangingYourEmailUnverifiesIt covers the rule that keeps verification
// meaningful: an address nobody has proved reachable must not inherit the old
// one's confirmed flag, or a typo silently becomes "verified".
func TestChangingYourEmailUnverifiesIt(t *testing.T) {
	c := newTestServer(t)
	c.register()

	// Confirm the original address by hand, so the flag has something to lose.
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	original := me["user"].(map[string]any)["email"].(string)

	resp, body := c.do(http.MethodPatch, "/api/v1/me", map[string]any{
		"email": "moved-" + original,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change email = %d %v", resp.StatusCode, body)
	}
	if body["email_verified"] != false {
		t.Errorf("email_verified = %v after a change, want false", body["email_verified"])
	}

	// Setting it to what it already is is a no-op worth saying so about.
	if resp, _ := c.do(http.MethodPatch, "/api/v1/me", map[string]any{
		"email": "moved-" + original,
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unchanged email = %d, want 400", resp.StatusCode)
	}
}

func TestEmailChangeRefusesAnAddressInUse(t *testing.T) {
	first := newTestServer(t)
	first.register()
	_, me := first.do(http.MethodGet, "/api/v1/me", nil)
	taken := me["user"].(map[string]any)["email"].(string)

	second := newTestServer(t)
	second.register()

	resp, body := second.do(http.MethodPatch, "/api/v1/me", map[string]any{"email": taken})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("taken address = %d %v, want 409", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "email_taken" {
		t.Errorf("code = %v, want email_taken", code)
	}
}

func TestAvatarRoundTrip(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	// Absent until one is set.
	if resp, _ := c.fetch(http.MethodGet, "/api/v1/users/"+userID+"/avatar"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("avatar before upload = %d, want 404", resp.StatusCode)
	}

	if resp, body := c.putImage("/api/v1/me/avatar", "me.png", onePixelPNG); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	resp, content := c.fetch(http.MethodGet, "/api/v1/users/"+userID+"/avatar")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download = %d", resp.StatusCode)
	}
	if content != onePixelPNG {
		t.Error("the bytes that came back are not the ones that went in")
	}
	// An uploaded file must never be sniffed into something executable.
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/me/avatar", nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete = %d, want 204", resp.StatusCode)
	}
	if resp, _ := c.fetch(http.MethodGet, "/api/v1/users/"+userID+"/avatar"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("avatar after delete = %d, want 404", resp.StatusCode)
	}
}

// TestAvatarTimestampTracksThePicture covers what the client reads to decide
// whether to request an avatar at all, and whether a cached one is still the
// current one. Getting it wrong showed a placeholder beside a member who had
// a picture, or a replaced picture that never appeared.
func TestAvatarTimestampTracksThePicture(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if got := me["user"].(map[string]any)["avatar_updated_at"]; got != nil {
		t.Errorf("avatar_updated_at = %v with no picture, want null", got)
	}

	if resp, body := c.putImage("/api/v1/me/avatar", "me.png", onePixelPNG); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	_, me = c.do(http.MethodGet, "/api/v1/me", nil)
	first, _ := me["user"].(map[string]any)["avatar_updated_at"].(string)
	if first == "" {
		t.Fatal("avatar_updated_at is still null after an upload")
	}

	// The member list is the other place a picture is shown, and it carries
	// its own copy of the account. It has to say the same thing.
	_, members := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/members", nil)
	if len(members) != 1 {
		t.Fatalf("members = %v, want one", members)
	}
	if got := members[0]["user"].(map[string]any)["avatar_updated_at"]; got != first {
		t.Errorf("member list says %v, /me says %v", got, first)
	}

	// A replacement has to change the value, or a client keeps showing the
	// old picture from its cache.
	if resp, _ := c.putImage("/api/v1/me/avatar", "me.png", onePixelPNG+"\x00"); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("replace = %d", resp.StatusCode)
	}
	_, me = c.do(http.MethodGet, "/api/v1/me", nil)
	if second := me["user"].(map[string]any)["avatar_updated_at"]; second == first {
		t.Errorf("avatar_updated_at = %v after a replacement, want a new value", second)
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/me/avatar", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	_, me = c.do(http.MethodGet, "/api/v1/me", nil)
	if got := me["user"].(map[string]any)["avatar_updated_at"]; got != nil {
		t.Errorf("avatar_updated_at = %v after removal, want null", got)
	}
}

func TestAvatarRefusesAnUnsupportedType(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if resp, _ := c.putImage("/api/v1/me/avatar", "notes.txt", "hello"); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("text upload = %d, want 415", resp.StatusCode)
	}
}

func TestUpdateHousehold(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPatch, "/api/v1/households/"+hh, map[string]any{
		"name": "The Cabin Collective", "timezone": "America/Denver", "unit_system": "imperial",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update = %d %v", resp.StatusCode, body)
	}
	if body["name"] != "The Cabin Collective" || body["timezone"] != "America/Denver" {
		t.Errorf("update returned %v", body)
	}

	for name, patch := range map[string]map[string]any{
		"blank name":      {"name": "  ", "timezone": "UTC", "unit_system": "metric"},
		"unknown zone":    {"name": "X", "timezone": "Mars/Olympus", "unit_system": "metric"},
		"bad unit system": {"name": "X", "timezone": "UTC", "unit_system": "furlongs"},
	} {
		t.Run(name, func(t *testing.T) {
			if resp, _ := c.do(http.MethodPatch, "/api/v1/households/"+hh, patch); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func TestHouseholdEditIsNotOpenToStrangers(t *testing.T) {
	owner := newTestServer(t)
	owner.register()
	hh := owner.createHousehold()

	stranger := newTestServer(t)
	stranger.register()

	if resp, _ := stranger.do(http.MethodPatch, "/api/v1/households/"+hh, map[string]any{
		"name": "Mine now", "timezone": "UTC", "unit_system": "metric",
	}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger editing a household = %d, want 404", resp.StatusCode)
	}
}

// TestLastOwnerCannotBeDemoted is the counterpart to the removal guard: either
// one, done to the only owner, leaves a household nobody can administer.
func TestLastOwnerCannotBeDemoted(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/members/"+userID,
		map[string]any{"role": "member"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("demoting the last owner = %d %v, want 409", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "last_owner" {
		t.Errorf("code = %v, want last_owner", code)
	}

	// Setting the role it already has is a no-op rather than a refusal.
	if resp, _ := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/members/"+userID,
		map[string]any{"role": "owner"}); resp.StatusCode != http.StatusOK {
		t.Errorf("re-setting the same role = %d, want 200", resp.StatusCode)
	}

	if resp, _ := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/members/"+userID,
		map[string]any{"role": "wizard"}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown role = %d, want 400", resp.StatusCode)
	}
}

// TestInstanceSettingsAreEditableAndSecretsStayServerSide covers the reason
// SMTP and SSO moved out of the environment: they were the only integrations
// an administrator could not configure from the app.
func TestInstanceSettingsAreEditableAndSecretsStayServerSide(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if me["user"].(map[string]any)["is_admin"] != true {
		t.Skip("this account is not the instance admin")
	}

	// Nothing configured to begin with, so every mail flow refuses.
	_, overview := c.do(http.MethodGet, "/api/v1/admin", nil)
	if overview["mail"].(map[string]any)["configured"] != false {
		t.Fatalf("mail was already configured")
	}

	resp, saved := c.do(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host": "smtp.example.com", "port": 587, "username": "upkeepd",
		"password": "hunter2", "from": "upkeepd@example.com", "tls": "starttls",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save smtp = %d %v", resp.StatusCode, saved)
	}

	mail := saved["mail"].(map[string]any)
	if mail["configured"] != true {
		t.Error("mail is not configured after saving")
	}
	// The password must never come back: a secret the screen has shown once is
	// a secret in a cache, a screenshot, and a support ticket.
	encoded, _ := json.Marshal(saved)
	if bytes.Contains(encoded, []byte("hunter2")) {
		t.Error("the SMTP password was returned to the client")
	}
	if mail["settings"].(map[string]any)["has_password"] != true {
		t.Error("has_password should report that one is stored")
	}

	// An empty password keeps the stored one rather than clearing it.
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host": "smtp.example.com", "port": 587, "from": "chores@example.com", "tls": "starttls",
		"username": "upkeepd",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("editing the from address without the password was refused")
	}
	_, after := c.do(http.MethodGet, "/api/v1/admin", nil)
	if after["mail"].(map[string]any)["settings"].(map[string]any)["has_password"] != true {
		t.Error("the stored password was lost when the from address was edited")
	}

	// Now that a relay exists, the flows that need one stop refusing.
	if resp, _ := c.do(http.MethodGet, "/api/v1/auth/options", nil); resp.StatusCode != http.StatusOK {
		t.Fatal("auth options failed")
	}
	_, options := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if options["password_reset"] != true {
		t.Error("password reset is still offered as unavailable after configuring mail")
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/admin/settings/smtp", nil); resp.StatusCode != http.StatusNoContent {
		t.Error("could not remove the relay")
	}
}

func TestSSOSettingsDriveTheSignInScreen(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if me["user"].(map[string]any)["is_admin"] != true {
		t.Skip("this account is not the instance admin")
	}

	_, before := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if before["sso"].(map[string]any)["enabled"] != false {
		t.Fatal("sso was already enabled")
	}

	resp, saved := c.do(http.MethodPut, "/api/v1/admin/settings/sso", map[string]any{
		"issuer": "https://accounts.example.com", "client_id": "abc",
		"client_secret": "s3cr3t", "label": "Sign in with Example",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save sso = %d %v", resp.StatusCode, saved)
	}
	encoded, _ := json.Marshal(saved)
	if bytes.Contains(encoded, []byte("s3cr3t")) {
		t.Error("the client secret was returned to the client")
	}

	_, options := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	sso := options["sso"].(map[string]any)
	if sso["enabled"] != true || sso["label"] != "Sign in with Example" {
		t.Errorf("sign-in options = %v after configuring a provider", sso)
	}

	for name, body := range map[string]map[string]any{
		"no issuer":   {"client_id": "abc", "client_secret": "x"},
		"bad issuer":  {"issuer": "accounts.example.com", "client_id": "abc", "client_secret": "x"},
		"no clientID": {"issuer": "https://accounts.example.com", "client_secret": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/sso", body); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/admin/settings/sso", nil); resp.StatusCode != http.StatusNoContent {
		t.Error("could not remove the provider")
	}
	_, gone := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if gone["sso"].(map[string]any)["enabled"] != false {
		t.Error("sso is still offered after being removed")
	}
}

func TestAdminSettingsRefuseNonAdmins(t *testing.T) {
	first := newTestServer(t)
	first.register()

	c := newTestServer(t)
	c.register()
	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if me["user"].(map[string]any)["is_admin"] == true {
		t.Skip("this account is the instance bootstrap admin")
	}

	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host": "smtp.example.com", "from": "x@example.com",
	}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("saving SMTP as a plain user = %d, want 403", resp.StatusCode)
	}
}

// A stored password or client secret was given for one destination. Whoever
// can edit the settings must not be able to have it sent somewhere else by
// changing the destination and leaving the secret blank.
func TestStoredSecretsDoNotFollowSettingsToANewDestination(t *testing.T) {
	c := newTestServer(t)
	c.grantAdmin(c.register())
	t.Cleanup(func() {
		c.do(http.MethodDelete, "/api/v1/admin/settings/smtp", nil)
		c.do(http.MethodDelete, "/api/v1/admin/settings/sso", nil)
	})

	relay := func(change map[string]any) map[string]any {
		body := map[string]any{
			"host": "smtp.example.com", "port": 587, "from": "chores@example.com",
			"tls": "starttls", "username": "upkeepd",
		}
		for k, v := range change {
			body[k] = v
		}
		return body
	}
	hasPassword := func() any {
		_, overview := c.do(http.MethodGet, "/api/v1/admin", nil)
		return overview["mail"].(map[string]any)["settings"].(map[string]any)["has_password"]
	}

	if resp, body := c.do(http.MethodPut, "/api/v1/admin/settings/smtp",
		relay(map[string]any{"password": "hunter2"})); resp.StatusCode != http.StatusOK {
		t.Fatalf("save smtp = %d %v", resp.StatusCode, body)
	}
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp",
		relay(map[string]any{"from": "upkeepd@example.com"})); resp.StatusCode != http.StatusOK {
		t.Errorf("editing the from address without the password = %d, want 200", resp.StatusCode)
	}
	for name, change := range map[string]map[string]any{
		"host":       {"host": "smtp2.example.com"},
		"port":       {"port": 2525},
		"encryption": {"tls": "implicit"},
		"unverified": {"insecure_skip_verify": true},
	} {
		if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp", relay(change)); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("changing the %s without the password = %d, want 400", name, resp.StatusCode)
		}
	}
	if hasPassword() != true {
		t.Error("a refused change lost the stored password")
	}
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp",
		relay(map[string]any{"host": "smtp2.example.com", "password": "hunter3"})); resp.StatusCode != http.StatusOK {
		t.Errorf("changing the host with its password = %d, want 200", resp.StatusCode)
	}

	// A relay with no username is sent no password, so the stored one goes
	// rather than waiting for a username to be added on the new host.
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/smtp", map[string]any{
		"host": "relay.internal", "port": 25, "from": "chores@example.com", "tls": "none",
	}); resp.StatusCode != http.StatusOK {
		t.Errorf("switching to an unauthenticated relay = %d, want 200", resp.StatusCode)
	}
	if hasPassword() != false {
		t.Error("the password outlived the username it was for")
	}

	provider := map[string]any{
		"issuer": "https://accounts.example.com", "client_id": "abc", "client_secret": "s3cr3t",
	}
	if resp, body := c.do(http.MethodPut, "/api/v1/admin/settings/sso", provider); resp.StatusCode != http.StatusOK {
		t.Fatalf("save sso = %d %v", resp.StatusCode, body)
	}
	delete(provider, "client_secret")
	provider["label"] = "Example"
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/sso", provider); resp.StatusCode != http.StatusOK {
		t.Errorf("editing the label without the secret = %d, want 200", resp.StatusCode)
	}
	provider["issuer"] = "https://elsewhere.example.com"
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/sso", provider); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("changing the issuer without the secret = %d, want 400", resp.StatusCode)
	}
	provider["client_secret"] = "another"
	if resp, _ := c.do(http.MethodPut, "/api/v1/admin/settings/sso", provider); resp.StatusCode != http.StatusOK {
		t.Errorf("changing the issuer with its secret = %d, want 200", resp.StatusCode)
	}
}

// An admin-scoped token reaches the account routes. It must not reach the
// relay or the provider: either write repoints where credentials are sent.
func TestRelayAndProviderSettingsRefuseAnAPIToken(t *testing.T) {
	c := newTestServer(t)
	c.grantAdmin(c.register())

	_, body := c.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "ops", "scopes": []string{"admin"}})
	token := body["token"].(string)

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/admin", token); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin overview from an admin token = %d, want 200", resp.StatusCode)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/admin/settings/smtp"},
		{http.MethodDelete, "/api/v1/admin/settings/smtp"},
		{http.MethodPut, "/api/v1/admin/settings/sso"},
		{http.MethodDelete, "/api/v1/admin/settings/sso"},
	} {
		if resp, _ := c.bearer(route.method, route.path, token); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s from an admin token = %d, want 403", route.method, route.path, resp.StatusCode)
		}
	}
}

// requestEmailChange asks for a change the way the handler does when a relay
// is configured, and returns the link that would have been mailed.
func (c *client) requestEmailChange(userID, to string) string {
	c.t.Helper()
	user, err := c.srv.profiles.Update(context.Background(), c.userRow(userID), nil, new(to), true)
	if err != nil {
		c.t.Fatalf("UpdateEmail: %v", err)
	}
	if user.PendingEmail == nil || *user.PendingEmail != to {
		c.t.Fatalf("pending_email = %v, want %s", user.PendingEmail, to)
	}
	return c.seedEmailedToken("email_verify", userID, to)
}

func verifyEmail(c *client, link string) (*http.Response, map[string]any) {
	return c.do(http.MethodPost, "/api/v1/auth/email/verify", map[string]any{"token": link})
}

// With a relay, a new address is a request until its link is followed. The
// account keeps the address it has, so nothing matches on an unproved one.
func TestEmailChangeWaitsForItsLink(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	original := c.me()["email"].(string)
	next := "next-" + uuid.NewString() + "@example.com"

	link := c.requestEmailChange(userID, next)
	if me := c.me(); me["email"] != original || me["pending_email"] != next {
		t.Fatalf("after the request: email = %v, pending_email = %v", me["email"], me["pending_email"])
	}

	// The link alone confirms nothing: whoever reads the mailbox is not
	// thereby the owner of the account that named it.
	if resp, _ := verifyEmail(c.secondClient(), link); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("verify with no session = %d, want 401", resp.StatusCode)
	}
	stranger := c.secondClient()
	stranger.register()
	resp, body := verifyEmail(stranger, link)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("verify from another account = %d %v, want 403", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "wrong_account" {
		t.Errorf("code = %v, want wrong_account", code)
	}
	if me := c.me(); me["email"] != original {
		t.Fatalf("email = %v after a stranger followed the link, want %s", me["email"], original)
	}

	if resp, body := verifyEmail(c, link); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("verify from the account itself = %d %v, want 204", resp.StatusCode, body)
	}
	me := c.me()
	if me["email"] != next || me["pending_email"] != nil || me["email_verified"] != true {
		t.Errorf("after the link: email = %v, pending_email = %v, email_verified = %v",
			me["email"], me["pending_email"], me["email_verified"])
	}
}

// A pending address is a claim, not a holding. Somebody else may register
// with it, and then the claim is the one that loses.
func TestPendingAddressDoesNotBlockItsOwner(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	original := c.me()["email"].(string)
	contested := "contested-" + uuid.NewString() + "@example.com"

	link := c.requestEmailChange(userID, contested)

	owner := c.secondClient()
	if resp, body := owner.do(http.MethodPost, "/api/v1/auth/register", map[string]string{
		"email": contested, "display_name": "Owner", "password": "a-long-enough-password",
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("register with an address somebody has pending = %d %v, want 201", resp.StatusCode, body)
	}

	resp, body := verifyEmail(c, link)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("confirm an address that was taken meanwhile = %d %v, want 409", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "email_taken" {
		t.Errorf("code = %v, want email_taken", code)
	}
	if email := c.me()["email"]; email != original {
		t.Errorf("email = %v, want it left at %s", email, original)
	}
}

// A change cannot be requested to an address another account already holds,
// and naming the current address withdraws one that is waiting.
func TestPendingEmailChangeRules(t *testing.T) {
	c := newTestServer(t)
	userID := uuid.MustParse(c.register())
	original := c.me()["email"].(string)
	ctx := context.Background()

	other := c.secondClient()
	other.register()
	taken := other.me()["email"].(string)
	if _, err := c.srv.profiles.Update(ctx, c.userRow(userID.String()), nil, new(taken), true); !errors.Is(err, service.ErrEmailTaken) {
		t.Errorf("request an address in use = %v, want ErrEmailTaken", err)
	}

	c.requestEmailChange(userID.String(), "next-"+uuid.NewString()+"@example.com")
	user, err := c.srv.profiles.Update(ctx, c.userRow(userID.String()), nil, new(original), true)
	if err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if user.PendingEmail != nil || user.Email != original {
		t.Errorf("after withdrawing: email = %s, pending_email = %v", user.Email, user.PendingEmail)
	}
}

// A change asked for before the address became the configured administrator's
// must not be confirmed into it afterwards.
func TestPendingChangeToTheConfiguredAdminAddressIsRefused(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	original := c.me()["email"].(string)
	next := "admin-" + uuid.NewString() + "@upkeepd.local"

	link := c.requestEmailChange(userID, next)
	if _, err := c.srv.enrollment.WithConfiguredAdmin(next); err != nil {
		t.Fatalf("WithConfiguredAdmin: %v", err)
	}

	resp, body := verifyEmail(c, link)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("confirm the configured address = %d %v, want 409", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "email_reserved" {
		t.Errorf("code = %v, want email_reserved", code)
	}
	if email := c.me()["email"]; email != original {
		t.Errorf("email = %v, want it left at %s", email, original)
	}
}
