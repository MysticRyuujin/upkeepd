package auth

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

var ErrCSRF = errors.New("request rejected by cross-site checks")

// CheckOrigin rejects cross-site state-changing requests.
//
// This is the double-submit-free approach: browsers attach Sec-Fetch-Site on
// every modern request, and Origin on every cross-origin one. Checking them is
// simpler and harder to get wrong than a token that has to be threaded through
// every form, and it composes with the SameSite=Lax cookie rather than
// duplicating it.
//
// Safe methods are exempt because they must not change state anyway. The
// completion link relies on that: a GET renders a confirmation page and a
// scanner following the link changes nothing.
func CheckOrigin(r *http.Request, baseURL *url.URL) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}

	// Fetch metadata is the strongest signal where the browser sends it.
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return nil
	case "same-site", "cross-site":
		return ErrCSRF
	}

	// Older browsers and non-browser clients: fall back to Origin. A request
	// with no Origin at all is not a browser form post, so it cannot be the
	// cross-site attack this guards against.
	origin := r.Header.Get("Origin")
	if origin == "" {
		return nil
	}
	got, err := url.Parse(origin)
	if err != nil || baseURL == nil {
		// No base URL means nothing to compare against, and a comparison that
		// cannot be made must not pass.
		return ErrCSRF
	}
	if !strings.EqualFold(got.Scheme, baseURL.Scheme) ||
		!strings.EqualFold(got.Host, baseURL.Host) ||
		got.User != nil || got.Path != "" || got.RawQuery != "" || got.Fragment != "" {
		return ErrCSRF
	}
	return nil
}

// RequireSameOrigin wraps a handler with CheckOrigin.
func RequireSameOrigin(baseURL *url.URL, onReject http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := CheckOrigin(r, baseURL); err != nil {
				onReject(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
