package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	// ErrSSONotConfigured is returned when no provider is set up.
	ErrSSONotConfigured = errors.New("single sign-on is not set up on this instance")
	// ErrSSOSignupClosed means the identity is valid but new accounts are not
	// created from it, which is the usual setting for a private instance.
	ErrSSOSignupClosed = errors.New("that identity has no account here, and sign-up through SSO is closed")
)

// challengeKind marks an SSO row in auth_challenges, which passkeys share.
const challengeKindSSO = "oidc"

// SSOChallengeLifetime bounds how long a sign-in may sit half-finished. Long
// enough for a password prompt and an MFA app, short enough that an abandoned
// redirect is not still usable an hour later.
const SSOChallengeLifetime = 15 * time.Minute

// ErrSSOWrongBrowser refuses a callback in a browser that did not start the
// sign-in.
var ErrSSOWrongBrowser = errors.New("that sign-in was started in a different browser")

// SSO drives OpenID Connect sign-in.
//
// One provider per instance. Google, Authelia, Authentik and Keycloak all
// publish a discovery document, so they all arrive through this same path:
// the only difference is the issuer URL in the configuration.
type SSO struct {
	// config is read per request rather than captured at startup, because an
	// administrator can now set the provider from the admin screen.
	config func() config.OIDC
	// access is read per request for the same reason config is: an
	// administrator can change who may join without a restart.
	access   func(context.Context) config.Access
	accounts *Accounts
	profiles *Profiles
	db       *store.Pool
	clock    domain.Clock
	client   *http.Client
	redirect string

	// Discovery is deferred to first use rather than done at startup, so an
	// identity provider that is slow to boot alongside Upkeepd does not stop
	// Upkeepd from serving. The cached result is keyed on the issuer, so
	// changing provider takes effect without a restart.
	mu        sync.Mutex
	discover  func(cfg config.OIDC) (auth.OIDCProvider, *auth.KeySet, error)
	cachedFor string
	provider  auth.OIDCProvider
	keys      *auth.KeySet
	discErr   error
	discErrAt time.Time
}

// discoveryRetryAfter is how long a failed discovery is remembered.
//
// Long enough that an outage does not turn every sign-in into an outbound
// request, short enough that a provider coming back does not need the settings
// re-saved or the process restarted. A failure cached with no expiry at all
// makes one bad second disable sign-on indefinitely.
const discoveryRetryAfter = 30 * time.Second

// NewSSO builds the sign-on service. A zero config produces one whose methods
// all return ErrSSONotConfigured.
func NewSSO(
	source func() config.OIDC,
	access func(context.Context) config.Access,
	accounts *Accounts,
	profiles *Profiles,
	db *store.Pool,
	clock domain.Clock,
	redirectURI string,
) *SSO {
	if clock == nil {
		clock = domain.SystemClock()
	}
	if source == nil {
		source = func() config.OIDC { return config.OIDC{} }
	}
	if access == nil {
		access = func(context.Context) config.Access { return config.DefaultAccess() }
	}
	s := &SSO{
		config:   source,
		access:   access,
		accounts: accounts,
		profiles: profiles,
		db:       db,
		clock:    clock,
		client:   &http.Client{Timeout: 15 * time.Second},
		redirect: redirectURI,
	}
	s.discover = func(cfg config.OIDC) (auth.OIDCProvider, *auth.KeySet, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		p, err := auth.DiscoverOIDC(ctx, cfg.Issuer, s.client)
		if err != nil {
			return auth.OIDCProvider{}, nil, err
		}
		return p, auth.NewKeySet(p.JWKSURL, s.client), nil
	}
	return s
}

// Configured reports whether sign-on is available.
func (s *SSO) Configured() bool { return s.config().Configured() }

// Label is what the sign-in button says.
func (s *SSO) Label() string { return s.config().Label }

// Invalidate drops the cached discovery, so a provider changed in the admin
// screen takes effect on the next sign-in rather than at the next restart.
func (s *SSO) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cachedFor = ""
	s.discErr = nil
	s.discErrAt = time.Time{}
}

// RedirectURI is the callback the provider must be told to allow, shown in
// the admin screen so it can be copied into the provider's console.
func (s *SSO) RedirectURI() string { return s.redirect }

