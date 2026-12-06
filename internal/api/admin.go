package api

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/service"
)

// smtpView is the relay without its password. A secret the screen has shown
// once is a secret in a browser cache, a screenshot, and a support ticket.
func smtpView(cfg config.SMTP) map[string]any {
	return map[string]any{
		"host":                 cfg.Host,
		"port":                 cfg.Port,
		"username":             cfg.Username,
		"from":                 cfg.From,
		"from_name":            cfg.FromName,
		"tls":                  cfg.TLS,
		"insecure_skip_verify": cfg.InsecureSkipVerify,
		"has_password":         cfg.Password != "",
	}
}

// oidcView is the provider without its client secret, for the same reason.
func oidcView(cfg config.OIDC) map[string]any {
	return map[string]any{
		"issuer":       cfg.Issuer,
		"client_id":    cfg.ClientID,
		"label":        cfg.Label,
		"allow_signup": cfg.AllowSignup,
		"has_secret":   cfg.ClientSecret != "",
	}
}

// accessView is the join policy plus which fields a file pins.
//
// Per field rather than one from_env flag: the policy always has a value, so
// pinning registration in a compose file must not make household creation
// uneditable too.
func accessView(cfg config.Access, env config.AccessEnv) map[string]any {
	return map[string]any{
		"registration":                cfg.Registration,
		"household_creation":          cfg.HouseholdCreation,
		"registration_from_env":       env.Registration != "",
		"household_creation_from_env": env.HouseholdCreation != "",
	}
}

// requireAdmin gates the instance-administration endpoints.
//
// Separate from the household roles: an owner runs one household, an instance
// admin runs the server. Neither implies the other, and this grants no access
// to household data: row-level security still applies to an admin exactly as
// it does to anyone else.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := CurrentSession(r.Context())
		if !ok || !sess.User.IsAdmin {
			writeError(w, r, s.log, service.ErrNotAdmin)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	stats, err := s.admin.Stats(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	stats.MailConfigured = s.enrollment.MailConfigured()
	stats.SSOConfigured = s.sso.Configured()

	writeJSON(w, http.StatusOK, map[string]any{
		"stats":   stats,
		"version": Version,
		// from_env means the value is pinned by a file, so the screen shows it
		// read-only rather than offering an edit that would be refused.
		"mail": map[string]any{
			"configured": s.enrollment.MailConfigured(),
			"from":       s.mailer.From(),
			"from_env":   s.settings.SMTPFromEnv(),
			"settings":   smtpView(s.settings.SMTP(r.Context())),
		},
		"sso": map[string]any{
			"configured":   s.sso.Configured(),
			"label":        s.sso.Label(),
			"redirect_uri": s.sso.RedirectURI(),
			"from_env":     s.settings.OIDCFromEnv(),
			"settings":     oidcView(s.settings.OIDC(r.Context())),
		},
		"access": accessView(
			s.settings.Access(r.Context()), s.settings.AccessFromEnv()),
		"attachments": map[string]any{
			"max_bytes":   s.cfg.Attachments.MaxBytes,
			"quota_bytes": s.cfg.Attachments.MaxHouseholdBytes,
		},
	})
}

func (s *Server) handleAdminListAccounts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.admin.ListAccounts(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handleAdminUpdateAccount(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	targetID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body struct {
		IsAdmin  *bool `json:"is_admin"`
		Disabled *bool `json:"disabled"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.IsAdmin == nil && body.Disabled == nil {
		writeError(w, r, s.log, badRequest("give is_admin, disabled, or both"))
		return
	}

	if body.Disabled != nil {
		if _, err := s.admin.SetDisabled(r.Context(), sess.User.ID, targetID, *body.Disabled); err != nil {
			writeError(w, r, s.log, err)
			return
		}
	}
	if body.IsAdmin != nil {
		if _, err := s.admin.SetAdmin(r.Context(), sess.User.ID, targetID, *body.IsAdmin); err != nil {
			writeError(w, r, s.log, err)
			return
		}
	}

	// Re-read rather than returning either write's result, so the response
	// reflects both changes when both were asked for.
	rows, err := s.admin.ListAccounts(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	for _, row := range rows {
		if row.ID == targetID {
			writeJSON(w, http.StatusOK, row)
			return
		}
	}
	writeError(w, r, s.log, service.ErrNotFound)
}

func (s *Server) handleAdminDeleteAccount(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	targetID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	if err := s.admin.DeleteAccount(r.Context(), sess.User.ID, targetID, s.cleanupAccount); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminResetSecondFactor clears a locked-out account's two-factor
// enrolment, so its owner can sign in with their password and set it up again.
func (s *Server) handleAdminResetSecondFactor(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	targetID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	wasOn, err := s.admin.ResetSecondFactor(r.Context(), targetID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Worth a line in the log whatever the outcome: it is one account gaining
	// a way in that it did not have a moment ago, at somebody else's request.
	s.log.InfoContext(r.Context(), "second factor reset by an administrator",
		"actor", sess.User.ID, "target", targetID, "was_enrolled", wasOn)

	writeJSON(w, http.StatusOK, map[string]any{"was_enrolled": wasOn})
}

// handleAdminTestMail proves the relay works from inside the app, which is
// where the operator will be when they get it wrong.
func (s *Server) handleAdminTestMail(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		To string `json:"to"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.To == "" {
		body.To = sess.User.Email
	}

	if err := s.enrollment.SendTestMessage(r.Context(), body.To); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent_to": body.To})
}

// handleAdminSaveSMTP stores the outbound mail relay.
func (s *Server) handleAdminSaveSMTP(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Host string `json:"host"`
		Port int    `json:"port"`
		User string `json:"username"`
		// Empty leaves the stored password alone, so the host can be edited
		// without retyping a secret the screen never shows back.
		Password           string `json:"password"`
		From               string `json:"from"`
		FromName           string `json:"from_name"`
		TLS                string `json:"tls"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.settings.SaveSMTP(r.Context(), sess.User.ID, service.SMTPInput{
		Host:               body.Host,
		Port:               body.Port,
		Username:           body.User,
		Password:           body.Password,
		From:               body.From,
		FromName:           body.FromName,
		TLS:                body.TLS,
		InsecureSkipVerify: body.InsecureSkipVerify,
	}); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	s.handleAdminOverview(w, r)
}

func (s *Server) handleAdminClearSMTP(w http.ResponseWriter, r *http.Request) {
	if err := s.settings.ClearSMTP(r.Context()); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminSaveSSO stores the single sign-on provider.
func (s *Server) handleAdminSaveSSO(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Issuer       string `json:"issuer"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Label        string `json:"label"`
		AllowSignup  bool   `json:"allow_signup"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.settings.SaveOIDC(r.Context(), sess.User.ID, service.OIDCInput{
		Issuer:       body.Issuer,
		ClientID:     body.ClientID,
		ClientSecret: body.ClientSecret,
		Label:        body.Label,
		AllowSignup:  body.AllowSignup,
	}); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	s.handleAdminOverview(w, r)
}

// handleAdminSaveAccess stores who may join this instance.
func (s *Server) handleAdminSaveAccess(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Registration      string `json:"registration"`
		HouseholdCreation string `json:"household_creation"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.settings.SaveAccess(r.Context(), sess.User.ID, config.Access{
		Registration:      body.Registration,
		HouseholdCreation: body.HouseholdCreation,
	}); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	s.handleAdminOverview(w, r)
}

func (s *Server) handleAdminClearSSO(w http.ResponseWriter, r *http.Request) {
	if err := s.settings.ClearOIDC(r.Context()); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
