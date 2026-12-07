package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// APIError is the single error shape every endpoint returns, so a client can
// branch on Code rather than parse prose.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Field names the offending input for a validation failure.
	Field string `json:"field,omitempty"`
}

type errorEnvelope struct {
	Error APIError `json:"error"`
}

// writeError maps a domain or service error to a status and a stable code.
//
// Anything unrecognized becomes a 500 with a generic message: an internal
// error string can carry a table name, a query, or a file path, and none of
// that belongs in a response.
func writeError(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	status, code := http.StatusInternalServerError, "internal_error"
	message := "Something went wrong."
	field := ""

	var transition *domain.TransitionError
	var pgErr *pgconn.PgError

	switch {
	case errors.Is(err, service.ErrNotFound):
		status, code, message = http.StatusNotFound, "not_found", "Not found."

	case errors.Is(err, service.ErrNotMember), errors.Is(err, service.ErrForbidden):
		// Deliberately the same as not_found from the client's point of view:
		// a distinct "forbidden" confirms that the id names something real.
		status, code, message = http.StatusNotFound, "not_found", "Not found."

	case errors.Is(err, service.ErrBadCredentials):
		status, code = http.StatusUnauthorized, "bad_credentials"
		message = "Email address or password is incorrect."

	case errors.Is(err, service.ErrSessionInvalid):
		status, code, message = http.StatusUnauthorized, "unauthenticated", "Please sign in."

	case errors.Is(err, service.ErrNeedsSecondFactor):
		status, code = http.StatusForbidden, "second_factor_required"
		message = "Enter your two-factor code."

	case errors.Is(err, service.ErrTokenScope):
		status, code = http.StatusForbidden, "insufficient_scope"
		message = "The API token does not allow this operation."

	case errors.Is(err, auth.ErrThrottled):
		status, code = http.StatusTooManyRequests, "throttled"
		message = "Too many attempts. Try again later."
		w.Header().Set("Retry-After", strconv.Itoa(int(auth.DefaultThrottle().RetryAfter().Seconds())))

	case errors.Is(err, service.ErrEmailFactorDisabled):
		status, code = http.StatusConflict, "email_factor_disabled"
		message = "This account does not accept a code by email. Turn it back on in settings."

	case errors.Is(err, service.ErrEmailCodeExhausted):
		status, code = http.StatusTooManyRequests, "email_code_exhausted"
		message = "That emailed code has had too many attempts. Send yourself a new one."

	case errors.Is(err, service.ErrCodeJustSent):
		status, code = http.StatusTooManyRequests, "code_just_sent"
		message = "A code was just sent. Check your inbox, then try again in a minute."
		w.Header().Set("Retry-After", "60")

	case errors.Is(err, service.ErrLinkJustSent):
		status, code = http.StatusTooManyRequests, "link_just_sent"
		message = "A link was just sent. Check your inbox, then try again in two minutes."
		w.Header().Set("Retry-After", "120")

	case errors.Is(err, service.ErrTOTPNotEnrolled):
		status, code = http.StatusConflict, "totp_not_enrolled"
		message = "Two-factor authentication is not set up on this account."

	case errors.Is(err, auth.ErrTOTPInvalid), errors.Is(err, auth.ErrTOTPReplay):
		status, code = http.StatusBadRequest, "invalid_code"
		message = "That code is not valid. Codes can only be used once."

	case errors.Is(err, service.ErrEmailTaken):
		status, code, field = http.StatusConflict, "email_taken", "email"
		message = "An account with this email already exists."

	case errors.Is(err, service.ErrEmailReserved):
		status, code, field = http.StatusConflict, "email_reserved", "email"
		message = "That email address is reserved for this instance's administrator."

	case errors.Is(err, service.ErrWeakPassword):
		status, code, field = http.StatusBadRequest, "weak_password", "password"
		message = err.Error()

	case errors.Is(err, service.ErrInvalidInput):
		// A request the user can correct: a bad server address, a rejected
		// credential, a destination the SSRF guard refuses.
		status, code = http.StatusBadRequest, "invalid_input"
		message = strings.TrimPrefix(err.Error(), service.ErrInvalidInput.Error()+": ")

	case errors.Is(err, service.ErrProviderNotConfigured):
		status, code = http.StatusBadRequest, "provider_not_configured"
		message = "This provider is not set up on this instance yet."

	case errors.Is(err, service.ErrAccountDisconnected):
		status, code = http.StatusConflict, "account_disconnected"
		message = "That calendar account needs reconnecting."

	case errors.Is(err, service.ErrInvalidZone):
		status, code, field = http.StatusBadRequest, "invalid_timezone", "timezone"
		message = err.Error()

	case errors.Is(err, service.ErrLastOwner):
		status, code = http.StatusConflict, "last_owner"
		message = "A household must keep at least one owner."

	case errors.Is(err, service.ErrSurfaceNotGranted):
		status, code = http.StatusConflict, "surface_not_granted"
		message = err.Error()

	case errors.Is(err, service.ErrNotAdmin):
		// Unlike a household role, this one is worth naming: an admin screen
		// that says "not found" reads as a bug rather than a permission.
		status, code = http.StatusForbidden, "not_admin"
		message = "This needs an instance administrator."

	case errors.Is(err, service.ErrGrantInsufficient):
		// Named for the same reason: the caller can see the household, so
		// "not found" would read as a bug. The message says what would work.
		status, code = http.StatusForbidden, "grant_insufficient"
		message = "Opening a household does not cover this. It needs a member of the household."

	case errors.Is(err, service.ErrLastAdmin):
		status, code = http.StatusConflict, "last_admin"
		message = "This instance must keep at least one administrator."

	case errors.Is(err, service.ErrConfiguredAdmin):
		status, code = http.StatusConflict, "configured_admin"
		message = "This administrator is set by UPKEEPD_ADMIN_EMAIL. Change that setting to retire it."

	case errors.Is(err, service.ErrSelfTarget):
		status, code = http.StatusConflict, "self_target"
		message = "You cannot do that to your own account."

	case errors.Is(err, service.ErrPasswordChangeRequired):
		status, code = http.StatusForbidden, "password_change_required"
		message = "Set a new password before continuing."

	case errors.Is(err, service.ErrRegistrationClosed):
		status, code = http.StatusForbidden, "registration_closed"
		message = "This instance is not open for registration."

	case errors.Is(err, service.ErrRegistrationNeedsInvite):
		status, code = http.StatusForbidden, "registration_needs_invite"
		message = "Registration here needs an invitation. Follow the link you were sent."

	case errors.Is(err, service.ErrInviteInvalid):
		status, code = http.StatusGone, "invite_invalid"
		message = "That link has expired or has already been used."

	case errors.Is(err, service.ErrWrongRecipient):
		status, code = http.StatusForbidden, "invite_wrong_recipient"
		message = "That invitation was sent to a different email address."

	case errors.Is(err, service.ErrWrongAccount):
		status, code = http.StatusForbidden, "wrong_account"
		message = "That link belongs to a different account. Sign in to that account, then open the link again."

	case errors.Is(err, service.ErrAlreadyMember):
		status, code = http.StatusConflict, "already_member"
		message = "That person is already in this household."

	case errors.Is(err, service.ErrMeterWentBackwards):
		// 409 rather than 400: the request is well formed, it just conflicts
		// with what is already recorded, and the caller can retry with
		// confirm_reset once they have looked.
		status, code, field = http.StatusConflict, "meter_went_backwards", "value"
		message = strings.TrimPrefix(err.Error(), service.ErrMeterWentBackwards.Error()+": ")

	case errors.Is(err, service.ErrEmailUnchanged):
		status, code, field = http.StatusBadRequest, "email_unchanged", "email"
		message = "That is already your email address."

	case errors.Is(err, service.ErrAvatarTooLarge):
		status, code, field = http.StatusRequestEntityTooLarge, "image_too_large", "image"
		message = err.Error()

	case errors.Is(err, service.ErrAvatarType):
		status, code, field = http.StatusUnsupportedMediaType, "unsupported_image_type", "image"
		message = err.Error()

	case errors.Is(err, service.ErrAssetCycle):
		status, code, field = http.StatusBadRequest, "asset_cycle", "parent_id"
		message = "An asset cannot be placed inside itself."

	case errors.Is(err, service.ErrAttachmentTooLarge):
		status, code, field = http.StatusRequestEntityTooLarge, "file_too_large", "file"
		message = err.Error()

	case errors.Is(err, service.ErrQuotaExceeded):
		status, code = http.StatusInsufficientStorage, "quota_exceeded"
		message = err.Error()

	case errors.Is(err, service.ErrUnsupportedType):
		status, code, field = http.StatusUnsupportedMediaType, "unsupported_file_type", "file"
		message = err.Error()

	case errors.Is(err, service.ErrPasskeysUnavailable):
		status, code = http.StatusNotFound, "passkeys_unavailable"
		message = "Passkeys need this instance to be served over https."

	case errors.Is(err, service.ErrPasskeyRejected):
		// One message for every way a ceremony can fail. Naming which check
		// failed would tell whoever is guessing what to change.
		status, code = http.StatusUnauthorized, "passkey_rejected"
		message = "That passkey was not accepted. Try again."

	case errors.Is(err, service.ErrPasskeyCloned):
		status, code = http.StatusConflict, "passkey_cloned"
		message = "That security key may have been copied. Remove it and register a new one."

	case errors.Is(err, service.ErrPasskeyLast):
		status, code = http.StatusConflict, "passkey_last"
		message = "That is the only way left to sign in. Set a password first."

	case errors.Is(err, service.ErrSSONotConfigured):
		status, code = http.StatusNotFound, "sso_not_configured"
		message = "Single sign-on is not set up on this instance."

	case errors.Is(err, service.ErrSSOSignupClosed):
		status, code = http.StatusForbidden, "sso_signup_closed"
		message = "That identity has no account here."

	case errors.Is(err, mail.ErrNotConfigured):
		status, code = http.StatusServiceUnavailable, "mail_not_configured"
		message = "This instance cannot send email yet. An administrator needs to configure SMTP."

	case errors.Is(err, domain.ErrInvalidSchedule):
		status, code, field = http.StatusBadRequest, "invalid_schedule", "schedule"
		message = err.Error()

	case errors.As(err, &transition):
		status, code = http.StatusConflict, "invalid_state"
		message = transition.Error()

	case errors.Is(err, auth.ErrCSRF):
		status, code = http.StatusForbidden, "cross_site_blocked"
		message = "Request blocked by cross-site protection."

	case errors.Is(err, errBadRequest):
		// Trimmed like ErrInvalidInput above: the sentinel is how the handler
		// says "the caller can fix this", not a phrase to show them.
		status, code = http.StatusBadRequest, "bad_request"
		message = strings.TrimPrefix(err.Error(), errBadRequest.Error()+": ")

	case errors.As(err, &pgErr):
		// Last, so a service that names the cause keeps its own message. The
		// messages are fixed: the driver's text carries constraint names.
		switch {
		case pgErr.Code == pgRestrictViolation,
			pgErr.Code == pgForeignKeyViolation && r.Method == http.MethodDelete:
			// A delete is refused for what still refers to the row, not for
			// something missing.
			status, code = http.StatusConflict, "in_use"
			message = "Something else still uses this, so it cannot be deleted."
		case pgErr.Code == pgForeignKeyViolation:
			status, code = http.StatusNotFound, "not_found"
			message = "Something this request refers to does not exist."
		case pgErr.Code == pgCheckViolation:
			status, code = http.StatusBadRequest, "invalid_input"
			message = "A value in this request is not allowed."
		case pgErr.Code == pgNumericOutOfRange:
			status, code = http.StatusBadRequest, "invalid_input"
			message = "A number in this request is out of range."
		}
	}

	if pgErr != nil && status < 500 {
		// A refused write can also be a server defect, and the response no
		// longer says which constraint it was.
		log.WarnContext(r.Context(), "database refused a write",
			"error", err,
			"path", RedactPath(r.URL.Path),
			"method", r.Method,
		)
	}

	if status >= 500 {
		// Only the unexpected is worth a log line at error level, and only the
		// server sees the detail.
		log.ErrorContext(r.Context(), "request failed",
			"error", err,
			"path", RedactPath(r.URL.Path),
			"method", r.Method,
		)
	}

	writeJSON(w, status, errorEnvelope{Error: APIError{Code: code, Message: message, Field: field}})
}

