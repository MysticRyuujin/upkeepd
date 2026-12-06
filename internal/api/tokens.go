package api

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
)

func (s *Server) handleCreateAPIToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, _ := CurrentSession(r.Context())

	var body struct {
		Name      string   `json:"name"`
		Scopes    []string `json:"scopes"`
		ExpiresIn int      `json:"expires_in_days"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if len(body.Scopes) == 0 {
		writeError(w, r, s.log, badRequest("scopes must name at least one of read, write, admin"))
		return
	}
	if body.ExpiresIn < 0 || body.ExpiresIn > 3650 {
		writeError(w, r, s.log, badRequest("expires_in_days must be 0 or between 1 and 3650"))
		return
	}

	var expires time.Time
	if body.ExpiresIn > 0 {
		expires = s.clock.Now().AddDate(0, 0, body.ExpiresIn)
	}

	token, err := s.accounts.CreateAPIToken(r.Context(), sess.User.ID, body.Name, body.Scopes, expires)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":   token.ID,
		"name": token.Name,
		// Shown once. Only the hash is stored, so a lost token is revoked and
		// replaced rather than recovered.
		"token":  token.Secret,
		"notice": "Copy this now. It is not shown again.",
	})
}

func (s *Server) handleListAPITokens(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, _ := CurrentSession(r.Context())

	tokens, err := s.accounts.ListAPITokens(r.Context(), sess.User.ID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	out := make([]map[string]any, 0, len(tokens))
	for _, tok := range tokens {
		entry := map[string]any{
			"id":   tok.ID,
			"name": tok.Name,
			// The clear prefix, so a token can be recognised in this list and
			// revoked. It is not enough to authenticate with.
			"prefix":     tok.Prefix,
			"scopes":     tok.Scopes,
			"created_at": tok.CreatedAt.Time,
		}
		if tok.LastUsedAt.Valid {
			entry["last_used_at"] = tok.LastUsedAt.Time
		}
		if tok.ExpiresAt.Valid {
			entry["expires_at"] = tok.ExpiresAt.Time
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRevokeAPIToken(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	tokenID, err := uuid.Parse(chiURLParam(r, "tokenID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	if err := s.accounts.RevokeAPIToken(r.Context(), sess.User.ID, tokenID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
