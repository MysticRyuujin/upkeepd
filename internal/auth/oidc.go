package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// OIDC single sign-on, for the identity providers home lab users already run:
// Authelia, Authentik, Keycloak, and anything else that publishes a discovery
// document.
//
// The ID token is verified rather than trusted. It arrives through the user's
// own browser, so an unverified token is an assertion by whoever sent it, not
// by the provider.

var (
	ErrOIDCDiscovery   = errors.New("could not read the provider's configuration")
	ErrTokenInvalid    = errors.New("the identity token is not valid")
	ErrEmailUnverified = errors.New("the provider did not confirm the email address")
)

// OIDCProvider is a discovered identity provider.
type OIDCProvider struct {
	Issuer        string `json:"issuer"`
	AuthURL       string `json:"authorization_endpoint"`
	TokenURL      string `json:"token_endpoint"`
	JWKSURL       string `json:"jwks_uri"`
	UserInfoURL   string `json:"userinfo_endpoint"`
	EndSessionURL string `json:"end_session_endpoint"`
}

// DiscoverOIDC reads a provider's configuration document.
func DiscoverOIDC(ctx context.Context, issuer string, client *http.Client) (OIDCProvider, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	endpoint := strings.TrimSuffix(issuer, "/") + "/.well-known/openid-configuration"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return OIDCProvider{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return OIDCProvider{}, fmt.Errorf("%w: %w", ErrOIDCDiscovery, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return OIDCProvider{}, fmt.Errorf("%w: %s returned %s", ErrOIDCDiscovery, endpoint, resp.Status)
	}

	var out OIDCProvider
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return OIDCProvider{}, fmt.Errorf("%w: %w", ErrOIDCDiscovery, err)
	}

	// The issuer in the document must match the one configured, or a
	// misconfigured provider could impersonate another.
	if strings.TrimSuffix(out.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return OIDCProvider{}, fmt.Errorf(
			"%w: the document declares issuer %q but was fetched from %q",
			ErrOIDCDiscovery, out.Issuer, issuer)
	}
	if out.AuthURL == "" || out.TokenURL == "" || out.JWKSURL == "" {
		return OIDCProvider{}, fmt.Errorf("%w: the document is missing required endpoints", ErrOIDCDiscovery)
	}
	return out, nil
}

// Claims are the parts of an ID token Upkeepd uses.
type Claims struct {
	Issuer   string `json:"iss"`
	Subject  string `json:"sub"`
	Audience any    `json:"aud"`
	Expiry   int64  `json:"exp"`
	IssuedAt int64  `json:"iat"`
	Nonce    string `json:"nonce"`

	Email         string `json:"email"`
	EmailVerified any    `json:"email_verified"`
	Name          string `json:"name"`
	Username      string `json:"preferred_username"`
	// Picture is a URL to the account's avatar. Optional, and fetched once
	// rather than linked, so no viewer's address reaches the provider.
	Picture string `json:"picture"`
}

// HasAudience reports whether the token was issued for this client.
//
// The audience claim is a string in some providers and an array in others, so
// both shapes have to be handled or half the providers fail.
func (c Claims) HasAudience(clientID string) bool {
	switch v := c.Audience.(type) {
	case string:
		return v == clientID
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == clientID {
				return true
			}
		}
	}
	return false
}

