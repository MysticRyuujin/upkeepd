package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// bearer sends a request authenticated with an API token rather than a cookie.
func (c *client) bearer(method, path, token string) (*http.Response, map[string]any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.server.URL+path, nil)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	// A bare client, so no session cookie can be sent by accident and make a
	// broken token look like it worked.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		json.Unmarshal(raw, &out)
	}
	return resp, out
}

func TestAPITokenAuthenticates(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "scripts", "scopes": []string{"read", "write"}})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create token = %d %v", resp.StatusCode, body)
	}
	token, _ := body["token"].(string)
	if !strings.HasPrefix(token, "upk_") {
		t.Errorf("token %q lacks the prefix secret scanners match", token)
	}

	// The token alone must authenticate, with no cookie at all.
	resp, me := c.bearer(http.MethodGet, "/api/v1/me", token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("me with a token = %d %v", resp.StatusCode, me)
	}
	if got := me["user"].(map[string]any)["id"]; got != userID {
		t.Errorf("token authenticated as %v, want %v", got, userID)
	}
}

func TestAPITokenSecretIsNeverReturnedAgain(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "once", "scopes": []string{"read", "write"}})
	secret := body["token"].(string)

	req, _ := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/tokens", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	// Only the hash is stored, so being able to read the secret back would
	// mean it was not.
	if strings.Contains(string(raw), strings.TrimPrefix(secret, "upk_")) {
		t.Error("the token listing returned the secret")
	}
	if !strings.Contains(string(raw), "prefix") {
		t.Error("the listing has no prefix to identify a token by")
	}
}

func TestRevokedAPITokenStopsWorking(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "temporary", "scopes": []string{"read", "write"}})
	token := body["token"].(string)
	id := body["id"].(string)

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusOK {
		t.Fatalf("token did not work before revocation: %d", resp.StatusCode)
	}

	resp, _ := c.do(http.MethodDelete, "/api/v1/tokens/"+id, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke = %d", resp.StatusCode)
	}

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked token = %d, want 401", resp.StatusCode)
	}
}

func TestForgedAPITokensAreRejected(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "real", "scopes": []string{"read", "write"}})
	genuine := body["token"].(string)

	// The prefix is stored in clear so a token can be listed and revoked. It
	// must not be enough to authenticate with.
	prefix := genuine[:len("upk_")+12]

	for name, token := range map[string]string{
		"the clear prefix alone": prefix,
		"a wrong secret":         prefix + strings.Repeat("A", 31),
		"not a token":            "upk_totally-made-up-value-here-padding-padding",
		"empty":                  "",
		"no prefix":              strings.TrimPrefix(genuine, "upk_"),
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}
		})
	}
}

// TestAPITokenSkipsCSRF covers the reason bearer auth is exempt: a browser
// never attaches one automatically, so a cross-site page cannot cause it to be
// sent, and demanding an Origin header would break every command-line client.
func TestAPITokenSkipsCSRF(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "cli", "scopes": []string{"read", "write"}})
	token := body["token"].(string)

	req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/api/v1/households",
		strings.NewReader(`{"name":"From a script","timezone":"UTC"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	// No Sec-Fetch-Site and no Origin, exactly as curl would send it.

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Errorf("token write = %d, want 201", resp.StatusCode)
	}
}

func TestAPITokenScopesAreEnforced(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "reader", "scopes": []string{"read"},
	})
	token := body["token"].(string)

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusOK {
		t.Fatalf("read with read scope = %d, want 200", resp.StatusCode)
	}
	if resp, body := c.bearer(http.MethodGet, "/api/v1/tokens", token); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("token list with read scope = %d %v, want 403", resp.StatusCode, body)
	}

	req, err := http.NewRequest(http.MethodPost, c.server.URL+"/api/v1/households",
		strings.NewReader(`{"name":"Not allowed","timezone":"UTC"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("write with read scope = %d, want 403", resp.StatusCode)
	}
}

func TestAPITokenRejectsUnknownScope(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "bad", "scopes": []string{"superuser"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown scope = %d %v, want 400", resp.StatusCode, body)
	}
}

