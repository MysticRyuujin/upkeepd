package api

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// passkeyView describes one registered authenticator.
//
// The credential id and the public key are left out. Neither is a secret, but
// neither is any use to the screen that lists them either, and an API that
// hands back key material invites somebody to treat it as an identifier.
func passkeyView(c dbgen.WebauthnCredential) map[string]any {
	view := map[string]any{
		"id":         c.ID,
		"name":       c.Name,
		"transports": c.Transports,
		// Whether losing the device loses the key. A synced passkey survives
		// it, a hardware key does not, and that is the one thing worth
		// knowing about a credential you are deciding whether to delete.
		"synced":       c.BackupEligible,
		"discoverable": c.Discoverable,
		"created_at":   c.CreatedAt.Time,
		"last_used_at": nil,
	}
	if c.LastUsedAt.Valid {
		view["last_used_at"] = c.LastUsedAt.Time
	}
	return view
}

func (s *Server) handleListPasskeys(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	rows, err := s.passkeys.List(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, passkeyView(row))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleBeginPasskeyRegistration returns the creation options the browser
// passes to navigator.credentials.create.
func (s *Server) handleBeginPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	options, err := s.passkeys.BeginRegistration(r.Context(), sess.User)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, options)
}

// handleFinishPasskeyRegistration stores what the authenticator produced.
//
// The name rides in a query parameter rather than the body, because the body
// is the attestation response exactly as the browser serialized it and
// wrapping it in an envelope would mean re-encoding it on the way out.
func (s *Server) handleFinishPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	row, err := s.passkeys.FinishRegistration(
		r.Context(), sess.User, r.URL.Query().Get("name"), r.Body)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, passkeyView(row))
}

func (s *Server) handleRenamePasskey(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	id, err := uuid.Parse(chiURLParam(r, "passkeyID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.passkeys.Rename(r.Context(), sess.User.ID, id, body.Name); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeletePasskey(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	id, err := uuid.Parse(chiURLParam(r, "passkeyID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	if err := s.passkeys.Delete(r.Context(), sess.User.ID, id); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleBeginPasskeyLogin starts a sign-in with no account named.
//
// Unauthenticated by necessity, and it names nobody: the options carry a
// challenge and nothing else, so this cannot be used to ask whether an
// address has an account.
func (s *Server) handleBeginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	options, err := s.passkeys.BeginLogin(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, options)
}

func (s *Server) handleFinishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	res, err := s.passkeys.FinishLogin(
		r.Context(), r.Body, ClientIP(r.Context()), r.UserAgent())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	auth.SetSessionCookie(w, s.cfg.BaseURL, res.SessionSecret, s.clock.Now(), res.ExpiresAt)
	writeJSON(w, http.StatusOK, map[string]any{
		"user": userView(res.User),
		// Always false. User verification was required of the ceremony, so
		// the credential was both factors on its own.
		"second_factor_required": false,
	})
}

// handleBeginSecondFactorPasskey offers a security key instead of a typed
// code, for a session that has passed its password and no more.
func (s *Server) handleBeginSecondFactorPasskey(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	options, err := s.passkeys.BeginSecondFactor(r.Context(), sess.User)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, options)
}

func (s *Server) handleFinishSecondFactorPasskey(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	secret, ok := auth.SessionSecret(r, s.cfg.BaseURL)
	if !ok {
		writeError(w, r, s.log, service.ErrSessionInvalid)
		return
	}
	if err := s.passkeys.FinishSecondFactor(r.Context(), secret, sess.User, r.Body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
