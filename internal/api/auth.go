package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

type sessionKey struct{}

// CurrentSession returns the authenticated caller, if any.
func CurrentSession(ctx context.Context) (service.Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(service.Session)
	return s, ok
}

// requireSession rejects unauthenticated requests.
//
// A session that has passed a password but not its second factor is treated as
// unauthenticated everywhere except the endpoints that complete the second
// factor. Otherwise TOTP would be an announcement rather than a gate.
func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.sessionFrom(r)
		if err != nil {
			writeError(w, r, s.log, err)
			return
		}
		if !sess.MFASatisfied {
			writeError(w, r, s.log, service.ErrNeedsSecondFactor)
			return
		}
		if sess.APIToken && !sess.Allows(defaultTokenScope(r)) {
			writeError(w, r, s.log, service.ErrTokenScope)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
	})
}

// defaultTokenScope is what an ordinary route needs: reading to read, writing
// to write. A route that needs more says so at its registration, with
// needScope, rather than being recognised here by the shape of its path.
func defaultTokenScope(r *http.Request) string {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return service.TokenScopeRead
	}
	return service.TokenScopeWrite
}

// needScope declares that a route needs more than its method implies.
//
// It wraps the handler rather than sitting in the middleware chain, so it runs
// after routing and cannot be confused about which route it is guarding. The
// previous version matched eight substrings against the raw URL path from
// inside the session middleware: a new sensitive route whose path contained
// none of them silently fell back to read or write, and the list had already
// drifted (PUT /me/avatar was matched only for PATCH, so it took a write
// token). Declared here, the requirement is visible where the route is, and a
// route cannot lose it by being renamed.
func (s *Server) needScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := CurrentSession(r.Context())
		if ok && sess.APIToken && !sess.Allows(scope) {
			writeError(w, r, s.log, service.ErrTokenScope)
			return
		}
		next(w, r)
	}
}

// adminScope is needScope for the routes that change who can get in, which is
// every one of them that this shorthand marks.
func (s *Server) adminScope(next http.HandlerFunc) http.HandlerFunc {
	return s.needScope(service.TokenScopeAdmin, next)
}

// requirePartialSession accepts a session that has not yet cleared its second
// factor. Only the second-factor endpoints use it.
func (s *Server) requirePartialSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := r.Header["Authorization"]; present {
			writeError(w, r, s.log, service.ErrSessionInvalid)
			return
		}
		sess, err := s.sessionFrom(r)
		if err != nil {
			writeError(w, r, s.log, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
	})
}

func (s *Server) sessionFrom(r *http.Request) (service.Session, error) {
	// A bearer token is checked first: scripts and add-ons authenticate with
	// one, and they send no cookie at all.
	if token, ok := auth.BearerToken(r); ok {
		return s.accounts.AuthenticateAPIToken(r.Context(), token)
	}
	if _, present := r.Header["Authorization"]; present {
		return service.Session{}, service.ErrSessionInvalid
	}
	secret, ok := auth.SessionSecret(r, s.cfg.BaseURL)
	if !ok {
		return service.Session{}, service.ErrSessionInvalid
	}
	return s.accounts.Authenticate(r.Context(), secret)
}

