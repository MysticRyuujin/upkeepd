package api

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func mustPrefixes(t *testing.T, cidrs ...string) []netip.Prefix {
	t.Helper()
	var out []netip.Prefix
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			t.Fatalf("ParsePrefix(%q): %v", c, err)
		}
		out = append(out, p)
	}
	return out
}

func resolveIP(t *testing.T, trusted []netip.Prefix, remote, forwarded string) string {
	t.Helper()
	var got netip.Addr
	h := RealIP(trusted)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = ClientIP(r.Context())
	}))

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = remote
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
	return got.String()
}

func TestRealIPIgnoresForwardedFromUntrustedPeer(t *testing.T) {
	// A direct client claiming to be someone else must not be believed.
	// Trusting this header unconditionally would let anyone forge their
	// address for rate limiting and the audit log.
	got := resolveIP(t, nil, "203.0.113.9:5000", "1.2.3.4")
	if got != "203.0.113.9" {
		t.Errorf("client IP = %s, want the real peer 203.0.113.9", got)
	}
}

func TestRealIPHonorsForwardedFromTrustedProxy(t *testing.T) {
	trusted := mustPrefixes(t, "10.0.0.0/8")
	got := resolveIP(t, trusted, "10.1.2.3:5000", "198.51.100.7")
	if got != "198.51.100.7" {
		t.Errorf("client IP = %s, want the forwarded 198.51.100.7", got)
	}
}

func TestRealIPTakesLastForwardedEntry(t *testing.T) {
	trusted := mustPrefixes(t, "10.0.0.0/8")
	// The client prepended a lie; our proxy appended the truth on the right.
	got := resolveIP(t, trusted, "10.1.2.3:5000", "1.2.3.4, 198.51.100.7")
	if got != "198.51.100.7" {
		t.Errorf("client IP = %s, want the rightmost entry 198.51.100.7", got)
	}
}

func TestRealIPWalksAChainOfTrustedProxies(t *testing.T) {
	trusted := mustPrefixes(t, "10.0.0.0/8")
	got := resolveIP(t, trusted, "10.1.2.3:5000", "198.51.100.7, 10.2.3.4")
	if got != "198.51.100.7" {
		t.Errorf("client IP = %s, want 198.51.100.7", got)
	}
}

func TestRealIPFallsBackOnGarbageHeader(t *testing.T) {
	trusted := mustPrefixes(t, "10.0.0.0/8")
	got := resolveIP(t, trusted, "10.1.2.3:5000", "not-an-address")
	if got != "10.1.2.3" {
		t.Errorf("client IP = %s, want fallback to the peer 10.1.2.3", got)
	}
}

func TestRedactPathHidesBearerTokens(t *testing.T) {
	for in, want := range map[string]string{
		"/d/abc123token":         "/d/<redacted>",
		"/feed/household/secret": "/feed/<redacted>",
		"/upkeep/d/abc123":       "/upkeep/d/<redacted>",
		"/api/v1/tasks":          "/api/v1/tasks",
		"/healthz":               "/healthz",
	} {
		if got := RedactPath(in); got != want {
			t.Errorf("RedactPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	for header, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; base-uri 'self'; connect-src 'self'; img-src 'self' data:; manifest-src 'self'; object-src 'none'; script-src 'self'; style-src 'self'; frame-ancestors 'none'; worker-src 'self'",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		// Keeps completion tokens out of the Referer of anything the
		// confirmation page loads.
		"Referrer-Policy": "no-referrer",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}