// EmailIsVerified reports whether the provider vouched for the address.
//
// Some providers send a boolean and some a string, and the difference matters:
// linking an account on an unverified address would let anyone who can set
// their own email at the provider take over a local account.
func (c Claims) EmailIsVerified() bool {
	switch v := c.EmailVerified.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// DisplayName picks the best available name.
func (c Claims) DisplayName() string {
	switch {
	case c.Name != "":
		return c.Name
	case c.Username != "":
		return c.Username
	default:
		name, _, _ := strings.Cut(c.Email, "@")
		return name
	}
}

// jwks is a provider's key set.
type jwks struct {
	Keys []jwk `json:"keys"`
}

type jwk struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// KeySet caches a provider's signing keys.
//
// Cached because fetching on every login would make the identity provider a
// hard dependency of each request, and refreshed on an unknown key id because
// providers rotate without warning.
type KeySet struct {
	url    string
	client *http.Client

	mu      sync.RWMutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

// NewKeySet builds a cache for a JWKS endpoint.
func NewKeySet(jwksURL string, client *http.Client) *KeySet {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &KeySet{url: jwksURL, client: client, keys: map[string]crypto.PublicKey{}}
}

// keyFor returns a signing key, refreshing the set if the id is unknown.
func (k *KeySet) keyFor(ctx context.Context, kid string) (crypto.PublicKey, error) {
	k.mu.RLock()
	key, ok := k.keys[kid]
	age := time.Since(k.fetched)
	k.mu.RUnlock()

	if ok {
		return key, nil
	}
	// Rate-limit refreshes, so an unknown key id in a forged token cannot be
	// used to hammer the provider.
	if age < time.Minute {
		return nil, fmt.Errorf("%w: unknown signing key", ErrTokenInvalid)
	}
	if err := k.refresh(ctx); err != nil {
		return nil, err
	}

	k.mu.RLock()
	defer k.mu.RUnlock()
	if key, ok := k.keys[kid]; ok {
		return key, nil
	}
	return nil, fmt.Errorf("%w: unknown signing key", ErrTokenInvalid)
}

func (k *KeySet) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch signing keys: %w", err)
	}
	defer resp.Body.Close()

	var set jwks
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return fmt.Errorf("decode signing keys: %w", err)
	}

	parsed := map[string]crypto.PublicKey{}
	for _, key := range set.Keys {
		if key.Use != "" && key.Use != "sig" {
			continue
		}
		pub, err := key.publicKey()
		if err != nil {
			continue
		}
		parsed[key.Kid] = pub
	}
	if len(parsed) == 0 {
		return errors.New("the provider published no usable signing keys")
	}

	k.mu.Lock()
	k.keys, k.fetched = parsed, time.Now()
	k.mu.Unlock()
	return nil
}

func (j jwk) publicKey() (crypto.PublicKey, error) {
	switch j.Kty {
	case "RSA":
		n, err := base64.RawURLEncoding.DecodeString(j.N)
		if err != nil {
			return nil, err
		}
		e, err := base64.RawURLEncoding.DecodeString(j.E)
		if err != nil {
			return nil, err
		}
		// The exponent is big-endian and usually three bytes, so pad it into
		// a uint32 rather than assuming a length.
		if len(e) > 4 {
			return nil, errors.New("RSA exponent is too large")
		}
		padded := make([]byte, 4)
		copy(padded[4-len(e):], e)
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(n),
			E: int(binary.BigEndian.Uint32(padded)),
		}, nil
	case "EC":
		// Every provider in the target set signs with RSA. Adding EC is
		// straightforward if one turns up that does not.
		return nil, errors.New("EC signing keys are not supported")
	default:
		return nil, fmt.Errorf("unsupported key type %q", j.Kty)
	}
}

// VerifyIDTokenInput is what an ID token is checked against.
type VerifyIDTokenInput struct {
	Token    string
	Issuer   string
	ClientID string
	// Nonce ties the token to the authorization this browser started, which is
	// what stops one obtained elsewhere being replayed here.
	Nonce string
	Now   time.Time
	Keys  *KeySet
}

