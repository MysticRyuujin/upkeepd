// Package google integrates Google Calendar and Google Tasks.
//
// Credentials belong to the instance, not to the project: an open source app
// cannot ship a client secret, because it would be extracted from the
// repository and revoked. Each deployment registers its own Google Cloud
// project, the same model Home Assistant uses, so credentials and refresh
// tokens never leave the user's own server.
package google

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	authEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"

	// ScopeCalendar is the read and write scope for events. Google classes it
	// as sensitive, which is why an unverified app is capped at 100 users.
	ScopeCalendar = "https://www.googleapis.com/auth/calendar"
	// ScopeTasks gives Google Tasks, which is a separate API with the
	// completion state Calendar lacks.
	ScopeTasks = "https://www.googleapis.com/auth/tasks"
	// ScopeUserinfoEmail names the account. It is asked for on every connect
	// so that identity never depends on a surface scope: a user who grants
	// Tasks alone still has to be told apart from the next Google account,
	// and the primary calendar id was the only other answer.
	ScopeUserinfoEmail = "https://www.googleapis.com/auth/userinfo.email"

	// stateLifetime bounds how long a started authorization may be finished.
	// Long enough to read a consent screen carefully, short enough that a
	// stale link in someone's history is useless.
	stateLifetime = 15 * time.Minute
)

var (
	ErrNotConfigured  = errors.New("google integration is not configured on this instance")
	ErrStateInvalid   = errors.New("this authorization link is not valid or has expired")
	ErrNoRefreshToken = errors.New("google returned no refresh token")
)

// PKCE is the proof key for one authorization.
//
// Google does not require PKCE for a web application with a client secret, but
// it costs nothing and closes the authorization-code interception window if
// the redirect is ever exposed, which on a self-hosted instance behind an
// unknown proxy is not a safe assumption to make.
type PKCE struct {
	Verifier  string
	Challenge string
}

// NewPKCE generates a verifier and its S256 challenge.
func NewPKCE() (PKCE, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return PKCE{}, fmt.Errorf("generate PKCE verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return PKCE{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

// AuthURLInput is what an authorization link needs.
type AuthURLInput struct {
	ClientID    string
	RedirectURI string
	State       string
	Challenge   string
	Scopes      []string
	// LoginHint pre-fills the account chooser on a reconnect.
	LoginHint string
}

// AuthURL builds the consent URL.
func AuthURL(in AuthURLInput) string {
	q := url.Values{}
	q.Set("client_id", in.ClientID)
	q.Set("redirect_uri", in.RedirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(in.Scopes, " "))
	q.Set("state", in.State)
	q.Set("code_challenge", in.Challenge)
	q.Set("code_challenge_method", "S256")

	// offline is what asks for a refresh token at all. Without it the
	// integration works until the first access token expires, then stops.
	q.Set("access_type", "offline")
	// consent forces the refresh token to be reissued. Google returns one only
	// on first consent, so a user who reconnects after revoking access would
	// otherwise get an account that cannot refresh.
	q.Set("prompt", "consent")
	// Reduces the chance of the consent screen being shown in a language or
	// account context the user did not expect.
	q.Set("include_granted_scopes", "true")

	if in.LoginHint != "" {
		q.Set("login_hint", in.LoginHint)
	}
	return authEndpoint + "?" + q.Encode()
}

// Token is an OAuth token response.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresIn    int       `json:"expires_in"`
	Scope        string    `json:"scope"`
	TokenType    string    `json:"token_type"`
	ExpiresAt    time.Time `json:"-"`
}

// Scopes splits the granted scope string.
func (t Token) Scopes() []string {
	if t.Scope == "" {
		return nil
	}
	return strings.Fields(t.Scope)
}

// HasScope reports whether a scope was actually granted.
//
// Worth checking rather than assuming: Google lets a user untick individual
// permissions on the consent screen, so an account can come back connected but
// unable to do what the integration needs.
func (t Token) HasScope(want string) bool {
	for _, s := range t.Scopes() {
		if s == want {
			return true
		}
	}
	return false
}

// StateLifetime is how long a started authorization stays valid.
func StateLifetime() time.Duration { return stateLifetime }

// RedirectPath is where Google sends the user back.
//
// It must match the redirect URI registered in the Google Cloud project
// exactly, character for character, which is the most common thing to get
// wrong when setting the integration up.
const RedirectPath = "/api/v1/oauth/google/callback"

// RedirectURI builds the full redirect for a base URL.
func RedirectURI(baseURL string) string {
	return strings.TrimSuffix(baseURL, "/") + RedirectPath
}

// SetupSteps is the wizard content, kept beside the code that implements the
// flow so the two cannot drift apart.
//
// The publishing step is the one people miss, and it fails in a way that looks like an
// Upkeepd bug: a project left in Testing expires refresh tokens after seven
// days, so every calendar integration silently breaks about a week after it
// was set up and working.
func SetupSteps(baseURL string) []string {
	return []string{
		"Create a project at console.cloud.google.com.",
		"Enable the Google Calendar API for that project.",
		"Enable the Google Tasks API for that project.",
		"Configure the OAuth consent screen as External.",
		"Set the publishing status to In Production. This step is not optional: " +
			"a project left in Testing expires refresh tokens after seven days, " +
			"so the integration will stop working about a week from now.",
		"Create an OAuth client of type Web application.",
		"Add this exact redirect URI: " + RedirectURI(baseURL),
		"Paste the client ID and client secret into Upkeepd.",
	}
}

// SetupNotes are the things that look like faults but are not.
func SetupNotes() []string {
	return []string{
		"You will see a screen saying Google has not verified this app. That is " +
			"expected: verification is for published products, and this is your " +
			"own private project.",
		"An unverified project is limited to 100 users, which is far more than a " +
			"household needs.",
		"Your client secret and the tokens Google issues stay on this server. " +
			"Upkeepd runs no service of its own for this.",
	}
}
