package google

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// tokenClient exchanges and refreshes OAuth tokens.
var tokenClient = &http.Client{Timeout: 30 * time.Second}

// TokenError is a failure from the token endpoint.
type TokenError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
	Status      int    `json:"-"`
}

func (e *TokenError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("google oauth: %s: %s", e.Code, e.Description)
	}
	return "google oauth: " + e.Code
}

// NeedsReconsent reports a credential the user must reauthorize.
//
// invalid_grant is the one that matters in practice. It means the refresh
// token is dead: revoked, expired because the Google project was left in
// Testing, or invalidated by a password change. Retrying cannot fix it, so the
// account is marked disconnected and the user is asked to reconnect.
func (e *TokenError) NeedsReconsent() bool {
	return e.Code == "invalid_grant" || e.Code == "unauthorized_client"
}

// ExchangeInput is an authorization code exchange.
type ExchangeInput struct {
	ClientID     string
	ClientSecret string
	Code         string
	RedirectURI  string
	Verifier     string
}

// Exchange turns an authorization code into tokens.
func (e Endpoints) Exchange(ctx context.Context, in ExchangeInput) (Token, error) {
	form := url.Values{
		"client_id":     {in.ClientID},
		"client_secret": {in.ClientSecret},
		"code":          {in.Code},
		"grant_type":    {"authorization_code"},
		"redirect_uri":  {in.RedirectURI},
		"code_verifier": {in.Verifier},
	}
	token, err := e.postToken(ctx, form)
	if err != nil {
		return Token{}, err
	}
	if token.RefreshToken == "" {
		// Without one the integration works until the access token expires and
		// then stops, which is worse than refusing to connect now. It usually
		// means the account was connected before and consent was not forced.
		return Token{}, ErrNoRefreshToken
	}
	return token, nil
}

// Refresh exchanges a refresh token for a new access token.
func (e Endpoints) Refresh(ctx context.Context, clientID, clientSecret, refreshToken string) (Token, error) {
	return e.postToken(ctx, url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	})
}

// Revoke tells Google to invalidate a token, so disconnecting in Upkeepd
// actually withdraws access rather than merely forgetting it locally.
func (e Endpoints) Revoke(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.RevokeURL,
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := tokenClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	// A token Google has already forgotten is the desired end state.
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("revoke token: %s", resp.Status)
	}
	return nil
}

func (e Endpoints) postToken(ctx context.Context, form url.Values) (Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.TokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := tokenClient.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, err
	}

	if resp.StatusCode >= 300 {
		tokenErr := &TokenError{Status: resp.StatusCode}
		if err := json.Unmarshal(raw, tokenErr); err != nil || tokenErr.Code == "" {
			tokenErr.Code = "http_" + resp.Status
		}
		return Token{}, tokenErr
	}

	var token Token
	if err := json.Unmarshal(raw, &token); err != nil {
		return Token{}, fmt.Errorf("decode token response: %w", err)
	}
	if token.AccessToken == "" {
		return Token{}, errors.New("google returned no access token")
	}
	// Shave a minute off, so a token is refreshed before it lapses rather than
	// after a request has already failed with it.
	token.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn)*time.Second - time.Minute)
	return token, nil
}
