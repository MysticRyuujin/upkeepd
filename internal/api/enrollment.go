package api

import (
	"encoding/base64"
	"errors"
	"net/http"

	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// inviteView hides the token hash behind an opaque id. The hash is the
// primary key, so it is what a revoke has to name, but sending raw bytes to a
// client and back is worse than sending a string.
func inviteView(t dbgen.AuthToken) map[string]any {
	return map[string]any{
		"id":         base64.RawURLEncoding.EncodeToString(t.TokenHash),
		"email":      t.Email,
		"role":       t.Role,
		"expires_at": t.ExpiresAt.Time,
		"created_at": t.CreatedAt.Time,
	}
}

func (s *Server) handleListInvites(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	rows, err := s.enrollment.ListInvites(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, inviteView(row))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	householdID, sess, actor, err := s.householdAsMemberWithRole(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.Role == "" {
		body.Role = string(dbgen.MemberRoleMember)
	}

	// Nobody invites somebody above their own rank. Changing a role and
	// removing a member both refuse it, and an invitation is the third way to
	// put somebody in a household: without this an admin invites themselves at
	// a second address as an owner, accepts, and outranks the owner who
	// invited them.
	if !service.RoleAtLeast(actor, dbgen.MemberRole(body.Role)) {
		writeError(w, r, s.log, service.ErrForbidden)
		return
	}

	row, err := s.enrollment.Invite(
		r.Context(), householdID, sess.User, body.Email, dbgen.MemberRole(body.Role))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, inviteView(row))
}

func (s *Server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	hash, err := base64.RawURLEncoding.DecodeString(chiURLParam(r, "inviteID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	if err := s.enrollment.RevokeInvite(r.Context(), householdID, hash); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handlePreviewInvite is unauthenticated: the token is the credential, and the
// point is to show what is being joined before anyone signs in.
func (s *Server) handlePreviewInvite(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		writeError(w, r, s.log, badRequest("no invitation token was given"))
		return
	}
	preview, err := s.enrollment.PreviewInvite(r.Context(), token)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	householdID, err := s.enrollment.AcceptInvite(r.Context(), body.Token, sess.User)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"household_id": householdID})
}

// handleRequestPasswordReset always answers the same way. Reporting whether an
// address is known would turn this form into an account enumerator.
func (s *Server) handleRequestPasswordReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.enrollment.RequestPasswordReset(r.Context(), body.Email); err != nil {
		// A relay that is not configured is worth telling the user about:
		// they would otherwise wait for a message nobody can send. Anything
		// else is logged and swallowed, so a delivery failure cannot be used
		// to tell a known address from an unknown one.
		if isInvalidInput(err) || errors.Is(err, mail.ErrNotConfigured) {
			writeError(w, r, s.log, err)
			return
		}
		s.log.ErrorContext(r.Context(), "password reset failed", "error", err)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"message": "If that address has an account, a reset link is on its way.",
	})
}

func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.enrollment.ResetPassword(r.Context(), body.Token, body.Password); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSendVerification(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())
	if err := s.enrollment.SendVerification(r.Context(), sess.User); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleVerifyEmail needs a session as well as the token: the link shows that
// somebody reads the mailbox, and the session shows it is the account's owner.
func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.enrollment.VerifyEmail(r.Context(), body.Token, sess.User.ID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAuthOptions tells the sign-in screen what this instance offers, so it
// can show an SSO button or a "forgot password" link only when they work.
func (s *Server) handleAuthOptions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"password_reset": s.enrollment.MailConfigured(),
		"passkeys":       s.passkeys.Configured(),
		// Not a secret: the form's presence already says it, and hiding a
		// register button that always fails is the point of sending it.
		"registration": s.settings.Access(r.Context()).Registration,
		"sso": map[string]any{
			"enabled": s.sso.Configured(),
			"label":   s.sso.Label(),
		},
	})
}
