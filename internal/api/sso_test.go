package api

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
)

// A root-mounted instance is the ordinary case, and it is the one that broke:
// BaseURL carries no path, JoinPath supplies the trailing slash itself, and the
// old URL()+"/" landed the browser on "//" after a successful sign-in.
func TestSSOLandingURLHasNoDoubleSlash(t *testing.T) {
	for _, tc := range []struct {
		base    string
		landing string
	}{
		{"https://upkeep.example.com", "https://upkeep.example.com/"},
		{"https://upkeep.example.com/", "https://upkeep.example.com/"},
		{"https://home.example.com/upkeep", "https://home.example.com/upkeep/"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			u, err := url.Parse(tc.base)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			u.Path = strings.TrimSuffix(u.Path, "/")
			cfg := &config.Config{BaseURL: u}

			if got := cfg.URL("/"); got != tc.landing {
				t.Errorf("landing URL = %q, want %q", got, tc.landing)
			}
			if strings.Contains(strings.TrimPrefix(cfg.URL("/"), "https://"), "//") {
				t.Errorf("landing URL %q contains a double slash", cfg.URL("/"))
			}
		})
	}
}

// ssoCallback requests the callback without following the redirect, and
// returns the code the sign-in screen would be given.
func ssoCallback(t *testing.T, c *client, query string, cookies ...*http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, c.server.URL+"/api/v1/auth/sso/callback?"+query, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	resp, err := (&http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}).Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("callback = %d, want a redirect", resp.StatusCode)
	}
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("Location: %v", err)
	}
	return resp, target.Query().Get("sso_error")
}

// The provider's error parameter is whatever the query string says, so the
// sign-in screen is given a fixed code and never the text.
func TestSSOCallbackNeverEchoesTheProviderError(t *testing.T) {
	c := newTestServer(t)

	for query, want := range map[string]string{
		"error=" + url.QueryEscape("Your account is locked. Call 555-0100."): "failed",
		"error=access_denied": "denied",
		"":                    "failed",
	} {
		if _, got := ssoCallback(t, c, query); got != want {
			t.Errorf("callback?%s: sso_error = %q, want %q", query, got, want)
		}
	}
}

// A callback URL can be handed to somebody else. Without the cookie the
// starting browser was given, it signs nobody in.
func TestSSOCallbackNeedsTheBrowserThatStarted(t *testing.T) {
	c := newTestServer(t)

	if _, got := ssoCallback(t, c, "state=some-state&code=some-code"); got != "wrong_browser" {
		t.Errorf("callback with no cookie: sso_error = %q, want wrong_browser", got)
	}

	// The cookie is spent by the callback whatever the outcome.
	resp, _ := ssoCallback(t, c, "state=some-state&code=some-code",
		&http.Cookie{Name: auth.InsecureSSOStateCookie, Value: "anything"})
	var cleared bool
	for _, cookie := range resp.Cookies() {
		if cookie.Name == auth.InsecureSSOStateCookie && cookie.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("the callback did not clear the SSO cookie")
	}
}
