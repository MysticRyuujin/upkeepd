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

// errorMapping gives the response for an error that wraps one of its
// sentinels.
type errorMapping struct {
	sentinels []error
	status    int
	code      string
	field     string
	message   string
	// text replaces message with one built from the error, for a sentinel
	// whose wrappers are written for the user to read.
	text func(error) string
	// retryAfter gives the Retry-After header, in seconds.
	retryAfter func() string
}

func ownText(err error) string { return err.Error() }

// withoutPrefix shows what a wrapper added after the sentinel: the sentinel is
// how the code says "the caller can fix this", not a phrase to show them.
func withoutPrefix(sentinel error) func(error) string {
	return func(err error) string {
		return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
	}
}

func seconds(n string) func() string {
	return func() string { return n }
}

// errorMappings is ordered: the first entry that matches wins, so an error
// that wraps two sentinels takes the earlier one.
var errorMappings = []errorMapping{
	{
		sentinels: []error{service.ErrNotFound},
		status:    http.StatusNotFound, code: "not_found",
		message: "Not found.",
	},
	{
		// Deliberately the same as not_found from the client's point of view:
		// a distinct "forbidden" confirms that the id names something real.
		sentinels: []error{service.ErrNotMember, service.ErrForbidden},
		status:    http.StatusNotFound, code: "not_found",
		message: "Not found.",
	},
	{
		sentinels: []error{service.ErrBadCredentials},
		status:    http.StatusUnauthorized, code: "bad_credentials",
		message: "Email address or password is incorrect.",
	},
	{
		sentinels: []error{service.ErrSessionInvalid},
		status:    http.StatusUnauthorized, code: "unauthenticated",
		message: "Please sign in.",
	},
	{
		sentinels: []error{service.ErrNeedsSecondFactor},
		status:    http.StatusForbidden, code: "second_factor_required",
		message: "Enter your two-factor code.",
	},
	{
		sentinels: []error{service.ErrTokenScope},
		status:    http.StatusForbidden, code: "insufficient_scope",
		message: "The API token does not allow this operation.",
	},
	{
		sentinels: []error{auth.ErrThrottled},
		status:    http.StatusTooManyRequests, code: "throttled",
		message: "Too many attempts. Try again later.",
		retryAfter: func() string {
			return strconv.Itoa(int(auth.DefaultThrottle().RetryAfter().Seconds()))
		},
	},
	{
		sentinels: []error{service.ErrEmailFactorDisabled},
		status:    http.StatusConflict, code: "email_factor_disabled",
		message: "This account does not accept a code by email. Turn it back on in settings.",
	},
	{
		sentinels: []error{service.ErrEmailCodeExhausted},
		status:    http.StatusTooManyRequests, code: "email_code_exhausted",
		message: "That emailed code has had too many attempts. Send yourself a new one.",
	},
	{
		sentinels: []error{service.ErrCodeJustSent},
		status:    http.StatusTooManyRequests, code: "code_just_sent",
		message:    "A code was just sent. Check your inbox, then try again in a minute.",
		retryAfter: seconds("60"),
	},
	{
		sentinels: []error{service.ErrLinkJustSent},
		status:    http.StatusTooManyRequests, code: "link_just_sent",
		message:    "A link was just sent. Check your inbox, then try again in two minutes.",
		retryAfter: seconds("120"),
	},
	{
		sentinels: []error{service.ErrTOTPNotEnrolled},
		status:    http.StatusConflict, code: "totp_not_enrolled",
		message: "Two-factor authentication is not set up on this account.",
	},
	{
		sentinels: []error{auth.ErrTOTPInvalid, auth.ErrTOTPReplay},
		status:    http.StatusBadRequest, code: "invalid_code",
		message: "That code is not valid. Codes can only be used once.",
	},
	{
		sentinels: []error{service.ErrEmailTaken},
		status:    http.StatusConflict, code: "email_taken", field: "email",
		message: "An account with this email already exists.",
	},
	{
		sentinels: []error{service.ErrEmailReserved},
		status:    http.StatusConflict, code: "email_reserved", field: "email",
		message: "That email address is reserved for this instance's administrator.",
	},
	{
		sentinels: []error{service.ErrWeakPassword},
		status:    http.StatusBadRequest, code: "weak_password", field: "password",
		text: ownText,
	},
	{
		// A request the user can correct: a bad server address, a rejected
		// credential, a destination the SSRF guard refuses.
		sentinels: []error{service.ErrInvalidInput},
		status:    http.StatusBadRequest, code: "invalid_input",
		text: withoutPrefix(service.ErrInvalidInput),
	},
	{
		sentinels: []error{service.ErrProviderNotConfigured},
		status:    http.StatusBadRequest, code: "provider_not_configured",
		message: "This provider is not set up on this instance yet.",
	},
	{
		sentinels: []error{service.ErrAccountDisconnected},
		status:    http.StatusConflict, code: "account_disconnected",
		message: "That calendar account needs reconnecting.",
	},
	{
		sentinels: []error{service.ErrInvalidZone},
		status:    http.StatusBadRequest, code: "invalid_timezone", field: "timezone",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrLastOwner},
		status:    http.StatusConflict, code: "last_owner",
		message: "A household must keep at least one owner.",
	},
	{
		sentinels: []error{service.ErrSurfaceNotGranted},
		status:    http.StatusConflict, code: "surface_not_granted",
		text: ownText,
	},
	{
		// Unlike a household role, this one is worth naming: an admin screen
		// that says "not found" reads as a bug rather than a permission.
		sentinels: []error{service.ErrNotAdmin},
		status:    http.StatusForbidden, code: "not_admin",
		message: "This needs an instance administrator.",
	},
	{
		// Named for the same reason: the caller can see the household, so
		// "not found" would read as a bug. The message says what would work.
		sentinels: []error{service.ErrGrantInsufficient},
		status:    http.StatusForbidden, code: "grant_insufficient",
		message: "Opening a household does not cover this. It needs a member of the household.",
	},
	{
		sentinels: []error{service.ErrLastAdmin},
		status:    http.StatusConflict, code: "last_admin",
		message: "This instance must keep at least one administrator.",
	},
	{
		sentinels: []error{service.ErrConfiguredAdmin},
		status:    http.StatusConflict, code: "configured_admin",
		message: "This administrator is set by UPKEEPD_ADMIN_EMAIL. Change that setting to retire it.",
	},
	{
		sentinels: []error{service.ErrSelfTarget},
		status:    http.StatusConflict, code: "self_target",
		message: "You cannot do that to your own account.",
	},
	{
		sentinels: []error{service.ErrPasswordChangeRequired},
		status:    http.StatusForbidden, code: "password_change_required",
		message: "Set a new password before continuing.",
	},
	{
		sentinels: []error{service.ErrRegistrationClosed},
		status:    http.StatusForbidden, code: "registration_closed",
		message: "This instance is not open for registration.",
	},
	{
		sentinels: []error{service.ErrRegistrationNeedsInvite},
		status:    http.StatusForbidden, code: "registration_needs_invite",
		message: "Registration here needs an invitation. Follow the link you were sent.",
	},
	{
		sentinels: []error{service.ErrInviteInvalid},
		status:    http.StatusGone, code: "invite_invalid",
		message: "That link has expired or has already been used.",
	},
	{
		sentinels: []error{service.ErrWrongRecipient},
		status:    http.StatusForbidden, code: "invite_wrong_recipient",
		message: "That invitation was sent to a different email address.",
	},
	{
		sentinels: []error{service.ErrWrongAccount},
		status:    http.StatusForbidden, code: "wrong_account",
		message: "That link belongs to a different account. Sign in to that account, then open the link again.",
	},
	{
		sentinels: []error{service.ErrAlreadyMember},
		status:    http.StatusConflict, code: "already_member",
		message: "That person is already in this household.",
	},
	{
		// 409 rather than 400: the request is well formed, it just conflicts
		// with what is already recorded, and the caller can retry with
		// confirm_reset once they have looked.
		sentinels: []error{service.ErrMeterWentBackwards},
		status:    http.StatusConflict, code: "meter_went_backwards", field: "value",
		text: withoutPrefix(service.ErrMeterWentBackwards),
	},
	{
		sentinels: []error{service.ErrAssetFieldKeyInUse},
		status:    http.StatusConflict, code: "asset_field_key_in_use", field: "fields",
		text: withoutPrefix(service.ErrAssetFieldKeyInUse),
	},
	{
		sentinels: []error{service.ErrEmailUnchanged},
		status:    http.StatusBadRequest, code: "email_unchanged", field: "email",
		message: "That is already your email address.",
	},
	{
		sentinels: []error{service.ErrAvatarTooLarge},
		status:    http.StatusRequestEntityTooLarge, code: "image_too_large", field: "image",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrAvatarType},
		status:    http.StatusUnsupportedMediaType, code: "unsupported_image_type", field: "image",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrAssetCycle},
		status:    http.StatusBadRequest, code: "asset_cycle", field: "parent_id",
		message: "An asset cannot be placed inside itself.",
	},
	{
		sentinels: []error{service.ErrAttachmentTooLarge},
		status:    http.StatusRequestEntityTooLarge, code: "file_too_large", field: "file",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrQuotaExceeded},
		status:    http.StatusInsufficientStorage, code: "quota_exceeded",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrUnsupportedType},
		status:    http.StatusUnsupportedMediaType, code: "unsupported_file_type", field: "file",
		text: ownText,
	},
	{
		sentinels: []error{service.ErrPasskeysUnavailable},
		status:    http.StatusNotFound, code: "passkeys_unavailable",
		message: "Passkeys need this instance to be served over https.",
	},
	{
		// One message for every way a ceremony can fail. Naming which check
		// failed would tell whoever is guessing what to change.
		sentinels: []error{service.ErrPasskeyRejected},
		status:    http.StatusUnauthorized, code: "passkey_rejected",
		message: "That passkey was not accepted. Try again.",
	},
	{
		sentinels: []error{service.ErrPasskeyCloned},
		status:    http.StatusConflict, code: "passkey_cloned",
		message: "That security key may have been copied. Remove it and register a new one.",
	},
	{
		sentinels: []error{service.ErrPasskeyLast},
		status:    http.StatusConflict, code: "passkey_last",
		message: "That is the only way left to sign in. Set a password first.",
	},
	{
		sentinels: []error{service.ErrSSONotConfigured},
		status:    http.StatusNotFound, code: "sso_not_configured",
		message: "Single sign-on is not set up on this instance.",
	},
	{
		sentinels: []error{service.ErrSSOSignupClosed},
		status:    http.StatusForbidden, code: "sso_signup_closed",
		message: "That identity has no account here.",
	},
	{
		sentinels: []error{mail.ErrNotConfigured},
		status:    http.StatusServiceUnavailable, code: "mail_not_configured",
		message: "This instance cannot send email yet. An administrator needs to configure SMTP.",
	},
	{
		sentinels: []error{domain.ErrInvalidSchedule},
		status:    http.StatusBadRequest, code: "invalid_schedule", field: "schedule",
		text: ownText,
	},
}

func mappingFor(err error) (errorMapping, bool) {
	for _, m := range errorMappings {
		for _, sentinel := range m.sentinels {
			if errors.Is(err, sentinel) {
				return m, true
			}
		}
	}
	return errorMapping{}, false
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

	// The cases below come after every entry of errorMappings, as they did
	// when the two were one switch.
	if m, ok := mappingFor(err); ok {
		status, code, field, message = m.status, m.code, m.field, m.message
		if m.text != nil {
			message = m.text(err)
		}
		if m.retryAfter != nil {
			w.Header().Set("Retry-After", m.retryAfter())
		}
	} else {
		switch {
		case errors.As(err, &transition):
			status, code = http.StatusConflict, "invalid_state"
			message = transition.Error()

		case errors.Is(err, auth.ErrCSRF):
			status, code = http.StatusForbidden, "cross_site_blocked"
			message = "Request blocked by cross-site protection."

		case errors.Is(err, errBadRequest):
			status, code = http.StatusBadRequest, "bad_request"
			message = withoutPrefix(errBadRequest)(err)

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
