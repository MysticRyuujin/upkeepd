package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/jackc/pgx/v5"
)

func TestMalformedAuthorizationDoesNotUseCookie(t *testing.T) {
	c := newTestServer(t)
	c.register()
	for _, header := range []string{"Bearer ", "Basic ignored", "Bearer invalid extra"} {
		req, _ := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/me", nil)
		req.Header.Set("Authorization", header)
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%q with valid cookie = %d, want 401", header, resp.StatusCode)
		}
	}
}

func TestAPITokensCannotEnterSecondFactorFlow(t *testing.T) {
	c := newTestServer(t)
	c.register()
	_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "automation", "scopes": []string{"read", "write"}})
	for _, path := range []string{"/auth/2fa/options", "/auth/2fa/email", "/auth/2fa/passkey/begin"} {
		method := http.MethodPost
		if path == "/auth/2fa/options" {
			method = http.MethodGet
		}
		resp, _ := c.bearer(method, "/api/v1"+path, body["token"].(string))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", path, resp.StatusCode)
		}
	}
}

func TestAPITokenExpiryAndDisabledAccount(t *testing.T) {
	for _, condition := range []string{"expired", "disabled"} {
		t.Run(condition, func(t *testing.T) {
			c := newTestServer(t)
			userID := c.register()
			_, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "automation", "scopes": []string{"read", "write"}})
			err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
				var err error
				if condition == "expired" {
					_, err = tx.Exec(context.Background(), "UPDATE api_tokens SET expires_at = $2 WHERE id = $1",
						body["id"], c.clock.Now().Add(-time.Second))
				} else {
					_, err = tx.Exec(context.Background(), "UPDATE users SET disabled_at = now() WHERE id = $1", userID)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			resp, _ := c.bearer(http.MethodGet, "/api/v1/me", body["token"].(string))
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d", resp.StatusCode)
			}
		})
	}
}

func TestAPITokenCannotRevokeAnotherUsersToken(t *testing.T) {
	c := newTestServer(t)
	c.register()
	_, own := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "first", "scopes": []string{"read", "write", "admin"}})
	c.register()
	otherHousehold := c.createHousehold()
	_, other := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "second", "scopes": []string{"read", "write"}})
	resp, _ := c.bearer(http.MethodGet, "/api/v1/households/"+otherHousehold+"/tasks", own["token"].(string))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("token accessed another user's household: %d", resp.StatusCode)
	}
	resp, _ = c.bearer(http.MethodDelete, "/api/v1/tokens/"+other["id"].(string), own["token"].(string))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	resp, _ = c.bearer(http.MethodGet, "/api/v1/me", other["token"].(string))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other token stopped working: %d", resp.StatusCode)
	}
}

func TestAPITokenCompletionRecordsOwnerAndSource(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	hh := c.createHousehold()
	c.seedTask(hh, "Automation chore")
	_, agenda := c.do(http.MethodGet, "/api/v1/agenda", nil)
	entry := agenda["entries"].([]any)[0].(map[string]any)
	occID := entry["occurrence"].(map[string]any)["id"].(string)
	_, created := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "automation", "scopes": []string{"read", "write"}})
	resp, body := c.bearer(http.MethodPost, "/api/v1/households/"+hh+"/occurrences/"+occID+"/complete", created["token"].(string))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete = %d %v", resp.StatusCode, body)
	}
	if err := c.db.InHousehold(context.Background(), []string{hh}, func(tx pgx.Tx) error {
		var actor, source string
		if err := tx.QueryRow(context.Background(), "SELECT actor_user_id::text, source::text FROM completions WHERE occurrence_id = $1", occID).Scan(&actor, &source); err != nil {
			return err
		}
		if actor != userID || source != "api" {
			t.Errorf("completion actor/source = %s/%s", actor, source)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBearerHeaderDoesNotBypassPublicRouteCSRF(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.Header.Set("Authorization", "Bearer forged")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	s.requireCSRF(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated bearer bypassed CSRF")
	})).ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
}

// TestSensitiveRoutesNeedAnAdminScopedToken names every route a read or write
// token must not reach.
//
// The requirement used to be inferred inside the session middleware by matching
// eight substrings against the raw URL path, so a new sensitive route whose
// path contained none of them silently took a write token, and the list had
// already drifted. It is declared at the route now, and this is the list that
// says so: a route that loses its declaration fails here rather than quietly
// widening.
func TestSensitiveRoutesNeedAnAdminScopedToken(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	householdID := c.createHousehold()
	c.grantAdmin(userID)

	_, body := c.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "writer", "scopes": []string{"write"}})
	writer := body["token"].(string)

	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodPatch, "/api/v1/me"},

		{http.MethodGet, "/api/v1/auth/2fa"},
		{http.MethodPatch, "/api/v1/auth/2fa"},
		{http.MethodPost, "/api/v1/auth/2fa/begin"},
		{http.MethodPost, "/api/v1/auth/2fa/confirm"},
		{http.MethodPost, "/api/v1/auth/2fa/recovery-codes"},
		{http.MethodDelete, "/api/v1/auth/2fa"},
		{http.MethodPost, "/api/v1/auth/email/send-verification"},

		{http.MethodGet, "/api/v1/me/passkeys"},
		{http.MethodPost, "/api/v1/me/passkeys/begin"},
		{http.MethodPost, "/api/v1/me/passkeys/finish"},

		{http.MethodGet, "/api/v1/tokens"},
		{http.MethodPost, "/api/v1/tokens"},

		{http.MethodGet, "/api/v1/integrations/google"},
		{http.MethodPut, "/api/v1/integrations/google"},

		{http.MethodGet, "/api/v1/admin"},
		{http.MethodGet, "/api/v1/admin/accounts"},
		{http.MethodPost, "/api/v1/admin/mail/test"},
		{http.MethodPut, "/api/v1/admin/settings/smtp"},
		{http.MethodDelete, "/api/v1/admin/settings/smtp"},
		{http.MethodPut, "/api/v1/admin/settings/sso"},
		{http.MethodDelete, "/api/v1/admin/settings/sso"},

		{http.MethodGet, "/api/v1/households/" + householdID + "/members"},
		{http.MethodGet, "/api/v1/households/" + householdID + "/invites"},
		{http.MethodPost, "/api/v1/households/" + householdID + "/invites"},
	} {
		resp, out := c.bearer(route.method, route.path, writer)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with a write token = %d, want 403",
				route.method, route.path, resp.StatusCode)
			continue
		}
		if code := out["error"].(map[string]any)["code"]; code != "insufficient_scope" {
			t.Errorf("%s %s refused with %v, want insufficient_scope",
				route.method, route.path, code)
		}
	}
}

// The ordinary routes must still work from a write token, or the declaration
// above would be a lockout rather than a boundary.
func TestOrdinaryRoutesStillTakeAWriteToken(t *testing.T) {
	c := newTestServer(t)
	c.register()
	householdID := c.createHousehold()

	_, body := c.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "writer", "scopes": []string{"write"}})
	writer := body["token"].(string)

	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/me"},
		{http.MethodGet, "/api/v1/agenda"},
		{http.MethodGet, "/api/v1/households/" + householdID + "/tasks"},
		{http.MethodGet, "/api/v1/households/" + householdID + "/assets"},
		{http.MethodGet, "/api/v1/households/" + householdID + "/audit"},
	} {
		resp, out := c.bearer(route.method, route.path, writer)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s %s with a write token = %d %v, want 200",
				route.method, route.path, resp.StatusCode, out)
		}
	}
}
