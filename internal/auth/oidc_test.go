package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// signer stands in for an identity provider.
type signer struct {
	key *rsa.PrivateKey
	kid string
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &signer{key: key, kid: "test-key"}
}

func (s *signer) jwksHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pub := s.key.Public().(*rsa.PublicKey)
		json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kid": s.kid, "kty": "RSA", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			}},
		})
	}
}

func (s *signer) token(t *testing.T, claims map[string]any, alg string) string {
	t.Helper()
	if alg == "" {
		alg = "RS256"
	}
	header := map[string]string{"alg": alg, "typ": "JWT", "kid": s.kid}

	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}

	signing := encode(header) + "." + encode(claims)
	if alg == "none" {
		return signing + "."
	}

	hashed := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, hashed[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func validClaims(issuer, clientID, nonce string) map[string]any {
	return map[string]any{
		"iss": issuer, "sub": "user-1", "aud": clientID, "nonce": nonce,
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
		"email": "alice@example.com", "email_verified": true,
		"name": "Alice",
	}
}

func setup(t *testing.T) (*signer, *KeySet, string) {
	t.Helper()
	s := newSigner(t)
	srv := httptest.NewServer(s.jwksHandler())
	t.Cleanup(srv.Close)
	return s, NewKeySet(srv.URL, srv.Client()), "https://sso.example.com"
}

func TestVerifyIDTokenAcceptsAGoodToken(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims(issuer, "upkeepd", "n1"), "")

	claims, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
	if claims.Subject != "user-1" || claims.Email != "alice@example.com" {
		t.Errorf("claims = %+v", claims)
	}
	if claims.DisplayName() != "Alice" {
		t.Errorf("display name = %q, want Alice", claims.DisplayName())
	}
}

// TestUnsignedTokenIsRejected covers the classic JWT forgery: alg "none" is a
// token with no signature that a naive verifier accepts as valid.
func TestUnsignedTokenIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims(issuer, "upkeepd", "n1"), "none")

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want the unsigned token rejected", err)
	}
}

func TestTamperedTokenIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims(issuer, "upkeepd", "n1"), "")

	// Swap the payload for one claiming a different subject, keeping the
	// original signature. This is what an attacker actually tries.
	parts := strings.Split(token, ".")
	forged, _ := json.Marshal(map[string]any{
		"iss": issuer, "sub": "somebody-else", "aud": "upkeepd", "nonce": "n1",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	parts[1] = base64.RawURLEncoding.EncodeToString(forged)

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: strings.Join(parts, "."), Issuer: issuer, ClientID: "upkeepd",
		Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want a tampered payload rejected", err)
	}
}

func TestTokenFromAnotherIssuerIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims("https://evil.example.com", "upkeepd", "n1"), "")

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want a foreign issuer rejected", err)
	}
}

// TestTokenForAnotherClientIsRejected matters on a shared identity provider:
// a token minted for a different application of the same SSO must not sign
// somebody in here.
func TestTokenForAnotherClientIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims(issuer, "some-other-app", "n1"), "")

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want a foreign audience rejected", err)
	}
}

func TestExpiredTokenIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	claims := validClaims(issuer, "upkeepd", "n1")
	claims["exp"] = time.Now().Add(-time.Minute).Unix()

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: s.token(t, claims, ""), Issuer: issuer, ClientID: "upkeepd",
		Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want an expired token rejected", err)
	}
}

// TestNonceMismatchIsRejected is what stops a token obtained elsewhere from
// being replayed into this browser's sign-in.
func TestNonceMismatchIsRejected(t *testing.T) {
	s, keys, issuer := setup(t)
	token := s.token(t, validClaims(issuer, "upkeepd", "somebody-elses-nonce"), "")

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want a nonce mismatch rejected", err)
	}
}