// requireCSRF blocks cross-site state changes.
//
// Only cookie-authenticated requests need this. A bearer token is not attached
// by the browser automatically, so a cross-site page cannot cause one to be
// sent, and requiring an Origin header would break every command-line client.
func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sess, ok := CurrentSession(r.Context()); ok && sess.APIToken {
			next.ServeHTTP(w, r)
			return
		}
		if err := auth.CheckOrigin(r, s.cfg.BaseURL); err != nil {
			writeError(w, r, s.log, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// householdFromPath resolves the household in the URL and checks membership.
//
// Every household-scoped handler goes through here, so authorization is
// impossible to forget: a handler cannot obtain a household id any other way.
func (s *Server) householdFromPath(r *http.Request, need dbgen.MemberRole) (uuid.UUID, service.Session, error) {
	access, err := s.resolveHousehold(r, need)
	return access.ID, access.Session, err
}

// householdAsMember is householdFromPath for the handlers a break-glass grant
// must not reach.
//
// A grant is a way to look at a household in order to repair it, and to do the
// ordinary work of a member while you are there. It expires, and every use of
// it is in that household's own audit log. What it must not do is leave
// something behind that outlives it:
//
//   - Membership changes, because an administrator who adds themselves during
//     the window is still a member after it, and the expiry means nothing.
//   - Deleting the household and exporting it whole, because destruction and
//     bulk extraction should go through the administration routes that record
//     them, or not at all.
//   - Connecting an integration, because a calendar joined under a grant keeps
//     syncing the household outward long after the window closes.
//   - Creating a calendar feed, for the same reason and more sharply: the URL
//     is the credential, and a private feed carries completion links, so one
//     minted during the window can still read the agenda and tick chores off
//     long after the window shut.
//
// It gates on real membership, not on the effective role, so an administrator
// who genuinely belongs to the household keeps everything their own role gives
// them whether or not they also hold a grant.
func (s *Server) householdAsMember(
	r *http.Request, need dbgen.MemberRole,
) (uuid.UUID, service.Session, error) {
	id, sess, _, err := s.householdAsMemberWithRole(r, need)
	return id, sess, err
}

// householdAsMemberWithRole is householdAsMember for the handlers that also
// need the actor's own rank.
func (s *Server) householdAsMemberWithRole(
	r *http.Request, need dbgen.MemberRole,
) (uuid.UUID, service.Session, dbgen.MemberRole, error) {
	access, err := s.resolveHousehold(r, need)
	if err != nil {
		return uuid.Nil, access.Session, "", err
	}
	// The real membership decides, so a grant neither grants this nor takes it
	// away. Reading the effective role here refused an administrator who was
	// already a member of the household the moment they opened it.
	if !service.RoleAtLeast(access.Member, need) {
		if access.Member == "" {
			return uuid.Nil, access.Session, "", service.ErrGrantInsufficient
		}
		return uuid.Nil, access.Session, "", service.ErrForbidden
	}
	return access.ID, access.Session, access.Member, nil
}

// householdAccess is who the caller is in one household.
type householdAccess struct {
	ID      uuid.UUID
	Session service.Session
	// Role is what the caller may do here, which a break-glass grant can raise
	// to owner.
	Role dbgen.MemberRole
	// Member is the caller's real membership, empty when they are not a member
	// at all. Kept apart from Role so a route can insist on the one it means.
	Member dbgen.MemberRole
	// Granted reports that Role came from a grant rather than from Member.
	Granted bool
}

// resolveHousehold reads the household from the URL and decides what the caller
// may do in it.
func (s *Server) resolveHousehold(
	r *http.Request, need dbgen.MemberRole,
) (householdAccess, error) {
	sess, ok := CurrentSession(r.Context())
	if !ok {
		return householdAccess{}, service.ErrSessionInvalid
	}
	access := householdAccess{Session: sess}

	id, err := uuid.Parse(chiURLParam(r, "householdID"))
	if err != nil {
		return access, service.ErrNotFound
	}

	role, err := s.households.Authorize(r.Context(), sess.User.ID, id)
	if err != nil && !errors.Is(err, service.ErrNotMember) {
		return access, err
	}
	if err == nil {
		access.Member = role
	}
	access.Role = access.Member

	// Only an administrator can hold a grant, and only when they are signed in
	// through a browser. An API token is refused here and on the routes that
	// issue a grant, because a long-lived credential must not quietly carry
	// access to every household on the instance.
	if sess.User.IsAdmin && !sess.APIToken && !service.RoleAtLeast(access.Role, dbgen.MemberRoleOwner) {
		held, gErr := s.admin.HouseholdGrant(r.Context(), sess.User.ID, id)
		if gErr != nil {
			return access, gErr
		}
		if held {
			access.Role, access.Granted = dbgen.MemberRoleOwner, true
		}
	}
	if access.Role == "" {
		return access, service.ErrNotMember
	}

	if !service.RoleAtLeast(access.Role, need) {
		return access, service.ErrForbidden
	}
	access.ID = id
	return access, nil
}

// handleRegister creates an account.
func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
		// The secret from an invitation link. It both authorizes the account
		// on an invite-only instance and joins the household in one step.
		InviteToken string `json:"invite_token"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	user, err := s.accounts.Register(r.Context(), s.settings.Access(r.Context()), service.RegisterInput{
		Email:       body.Email,
		DisplayName: body.DisplayName,
		Password:    body.Password,
		InviteToken: body.InviteToken,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, userView(user))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	res, err := s.accounts.Login(r.Context(), service.LoginInput{
		Email:     body.Email,
		Password:  body.Password,
		IP:        ClientIP(r.Context()),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	auth.SetSessionCookie(w, s.cfg.BaseURL, res.SessionSecret, s.clock.Now(), res.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":                   userView(res.User),
		"second_factor_required": res.NeedsSecondFactor,
	})
}

// mayCreateHousehold enforces the household-creation policy.
//
// Checked at every entry point rather than in the service, because there are
// two: the ordinary create, and importing an export, which builds a household
// and its owner directly.
func (s *Server) mayCreateHousehold(r *http.Request) error {
	if s.settings.Access(r.Context()).HouseholdCreation != config.HouseholdCreationAdmins {
		return nil
	}
	sess, ok := CurrentSession(r.Context())
	if !ok || !sess.User.IsAdmin {
		return service.ErrForbidden
	}
	return nil
}

// requirePasswordChange freezes an account that is still holding a password it
// was told to replace.
//
// A gate in the interface alone would not be one: the generated bootstrap
// password is written to the log in full, and anything holding it could reach
// the API directly, mint a token, and never change it. The obligation belongs
// where it cannot be skipped by not using the browser.
func (s *Server) requirePasswordChange(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sess, ok := CurrentSession(r.Context()); ok && sess.MustChangePassword {
			writeError(w, r, s.log, service.ErrPasswordChangeRequired)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleChangePassword replaces the caller's own password.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	sess, _ := CurrentSession(r.Context())
	if err := s.accounts.ChangePassword(
		r.Context(), sess, body.CurrentPassword, body.NewPassword,
	); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if secret, ok := auth.SessionSecret(r, s.cfg.BaseURL); ok {
		if err := s.accounts.Logout(r.Context(), secret); err != nil {
			writeError(w, r, s.log, err)
			return
		}
	}
	auth.ClearSessionCookie(w, s.cfg.BaseURL)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	memberships, granted, err := s.householdsInView(r, sess)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// A household this administrator has opened counts as reachable, or the
	// grant would give access the interface has no way to reach: the switcher,
	// the global agenda and this list are all built from memberships, so a
	// granted household would exist only for somebody who typed its URL.
	//
	// Marked as granted rather than folded in, so the interface can say the
	// access is temporary and offer to end it.

	// The name comes along, because a switcher that lists uuid prefixes is
	// unusable the moment somebody belongs to two households. One transaction
	// scoped to all of them: the isolation policy takes a list, so a
	// transaction per household would be sequential round trips for nothing.
	ids := make([]string, 0, len(memberships)+len(granted))
	uuids := make([]uuid.UUID, 0, len(memberships)+len(granted))
	for _, m := range memberships {
		ids = append(ids, m.HouseholdID.String())
		uuids = append(uuids, m.HouseholdID)
	}
	for id := range granted {
		ids = append(ids, id.String())
		uuids = append(uuids, id)
	}

	byID := make(map[uuid.UUID]dbgen.Household, len(memberships))
	if len(ids) > 0 {
		if err := s.db.InHousehold(r.Context(), ids, func(tx pgx.Tx) error {
			rows, err := dbgen.New(tx).ListHouseholdsByID(r.Context(), uuids)
			if err != nil {
				return err
			}
			for _, hh := range rows {
				byID[hh.ID] = hh
			}
			return nil
		}); err != nil {
			s.log.WarnContext(r.Context(), "could not read household names", "error", err)
		}
	}

	views := make([]map[string]any, 0, len(memberships)+len(granted))
	for _, m := range memberships {
		views = append(views, householdEntry(m.HouseholdID, m.Role, byID, nil))
	}
	for id, g := range granted {
		views = append(views, householdEntry(id, dbgen.MemberRoleOwner, byID, &g))
	}
	user := userView(sess.User)
	// Only here. Every other userView describes somebody else, and whether
	// their password is due for a change is not the caller's business.
	user["must_change_password"] = s.accounts.PasswordMustChange(r.Context(), sess.User.ID)
	user["pending_email"] = sess.User.PendingEmail

	writeJSON(w, http.StatusOK, map[string]any{
		"user":       user,
		"households": views,
		"capabilities": map[string]any{
			"mail":     s.enrollment.MailConfigured(),
			"sso":      s.sso.Configured(),
			"passkeys": s.passkeys.Configured(),
			// Whether a CalDAV server on a private network may be connected,
			// so the form offers the choice only where it can be honoured.
			"caldav_private": s.cfg.CalDAVAllowPrivate,
		},
	})
}

// handleTOTPStatus reports whether two-factor authentication is on.
//
// The settings screen holds no memory across a navigation, so without this it
// can only offer to set up an enrolment that may already exist. That reads as
// the setup having silently failed, and invites somebody to enrol twice.
func (s *Server) handleTOTPStatus(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	status, err := s.accounts.TOTPState(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// handleRegenerateRecoveryCodes issues a fresh set, invalidating the old one.
func (s *Server) handleRegenerateRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	codes, err := s.accounts.RegenerateRecoveryCodes(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Shown once, like the original set.
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

func (s *Server) handleBeginTOTP(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	enrol, err := s.accounts.BeginTOTP(r.Context(), sess.User)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// The secret is returned once, for the QR code. It is not readable again.
	writeJSON(w, http.StatusOK, map[string]string{
		"secret": enrol.Secret,
		"uri":    enrol.URI,
		"qr":     enrol.QR,
	})
}

func (s *Server) handleConfirmTOTP(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	codes, err := s.accounts.ConfirmTOTP(r.Context(), sess.User, body.Code)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Shown once. Only hashes are stored, so a lost set must be regenerated.
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

func (s *Server) handleVerifySecondFactor(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	secret, ok := auth.SessionSecret(r, s.cfg.BaseURL)
	if !ok {
		writeError(w, r, s.log, service.ErrSessionInvalid)
		return
	}
	if err := s.accounts.VerifySecondFactor(r.Context(), secret, sess.User, body.Code); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSecondFactorOptions says which second factors this account can use.
//
// Reachable on a half-authenticated session, because that is exactly when the
// screen asking for one needs to know. It is asked again after a reload
// rather than remembered from the login response, which is gone by then.
func (s *Server) handleSecondFactorOptions(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	passkey := false
	if s.passkeys.Configured() {
		has, err := s.passkeys.HasCredentials(r.Context(), sess.User.ID)
		if err != nil {
			writeError(w, r, s.log, err)
			return
		}
		passkey = has
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"passkey": passkey,
		// Needs a relay to send it and an account that has not turned the
		// fallback off. Offering it otherwise would be a button that fails.
		"email": s.enrollment.MailConfigured() && sess.User.EmailSecondFactor,
	})
}

// handleUpdateTOTPSettings changes how the second factor may be satisfied.
//
// Separate from turning two-factor on and off: this is about which fallbacks
// the account accepts, and the choice outlives any one enrolment.
func (s *Server) handleUpdateTOTPSettings(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		EmailBackup *bool `json:"email_backup"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.EmailBackup == nil {
		writeError(w, r, s.log, badRequest("give email_backup"))
		return
	}

	if err := s.accounts.SetEmailSecondFactor(
		r.Context(), sess.User.ID, *body.EmailBackup); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	status, err := s.accounts.TOTPState(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// handleSendSecondFactorEmail mails a sign-in code to the account's own
// address, for somebody who cannot reach their authenticator.
func (s *Server) handleSendSecondFactorEmail(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	if err := s.enrollment.SendSecondFactorCode(r.Context(), sess.User); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// The address is not echoed back. Whoever is at this point has the
	// password, but a half-authenticated session is exactly the state where an
	// attacker might be, and there is no reason to hand them the address.
	writeJSON(w, http.StatusAccepted, map[string]any{
		"message": "A code is on its way to the address on your account.",
	})
}

func (s *Server) handleDisableTOTP(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())
	if err := s.accounts.DisableTOTP(r.Context(), sess.User.ID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// userView is the account shape every endpoint returns.
//
// avatar_updated_at is null when there is no picture, and otherwise changes
// whenever the picture does. That is what lets a client decide not to request
// an avatar that does not exist, and stops it showing a cached copy of one
// that has been replaced.
func userView(u dbgen.User) map[string]any {
	var avatar any
	if u.AvatarPath != nil {
		avatar = u.AvatarUpdatedAt.Time
	}
	return map[string]any{
		"id":                u.ID,
		"email":             u.Email,
		"display_name":      u.DisplayName,
		"is_admin":          u.IsAdmin,
		"email_verified":    u.EmailVerifiedAt.Valid,
		"created_at":        u.CreatedAt.Time,
		"avatar_updated_at": avatar,
	}
}

func badRequest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errBadRequest, fmt.Sprintf(format, args...))
}

// errNoBody is a bad request in its own right, so a handler that requires a
// body still gets a 400, while one that does not can test for this alone.
var errNoBody = fmt.Errorf("%w: request body is required", errBadRequest)

// roleIn reports the caller's role in a household, if they are a member.
func roleIn(memberships []service.Membership, householdID uuid.UUID) (dbgen.MemberRole, bool) {
	for _, m := range memberships {
		if m.HouseholdID == householdID {
			return m.Role, true
		}
	}
	return "", false
}

// householdEntry is one row of the household list on /me.
//
// A granted entry carries its expiry, so the interface can say the access is
// temporary and show what is left of it rather than presenting it as ordinary
// membership.
func householdEntry(
	id uuid.UUID,
	role dbgen.MemberRole,
	byID map[uuid.UUID]dbgen.Household,
	grant *dbgen.AdminHouseholdGrant,
) map[string]any {
	view := map[string]any{
		"household_id": id,
		"role":         role,
		"name":         "",
	}
	if hh, ok := byID[id]; ok {
		view["name"] = hh.Name
		view["timezone"] = hh.Timezone
		view["unit_system"] = hh.UnitSystem
	}
	if grant != nil {
		view["granted"] = true
		view["grant_reason"] = grant.Reason
		view["grant_expires_at"] = grant.ExpiresAt.Time
	}
	return view
}

// requireScope is needScope for a whole subtree.
//
// Used where the scope has to be decided before another gate reports something
// else: /admin runs this ahead of requireAdmin, so a write token is refused for
// being the wrong kind of credential rather than for belonging to somebody who
// is not an administrator. Which of the two the caller hears should not depend
// on the order the middleware happens to sit in.
func (s *Server) requireScope(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess, ok := CurrentSession(r.Context())
			if ok && sess.APIToken && !sess.Allows(scope) {
				writeError(w, r, s.log, service.ErrTokenScope)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// householdsInView is every household the caller can reach: the ones they
// belong to, plus any they currently hold a break-glass grant for.
//
// Both the account summary and the global agenda are built from it. Leaving a
// granted household out of them made the grant reachable only by typing the
// URL: the switcher, the agenda and the household list all come from
// membership, and a grant is not one.
func (s *Server) householdsInView(
	r *http.Request, sess service.Session,
) ([]service.Membership, map[uuid.UUID]dbgen.AdminHouseholdGrant, error) {
	memberships, err := s.households.MembershipsFor(r.Context(), sess.User.ID)
	if err != nil {
		return nil, nil, err
	}
	if !sess.User.IsAdmin || sess.APIToken {
		return memberships, nil, nil
	}

	grants, err := s.admin.GrantsFor(r.Context(), sess.User.ID)
	if err != nil {
		return nil, nil, err
	}
	granted := make(map[uuid.UUID]dbgen.AdminHouseholdGrant, len(grants))
	for _, g := range grants {
		if _, member := roleIn(memberships, g.HouseholdID); !member {
			granted[g.HouseholdID] = g
		}
	}
	return memberships, granted, nil
}