// VerifyIDToken checks an ID token and returns its claims.
//
// Every check here matters. The token arrives through the user's own browser,
// so without verification it is an assertion by whoever sent it rather than by
// the provider.
func VerifyIDToken(ctx context.Context, in VerifyIDTokenInput) (Claims, error) {
	parts := strings.Split(in.Token, ".")
	if len(parts) != 3 {
		return Claims{}, fmt.Errorf("%w: malformed token", ErrTokenInvalid)
	}

	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: malformed header", ErrTokenInvalid)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return Claims{}, fmt.Errorf("%w: malformed header", ErrTokenInvalid)
	}

	// "none" is the classic JWT forgery: a token with no signature that a
	// naive verifier accepts. Only RS256 is allowed, because SHA-256 is the
	// one digest the signature is checked with below.
	if header.Alg != "RS256" {
		return Claims{}, fmt.Errorf("%w: unsupported signing algorithm %q", ErrTokenInvalid, header.Alg)
	}

	key, err := in.Keys.keyFor(ctx, header.Kid)
	if err != nil {
		return Claims{}, err
	}
	pub, ok := key.(*rsa.PublicKey)
	if !ok {
		return Claims{}, fmt.Errorf("%w: signing key is not RSA", ErrTokenInvalid)
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: malformed signature", ErrTokenInvalid)
	}
	signed := parts[0] + "." + parts[1]

	hashed := sha256.Sum256([]byte(signed))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hashed[:], signature); err != nil {
		return Claims{}, fmt.Errorf("%w: signature does not verify", ErrTokenInvalid)
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, fmt.Errorf("%w: malformed payload", ErrTokenInvalid)
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Claims{}, fmt.Errorf("%w: malformed payload", ErrTokenInvalid)
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	switch {
	case strings.TrimSuffix(claims.Issuer, "/") != strings.TrimSuffix(in.Issuer, "/"):
		return Claims{}, fmt.Errorf("%w: issued by %q, not %q", ErrTokenInvalid, claims.Issuer, in.Issuer)
	case !claims.HasAudience(in.ClientID):
		// A token issued for another client of the same provider must not be
		// accepted here.
		return Claims{}, fmt.Errorf("%w: not issued for this application", ErrTokenInvalid)
	case claims.Expiry == 0 || now.After(time.Unix(claims.Expiry, 0)):
		return Claims{}, fmt.Errorf("%w: expired", ErrTokenInvalid)
	case claims.IssuedAt > 0 && now.Add(5*time.Minute).Before(time.Unix(claims.IssuedAt, 0)):
		// Allow a little clock skew, but not a token from the future.
		return Claims{}, fmt.Errorf("%w: issued in the future", ErrTokenInvalid)
	case in.Nonce != "" && claims.Nonce != in.Nonce:
		return Claims{}, fmt.Errorf("%w: nonce does not match this sign-in", ErrTokenInvalid)
	case claims.Subject == "":
		return Claims{}, fmt.Errorf("%w: no subject", ErrTokenInvalid)
	}
	return claims, nil
}

// OIDCAuthURL builds a sign-in URL.
func OIDCAuthURL(p OIDCProvider, clientID, redirectURI, state, nonce, challenge string, scopes []string) string {
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	// Without openid the provider answers with plain OAuth and no ID token.
	if !slices.Contains(scopes, "openid") {
		scopes = append([]string{"openid"}, scopes...)
	}
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")

	sep := "?"
	if strings.Contains(p.AuthURL, "?") {
		sep = "&"
	}
	return p.AuthURL + sep + q.Encode()
}

// TokenResponse is the provider's answer at the token endpoint. Only the ID
// token matters here: Upkeepd authenticates a person and then issues its own
// session, so it has no use for the access or refresh tokens.
type TokenResponse struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	Error       string `json:"error"`
	ErrorDesc   string `json:"error_description"`
}

// ExchangeCode trades an authorization code for tokens.
//
// The PKCE verifier goes up with it. Without one, an authorization code
// intercepted on the redirect is enough to complete the sign-in; with one, the
// code is useless to anyone who did not start the flow.
func ExchangeCode(
	ctx context.Context, p OIDCProvider, clientID, clientSecret, code, redirectURI, verifier string,
	client *http.Client,
) (TokenResponse, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// Client secret in the Authorization header rather than the form: every
	// provider accepts basic auth, and not all of them accept client_secret_post.
	req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))

	resp, err := client.Do(req)
	if err != nil {
		return TokenResponse{}, fmt.Errorf("%w: token endpoint: %w", ErrTokenInvalid, err)
	}
	defer resp.Body.Close()

	var out TokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return TokenResponse{}, fmt.Errorf("%w: token endpoint returned %s", ErrTokenInvalid, resp.Status)
	}
	if out.Error != "" {
		return TokenResponse{}, fmt.Errorf("%w: %s: %s", ErrTokenInvalid, out.Error, out.ErrorDesc)
	}
	if resp.StatusCode != http.StatusOK || out.IDToken == "" {
		return TokenResponse{}, fmt.Errorf("%w: token endpoint returned %s with no id_token", ErrTokenInvalid, resp.Status)
	}
	return out, nil
}

// PKCEVerifier returns a code verifier and its S256 challenge.
func PKCEVerifier() (verifier, challenge string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("generate pkce verifier: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}