func TestTemplatesAreOffered(t *testing.T) {
	c := newTestServer(t)
	c.register()

	req, _ := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/templates", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("templates: %v", err)
	}
	defer resp.Body.Close()

	var templates []map[string]any
	json.NewDecoder(resp.Body).Decode(&templates)
	if len(templates) < 10 {
		t.Errorf("got %d templates, want a useful library", len(templates))
	}
	for _, tmpl := range templates {
		// Every template explains its interval, so somebody changing it knows
		// what they are trading away.
		if tmpl["why"] == "" || tmpl["why"] == nil {
			t.Errorf("template %v has no explanation", tmpl["slug"])
		}
	}
}

func TestApplyTemplateCreatesATask(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/templates/apply",
		map[string]any{"slug": "gutters"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("apply template = %d %v", resp.StatusCode, body)
	}
	if body["task_id"] == nil {
		t.Error("applying a template produced no task")
	}

	resp, _ = c.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list tasks = %d", resp.StatusCode)
	}
}

func TestApplyTemplateNeedingAnAssetIsRefused(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	for _, slug := range []string{
		"oil-change", "hvac-filter", "water-filter", "water-heater-flush",
		"dryer-vent", "fridge-coils", "dishwasher-clean",
		"washing-machine-clean", "mower-service", "heating-service",
	} {
		resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/templates/apply",
			map[string]any{"slug": slug})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("apply %s without an asset = %d, want 400", slug, resp.StatusCode)
		}
	}
}

// TestPrivilegedRoutesNeedAnAdminScopedToken covers the routes that change who
// can get in, rather than what is on the agenda. An ordinary write token must
// not be able to invite someone into a household or disable an account.
func TestPrivilegedRoutesNeedAnAdminScopedToken(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "writer", "scopes": []string{"read", "write"},
	})
	token := body["token"].(string)

	privileged := map[string]struct{ method, path string }{
		"invite list":       {http.MethodGet, "/api/v1/households/" + hh + "/invites"},
		"admin overview":    {http.MethodGet, "/api/v1/admin"},
		"admin accounts":    {http.MethodGet, "/api/v1/admin/accounts"},
		"send verification": {http.MethodPost, "/api/v1/auth/email/send-verification"},
	}

	for name, route := range privileged {
		t.Run(name, func(t *testing.T) {
			resp, body := c.bearer(route.method, route.path, token)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s with a write token = %d %v, want 403",
					route.method, route.path, resp.StatusCode, body)
			}
			if code := body["error"].(map[string]any)["code"]; code != "insufficient_scope" {
				t.Errorf("code = %v, want insufficient_scope", code)
			}
		})
	}

	// The ordinary surface still works with the same token.
	if resp, _ := c.bearer(http.MethodGet, "/api/v1/households/"+hh+"/tasks", token); resp.StatusCode != http.StatusOK {
		t.Errorf("task list with a read/write token = %d, want 200", resp.StatusCode)
	}
}

func TestAPITokenRequiresAScope(t *testing.T) {
	c := newTestServer(t)
	c.register()

	// Omitted and empty both used to be reachable, and an omitted list meant
	// full access. Neither is a deliberate grant, so neither is accepted.
	for name, body := range map[string]map[string]any{
		"omitted": {"name": "unscoped"},
		"empty":   {"name": "unscoped", "scopes": []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			resp, out := c.do(http.MethodPost, "/api/v1/tokens", body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("create with %s scopes = %d %v, want 400", name, resp.StatusCode, out)
			}
		})
	}
}

// TestStoredUnscopedTokenIsReadAndWrite covers the tokens that already existed
// when scopes became mandatory. They keep working, and they lose the admin
// reach that nobody ever chose for them.
func TestStoredUnscopedTokenIsReadAndWrite(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	c.grantAdmin(userID)

	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "legacy", "scopes": []string{"read", "write"},
	})
	token := body["token"].(string)

	// Put it back the way the old code stored one: no scopes at all.
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`UPDATE api_tokens SET scopes = '{}' WHERE id = $1`, body["id"])
		return err
	}); err != nil {
		t.Fatalf("clear the scopes: %v", err)
	}

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusOK {
		t.Errorf("read from an unscoped token = %d, want 200", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, c.server.URL+"/api/v1/households",
		strings.NewReader(`{"name":"Still allowed","timezone":"UTC"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("write from an unscoped token = %d, want 201", resp.StatusCode)
	}

	// The account holds instance admin, so a 403 here is about the token.
	if resp, _ := c.bearer(http.MethodGet, "/api/v1/admin/accounts", token); resp.StatusCode != http.StatusForbidden {
		t.Errorf("admin route from an unscoped token = %d, want 403", resp.StatusCode)
	}
}