func TestTokenSignedByAnotherKeyIsRejected(t *testing.T) {
	_, keys, issuer := setup(t)
	// A different provider entirely, using the same key id.
	other := newSigner(t)
	token := other.token(t, validClaims(issuer, "upkeepd", "n1"), "")

	_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
		Token: token, Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
	})
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("err = %v, want a foreign signature rejected", err)
	}
}

func TestAudienceAcceptsBothShapes(t *testing.T) {
	// Some providers send a string and some an array. Handling only one makes
	// half of them fail with a confusing error.
	stringAud := Claims{Audience: "upkeepd"}
	arrayAud := Claims{Audience: []any{"other", "upkeepd"}}
	missing := Claims{Audience: []any{"other"}}

	if !stringAud.HasAudience("upkeepd") {
		t.Error("a string audience was not matched")
	}
	if !arrayAud.HasAudience("upkeepd") {
		t.Error("an array audience was not matched")
	}
	if missing.HasAudience("upkeepd") {
		t.Error("an audience that does not include this client was matched")
	}
}

func TestEmailVerifiedAcceptsBothShapes(t *testing.T) {
	// Linking an account on an unverified address would let anyone who can set
	// their own email at the provider take over a local account.
	for name, tc := range map[string]struct {
		value any
		want  bool
	}{
		"boolean true":  {true, true},
		"boolean false": {false, false},
		"string true":   {"true", true},
		"string false":  {"false", false},
		"absent":        {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := (Claims{EmailVerified: tc.value}).EmailIsVerified(); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiscoveryRejectsAnIssuerMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			// Claims to be somebody else.
			"issuer":                 "https://evil.example.com",
			"authorization_endpoint": "https://evil.example.com/auth",
			"token_endpoint":         "https://evil.example.com/token",
			"jwks_uri":               "https://evil.example.com/jwks",
		})
	}))
	defer srv.Close()

	_, err := DiscoverOIDC(context.Background(), srv.URL, srv.Client())
	if !errors.Is(err, ErrOIDCDiscovery) {
		t.Errorf("err = %v, want an issuer mismatch rejected", err)
	}
}

func TestDiscoveryRequiresTheCoreEndpoints(t *testing.T) {
	var issuer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": issuer})
	}))
	defer srv.Close()
	issuer = srv.URL

	if _, err := DiscoverOIDC(context.Background(), srv.URL, srv.Client()); !errors.Is(err, ErrOIDCDiscovery) {
		t.Errorf("err = %v, want an incomplete document rejected", err)
	}
}

func TestDiscoverySucceeds(t *testing.T) {
	var issuer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 issuer,
			"authorization_endpoint": issuer + "/auth",
			"token_endpoint":         issuer + "/token",
			"jwks_uri":               issuer + "/jwks",
		})
	}))
	defer srv.Close()
	issuer = srv.URL

	p, err := DiscoverOIDC(context.Background(), srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("DiscoverOIDC: %v", err)
	}
	if p.AuthURL != issuer+"/auth" || p.JWKSURL != issuer+"/jwks" {
		t.Errorf("provider = %+v", p)
	}
}

func TestOIDCAuthURLCarriesPKCEAndNonce(t *testing.T) {
	p := OIDCProvider{AuthURL: "https://sso.example.com/auth"}
	raw := OIDCAuthURL(p, "upkeepd", "https://upkeep.test/cb", "st", "nonce-1", "chal", nil)

	for _, want := range []string{
		"client_id=upkeepd", "state=st", "nonce=nonce-1",
		"code_challenge=chal", "code_challenge_method=S256",
		"scope=openid+profile+email",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("auth URL is missing %q: %s", want, raw)
		}
	}
}

func TestOIDCAuthURLHandlesAnExistingQueryString(t *testing.T) {
	// Keycloak and others publish an authorization endpoint that already
	// carries parameters, so blindly appending "?" would produce a broken URL.
	p := OIDCProvider{AuthURL: "https://sso.example.com/auth?realm=home"}
	raw := OIDCAuthURL(p, "upkeepd", "https://upkeep.test/cb", "st", "n", "c", nil)

	if strings.Count(raw, "?") != 1 {
		t.Errorf("auth URL has a malformed query: %s", raw)
	}
	if !strings.Contains(raw, "realm=home") {
		t.Errorf("the provider's own parameters were dropped: %s", raw)
	}
}

