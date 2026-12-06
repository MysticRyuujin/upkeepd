package service

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
)

// TestFailedDiscoveryIsRetriedAfterAWhile covers the bounded failure cache.
//
// Discovery is cached, and a failure used to be cached with no expiry, so one
// bad second while the provider was restarting disabled single sign-on until
// somebody re-saved the settings or restarted the process. Nobody would connect
// the two.
//
// No network: discover is an injectable field, and the clock is stopped, so
// this is about the caching rule rather than about HTTP.
func TestFailedDiscoveryIsRetriedAfterAWhile(t *testing.T) {
	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	cfg := config.OIDC{
		Issuer:       "https://issuer.example",
		ClientID:     "upkeepd",
		ClientSecret: "secret",
	}

	sso := NewSSO(func() config.OIDC { return cfg }, nil, nil, nil, nil, clock,
		"https://upkeepd.test/callback")

	var attempts int
	down := errors.New("provider is restarting")
	sso.discover = func(config.OIDC) (auth.OIDCProvider, *auth.KeySet, error) {
		attempts++
		if attempts == 1 {
			return auth.OIDCProvider{}, nil, down
		}
		return auth.OIDCProvider{Issuer: cfg.Issuer}, &auth.KeySet{}, nil
	}

	if _, _, _, err := sso.resolve(); !errors.Is(err, down) {
		t.Fatalf("first attempt = %v, want the discovery failure", err)
	}

	// Straight away, the failure is remembered rather than hammering a
	// provider that is already struggling.
	if _, _, _, err := sso.resolve(); !errors.Is(err, down) {
		t.Fatalf("second attempt = %v, want the cached failure", err)
	}
	if attempts != 1 {
		t.Errorf("discovery ran %d times while the failure was fresh, want 1", attempts)
	}

	// Just before the window is up, still cached.
	clock.Advance(discoveryRetryAfter - time.Second)
	if _, _, _, err := sso.resolve(); !errors.Is(err, down) {
		t.Fatalf("inside the retry window = %v, want the cached failure", err)
	}
	if attempts != 1 {
		t.Errorf("discovery ran %d times inside the retry window, want 1", attempts)
	}

	// Past it, discovery runs again and the provider is back.
	clock.Advance(2 * time.Second)
	if _, _, _, err := sso.resolve(); err != nil && errors.Is(err, down) {
		t.Fatalf("sign-on stayed broken after the retry window: %v", err)
	}
	if attempts != 2 {
		t.Errorf("discovery ran %d times after the retry window, want 2", attempts)
	}
}

// A successful discovery is cached without expiry, so the retry window applies
// to failures alone. Otherwise every instance would re-discover on a timer for
// no reason.
func TestSuccessfulDiscoveryStaysCached(t *testing.T) {
	clock := domain.MustFixedClock("2026-09-01T12:00:00Z")
	cfg := config.OIDC{Issuer: "https://issuer.example", ClientID: "upkeepd", ClientSecret: "s"}

	sso := NewSSO(func() config.OIDC { return cfg }, nil, nil, nil, nil, clock,
		"https://upkeepd.test/callback")

	var attempts int
	sso.discover = func(config.OIDC) (auth.OIDCProvider, *auth.KeySet, error) {
		attempts++
		return auth.OIDCProvider{Issuer: cfg.Issuer}, &auth.KeySet{}, nil
	}

	for range 3 {
		if _, _, _, err := sso.resolve(); err != nil {
			t.Fatalf("resolve: %v", err)
		}
		clock.Advance(10 * discoveryRetryAfter)
	}
	if attempts != 1 {
		t.Errorf("discovery ran %d times on a working provider, want 1", attempts)
	}
}

// The state parameter is in a URL the attacker can copy. The cookie value is
// not, so a callback that does not carry it finishes nothing.
func TestSSOCallbackIsBoundToTheStartingBrowser(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	cfg := config.OIDC{Issuer: "https://issuer.example", ClientID: "upkeepd", ClientSecret: "s"}

	sso := NewSSO(func() config.OIDC { return cfg }, nil, nil, nil, db, nil,
		"https://upkeepd.test/callback")
	sso.discover = func(config.OIDC) (auth.OIDCProvider, *auth.KeySet, error) {
		return auth.OIDCProvider{Issuer: cfg.Issuer, AuthURL: "https://issuer.example/auth"}, &auth.KeySet{}, nil
	}

	target, browserSecret, err := sso.Start(ctx, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if browserSecret == "" {
		t.Fatal("Start returned no secret for the browser")
	}
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	state := parsed.Query().Get("state")

	for _, presented := range []string{"", "another-browser", state} {
		_, err := sso.Complete(ctx, state, presented, "a-code", netip.Addr{}, "test")
		if !errors.Is(err, ErrSSOWrongBrowser) {
			t.Errorf("Complete with browser secret %q = %v, want ErrSSOWrongBrowser", presented, err)
		}
	}
}
