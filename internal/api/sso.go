package api

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// handleSSOStart sends the browser to the identity provider.
//
// A redirect rather than a JSON body with a URL: the flow ends by redirecting
// back here anyway, and a plain link works without JavaScript.
func (s *Server) handleSSOStart(w http.ResponseWriter, r *http.Request) {
	if !s.sso.Configured() {
		writeError(w, r, s.log, service.ErrSSONotConfigured)
		return
	}

	// An invitation may ride along, so someone invited by email can accept it
	// and sign in with their identity provider in one pass.
	target, browserSecret, err := s.sso.Start(r.Context(), r.URL.Query().Get("invite"))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	auth.SetSSOStateCookie(w, s.cfg.BaseURL, browserSecret, service.SSOChallengeLifetime)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handleSSOCallback finishes the sign-in and lands the browser back in the app.
//
// Failures redirect with a code rather than rendering JSON: whatever went
// wrong, the person is sitting in a browser expecting to arrive somewhere.
func (s *Server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	browserSecret, started := auth.SSOStateSecret(r, s.cfg.BaseURL)
	auth.ClearSSOStateCookie(w, s.cfg.BaseURL)

	if providerErr := query.Get("error"); providerErr != "" {
		// Logged, never shown: the value is whatever the query string said.
		s.log.WarnContext(r.Context(), "sso provider returned an error", "error", providerErr)
		code := ssoErrorFailed
		if providerErr == "access_denied" {
			code = ssoErrorDenied
		}
		s.ssoFailure(w, r, code)
		return
	}
	state, code := query.Get("state"), query.Get("code")
	if state == "" || code == "" {
		s.ssoFailure(w, r, ssoErrorFailed)
		return
	}
	if !started {
		s.ssoFailure(w, r, ssoErrorWrongBrowser)
		return
	}

	result, err := s.sso.Complete(r.Context(), state, browserSecret, code, ClientIP(r.Context()), r.UserAgent())
	if err != nil {
		s.log.WarnContext(r.Context(), "sso sign-in failed", "error", err)
		s.ssoFailure(w, r, ssoErrorCode(err))
		return
	}

	auth.SetSessionCookie(w, s.cfg.BaseURL, result.Login.SessionSecret, s.clock.Now(), result.Login.ExpiresAt)

	// An invitation carried through the flow is accepted now that there is an
	// authenticated user to accept it as.
	//
	// It cannot be consumed inside the sign-in itself: the account has to
	// exist before there is anybody to add. So a failure here is possible, and
	// on a brand new account it matters, because the invitation is what
	// authorized that account and it now belongs to no household. Say so
	// rather than landing them in an empty instance with a line in the log.
	if result.Invite != "" {
		if _, err := s.enrollment.AcceptInvite(r.Context(), result.Invite, result.Login.User); err != nil {
			if result.Created {
				s.log.ErrorContext(r.Context(),
					"sso created an account whose invitation would not apply",
					"error", err, "user_id", result.Login.User.ID)
				s.ssoFailure(w, r, ssoErrorInvite)
				return
			}
			s.log.WarnContext(r.Context(), "sso invite acceptance failed", "error", err)
		}
	}

	http.Redirect(w, r, s.cfg.URL("/"), http.StatusSeeOther)
}

// The codes a failed sign-in comes back with. The interface owns the wording,
// so nothing from the query string or the provider is ever shown.
const (
	ssoErrorFailed       = "failed"
	ssoErrorDenied       = "denied"
	ssoErrorExpired      = "expired"
	ssoErrorWrongBrowser = "wrong_browser"
	ssoErrorNoAccount    = "no_account"
	ssoErrorUnverified   = "email_unverified"
	ssoErrorDisabled     = "disabled"
	ssoErrorInvite       = "invite_failed"
)

// ssoErrorCode names a failure without saying which part of the exchange went
// wrong to someone probing it.
func ssoErrorCode(err error) string {
	switch {
	case errors.Is(err, service.ErrSSOSignupClosed):
		return ssoErrorNoAccount
	case errors.Is(err, auth.ErrEmailUnverified):
		return ssoErrorUnverified
	case errors.Is(err, service.ErrBadCredentials):
		return ssoErrorDisabled
	case errors.Is(err, service.ErrSSOWrongBrowser):
		return ssoErrorWrongBrowser
	case errors.Is(err, service.ErrInvalidInput):
		return ssoErrorExpired
	default:
		return ssoErrorFailed
	}
}

func (s *Server) ssoFailure(w http.ResponseWriter, r *http.Request, code string) {
	// URL("/") rather than URL()+"/": with no sub-path, JoinPath already
	// returns a trailing slash, so appending one lands the browser on "//",
	// which routes to nothing and hides the message this exists to show.
	target := s.cfg.URL("/") + "?sso_error=" + url.QueryEscape(code)
	http.Redirect(w, r, target, http.StatusSeeOther)
}