func (s *SSO) resolve() (config.OIDC, auth.OIDCProvider, *auth.KeySet, error) {
	cfg := s.config()
	if !cfg.Configured() {
		return cfg, auth.OIDCProvider{}, nil, ErrSSONotConfigured
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Keyed on the issuer and client, so changing either re-discovers. A
	// failed discovery is cached too, so an outage does not turn every sign-in
	// attempt into an outbound request, but only briefly: the provider will
	// come back, and sign-on has to come back with it.
	key := cfg.Issuer + "\x00" + cfg.ClientID
	stale := s.discErr != nil && s.clock.Now().Sub(s.discErrAt) >= discoveryRetryAfter
	if s.cachedFor != key || stale {
		s.provider, s.keys, s.discErr = s.discover(cfg)
		s.cachedFor = key
		s.discErrAt = s.clock.Now()
	}
	if s.discErr != nil {
		return cfg, auth.OIDCProvider{}, nil, s.discErr
	}
	return cfg, s.provider, s.keys, nil
}

// ssoPayload is the state carried across the redirect.
type ssoPayload struct {
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	// Invite is an invitation token to accept once signed in, so an invited
	// person can join through SSO in one pass.
	Invite string `json:"invite,omitempty"`
}

// Start begins a sign-in. It returns the URL to send the browser to, and a
// secret for the caller to set as a cookie. Complete accepts the callback only
// with that secret, which only the browser that started here holds.
func (s *SSO) Start(ctx context.Context, inviteToken string) (target, browserSecret string, err error) {
	cfg, provider, _, err := s.resolve()
	if err != nil {
		return "", "", err
	}

	state, stateHash, err := auth.NewToken()
	if err != nil {
		return "", "", err
	}
	browserSecret, browserHash, err := auth.NewToken()
	if err != nil {
		return "", "", err
	}
	nonceRaw, _, err := auth.NewToken()
	if err != nil {
		return "", "", err
	}
	verifier, challenge, err := auth.PKCEVerifier()
	if err != nil {
		return "", "", err
	}

	payload, err := json.Marshal(ssoPayload{Nonce: nonceRaw, Verifier: verifier, Invite: inviteToken})
	if err != nil {
		return "", "", err
	}

	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).CreateAuthChallenge(ctx, dbgen.CreateAuthChallengeParams{
			ChallengeHash: stateHash,
			Kind:          challengeKindSSO,
			Payload:       payload,
			ExpiresAt:     pgtype.Timestamptz{Time: s.clock.Now().Add(SSOChallengeLifetime), Valid: true},
			BrowserHash:   browserHash,
		})
	}); err != nil {
		return "", "", err
	}

	return auth.OIDCAuthURL(provider, cfg.ClientID, s.redirect, state, nonceRaw, challenge, cfg.Scopes), browserSecret, nil
}

// CallbackResult is what a completed sign-in produced.
type CallbackResult struct {
	Login LoginResult
	// Created reports a brand new account, so the caller can tell an
	// invitation that failed to apply to somebody who now has nothing from
	// one that failed for somebody who was already here.
	Created bool

	// Invite is the invitation token that rode along, for the caller to
	// accept now that there is an authenticated user to accept it as.
	Invite string
}

// Complete finishes a sign-in: it consumes the state, exchanges the code,
// verifies the ID token, and opens a session. browserSecret is the cookie
// value Start returned.
func (s *SSO) Complete(
	ctx context.Context, state, browserSecret, code string, ip netip.Addr, userAgent string,
) (CallbackResult, error) {
	cfg, provider, keys, err := s.resolve()
	if err != nil {
		return CallbackResult{}, err
	}

	// Consuming deletes, so a replayed callback finds nothing. This is what
	// makes the state single-use as well as unguessable.
	var payload ssoPayload
	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		row, err := dbgen.New(tx).ConsumeAuthChallenge(ctx, dbgen.ConsumeAuthChallengeParams{
			ChallengeHash: auth.HashToken(state),
			Kind:          challengeKindSSO,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return badInput("that sign-in link has expired. Start again.")
		}
		if err != nil {
			return err
		}
		if !auth.EqualTokens(row.BrowserHash, auth.HashToken(browserSecret)) {
			return ErrSSOWrongBrowser
		}
		return json.Unmarshal(row.Payload, &payload)
	}); err != nil {
		return CallbackResult{}, err
	}

	tokens, err := auth.ExchangeCode(
		ctx, provider, cfg.ClientID, cfg.ClientSecret, code, s.redirect, payload.Verifier, s.client)
	if err != nil {
		return CallbackResult{}, err
	}

	claims, err := auth.VerifyIDToken(ctx, auth.VerifyIDTokenInput{
		Token:    tokens.IDToken,
		Issuer:   cfg.Issuer,
		ClientID: cfg.ClientID,
		Nonce:    payload.Nonce,
		Now:      s.clock.Now(),
		Keys:     keys,
	})
	if err != nil {
		return CallbackResult{}, err
	}

	// The invitation rides along as authorization to create the account. It
	// is accepted, and consumed, by the caller once a session exists.
	user, created, err := s.accounts.LinkOIDC(
		ctx, claims, cfg.AllowSignup, s.access(ctx), payload.Invite)
	if err != nil {
		return CallbackResult{}, err
	}

	// A picture the provider supplied is fetched once, on the first sign-in
	// that brings one. A failure is not worth surfacing: the sign-in worked,
	// and an avatar is decoration.
	if s.profiles != nil && claims.Picture != "" && user.AvatarPath == nil {
		_ = s.profiles.ImportAvatarFromURL(ctx, user.ID, claims.Picture)
	}

	login, err := s.accounts.StartSession(ctx, user, ip, userAgent)
	if err != nil {
		return CallbackResult{}, err
	}
	return CallbackResult{Login: login, Created: created, Invite: payload.Invite}, nil
}

// PruneChallenges clears abandoned sign-ins. Called from the maintenance job.
func (s *SSO) PruneChallenges(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		n, err = dbgen.New(tx).DeleteExpiredAuthChallenges(ctx)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("prune sso challenges: %w", err)
	}
	return n, nil
}