func TestKeySetRefreshIsRateLimited(t *testing.T) {
	var fetches int
	s := newSigner(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		s.jwksHandler()(w, r)
	}))
	defer srv.Close()

	keys := NewKeySet(srv.URL, srv.Client())
	ctx := context.Background()

	// The first lookup fetches. Subsequent lookups for an unknown key id must
	// not, or a forged token becomes a way to hammer the identity provider.
	for range 5 {
		keys.keyFor(ctx, "unknown-key")
	}
	if fetches > 1 {
		t.Errorf("%d JWKS fetches for repeated unknown key ids, want at most 1", fetches)
	}
}

func TestMalformedTokensAreRejected(t *testing.T) {
	_, keys, issuer := setup(t)
	for name, token := range map[string]string{
		"empty":         "",
		"one part":      "abc",
		"two parts":     "abc.def",
		"bad base64":    "!!!.???.###",
		"too many dots": "a.b.c.d",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
				Token: token, Issuer: issuer, ClientID: "upkeepd", Keys: keys,
			})
			if err == nil {
				t.Error("a malformed token was accepted")
			}
		})
	}
}

func TestDisplayNameFallsBack(t *testing.T) {
	for name, tc := range map[string]struct {
		claims Claims
		want   string
	}{
		"name wins":        {Claims{Name: "Alice", Username: "al", Email: "a@b.c"}, "Alice"},
		"username next":    {Claims{Username: "al", Email: "a@b.c"}, "al"},
		"email local part": {Claims{Email: "alice@example.com"}, "alice"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.claims.DisplayName(); got != tc.want {
				t.Errorf("DisplayName = %q, want %q", got, tc.want)
			}
		})
	}
}

// The signature is checked with SHA-256 whatever the header says, so a header
// naming another digest is refused rather than verified against the wrong one.
func TestOnlyRS256IsAccepted(t *testing.T) {
	s, keys, issuer := setup(t)

	for _, alg := range []string{"RS384", "RS512", "PS256", "HS256"} {
		_, err := VerifyIDToken(context.Background(), VerifyIDTokenInput{
			Token:  s.token(t, validClaims(issuer, "upkeepd", "n1"), alg),
			Issuer: issuer, ClientID: "upkeepd", Nonce: "n1", Keys: keys,
		})
		if !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("alg %s = %v, want ErrTokenInvalid", alg, err)
		}
	}
}

// A provider controls its own key document, so an exponent wider than the four
// bytes it is copied into is an error, not a panic.
func TestOversizedRSAExponentIsRefused(t *testing.T) {
	key := jwk{
		Kty: "RSA",
		N:   base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3}),
		E:   base64.RawURLEncoding.EncodeToString([]byte{1, 0, 0, 0, 1}),
	}
	if _, err := key.publicKey(); err == nil {
		t.Fatal("a five-byte exponent was accepted")
	}
}

func TestOIDCAuthURLAlwaysAsksForOpenID(t *testing.T) {
	p := OIDCProvider{AuthURL: "https://idp.test/authorize"}

	for _, tc := range []struct {
		configured []string
		want       string
	}{
		{[]string{"email", "profile"}, "openid email profile"},
		{[]string{"email", "openid"}, "email openid"},
	} {
		raw := OIDCAuthURL(p, "upkeepd", "https://upkeep.test/cb", "st", "n", "c", tc.configured)
		if want := "scope=" + strings.ReplaceAll(tc.want, " ", "+"); !strings.Contains(raw, want) {
			t.Errorf("scopes %v: URL %s does not carry %s", tc.configured, raw, want)
		}
	}
}
