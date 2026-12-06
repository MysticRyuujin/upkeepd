package auth

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// SessionCookie is prefixed with __Host- so the browser enforces that it
	// was set over HTTPS, has no Domain attribute, and has Path=/. That makes
	// it unsettable by a sibling subdomain, which is the usual way a session
	// cookie gets planted or overwritten.
	SessionCookie = "__Host-upkeepd_session"

	// InsecureSessionCookie is used when the base URL is plain HTTP, since
	// browsers reject the __Host- prefix without Secure. Only a local or
	// development deployment should ever reach this.
	InsecureSessionCookie = "upkeepd_session"

	// SSOStateCookie ties an SSO sign-in to the browser that started it. The
	// state parameter alone does not: an attacker can start a sign-in, stop
	// before the callback, and hand the callback URL to somebody else, whose
	// browser would then be signed in to the attacker's account.
	SSOStateCookie         = "__Host-upkeepd_sso"
	InsecureSSOStateCookie = "upkeepd_sso"

	SessionLifetime = 30 * 24 * time.Hour
	// SessionIdleTimeout logs out a session that has gone quiet, so a
	// forgotten login on a shared machine does not last a month.
	SessionIdleTimeout = 14 * 24 * time.Hour
)

// CookieName returns the cookie name appropriate for the deployment scheme.
func CookieName(baseURL *url.URL) string {
	if baseURL != nil && baseURL.Scheme == "https" {
		return SessionCookie
	}
	return InsecureSessionCookie
}

// SetSessionCookie writes the session cookie for a successful login. now is
// the clock that set expires: measuring Max-Age against the wall clock instead
// gave a cookie the browser discards on arrival whenever the two disagree.
func SetSessionCookie(w http.ResponseWriter, baseURL *url.URL, secret string, now, expires time.Time) {
	secure := baseURL != nil && baseURL.Scheme == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(baseURL),
		Value:    secret,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(expires.Sub(now).Seconds()),
		Secure:   secure,
		HttpOnly: true,
		// Lax rather than Strict: a completion link tapped from a calendar
		// arrives as a cross-site top-level navigation, and Strict would drop
		// the cookie and force a fresh login every time. Lax still withholds
		// the cookie from cross-site POSTs, and every state change is a POST
		// with a CSRF token.
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the cookie on logout.
func ClearSessionCookie(w http.ResponseWriter, baseURL *url.URL) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName(baseURL),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Secure:   baseURL != nil && baseURL.Scheme == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// SessionSecret reads the session secret from a request.
func SessionSecret(r *http.Request, baseURL *url.URL) (string, bool) {
	c, err := r.Cookie(CookieName(baseURL))
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

func ssoCookieName(baseURL *url.URL) string {
	if baseURL != nil && baseURL.Scheme == "https" {
		return SSOStateCookie
	}
	return InsecureSSOStateCookie
}

// SetSSOStateCookie writes the cookie for a sign-in that is starting.
func SetSSOStateCookie(w http.ResponseWriter, baseURL *url.URL, secret string, lifetime time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     ssoCookieName(baseURL),
		Value:    secret,
		Path:     "/",
		MaxAge:   int(lifetime.Seconds()),
		Secure:   baseURL != nil && baseURL.Scheme == "https",
		HttpOnly: true,
		// Lax, because the provider returns the browser with a cross-site
		// top-level navigation, and Strict would withhold the cookie from it.
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSSOStateCookie expires the cookie once the callback has read it.
func ClearSSOStateCookie(w http.ResponseWriter, baseURL *url.URL) {
	http.SetCookie(w, &http.Cookie{
		Name:     ssoCookieName(baseURL),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Secure:   baseURL != nil && baseURL.Scheme == "https",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// SSOStateSecret reads the cookie a sign-in set when it started.
func SSOStateSecret(r *http.Request, baseURL *url.URL) (string, bool) {
	c, err := r.Cookie(ssoCookieName(baseURL))
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

// BearerToken reads an API token from the Authorization header.
func BearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != "" && !strings.ContainsAny(token, " \t\r\n,")
}

// SessionExpiry is when a session created now should lapse.
func SessionExpiry(now time.Time) time.Time { return now.Add(SessionLifetime) }

// SessionIdle reports whether a session has been unused long enough to end.
func SessionIdle(lastSeen, now time.Time) bool {
	return now.Sub(lastSeen) > SessionIdleTimeout
}