// writeJSONError writes one error with extra fields beside it.
//
// A refusal the client has to act on needs more than a code: a delete that
// would destroy meters has to say how many, and a type that cannot be removed
// has to say how many assets hold it. The details sit alongside the error
// rather than inside it, so the envelope shape stays the same.
func writeJSONError(
	w http.ResponseWriter, status int, code, field, message string, details map[string]any,
) {
	body := map[string]any{
		"error": APIError{Code: code, Message: message, Field: field},
	}
	for k, v := range details {
		body[k] = v
	}
	writeJSON(w, status, body)
}

// handleAPINotFound and handleAPIMethodNotAllowed replace the router's
// plain-text defaults, so a client that parses every API response as the
// error envelope can parse these too.
func handleAPINotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, errorEnvelope{Error: APIError{Code: "not_found", Message: "Not found."}})
}

func handleAPIMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	// The router's own handler sets Allow, and a custom one is not told the
	// methods, so they are found by asking the router again.
	routes := chi.RouteContext(r.Context()).Routes
	for _, method := range []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
	} {
		if routes.Match(chi.NewRouteContext(), method, r.URL.Path) {
			w.Header().Add("Allow", method)
		}
	}
	writeJSON(w, http.StatusMethodNotAllowed, errorEnvelope{
		Error: APIError{Code: "method_not_allowed", Message: "Method not allowed."},
	})
}

// SQLSTATE codes for a write the database refused because of its input.
const (
	pgForeignKeyViolation = "23503"
	pgRestrictViolation   = "23001"
	pgCheckViolation      = "23514"
	pgNumericOutOfRange   = "22003"
)

// errBadRequest marks a client input problem whose message is safe to show.
var errBadRequest = errors.New("bad request")
