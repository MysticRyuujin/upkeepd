package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// requireBrowserAdmin gates the household side of instance administration.
//
// Everything under it either reads across households or hands out access to
// one, so it is refused to an API token even when that token's owner is an
// administrator. A credential that sits in a config file for a year must not
// carry a way into every household on the instance, and refusing it only at the
// point of use would leave the route that issues the access open.
func (s *Server) requireBrowserAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := CurrentSession(r.Context())
		if !ok || !sess.User.IsAdmin || sess.APIToken {
			writeError(w, r, s.log, service.ErrNotAdmin)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// adminHouseholdID reads the household from the URL. There is no membership
// check: that is the point of these routes.
func adminHouseholdID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(chiURLParam(r, "householdID"))
	if err != nil {
		return uuid.Nil, service.ErrNotFound
	}
	return id, nil
}

func (s *Server) handleAdminListHouseholds(w http.ResponseWriter, r *http.Request) {
	rows, err := s.admin.ListHouseholds(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleAdminGetHousehold reports what one household holds, as counts.
//
// Counts, not contents: the screen exists so somebody can decide whether to
// delete a household or grant it a member, and neither decision needs to know
// what the chores are.
func (s *Server) handleAdminGetHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	household, impact, err := s.admin.HouseholdDetail(r.Context(), sess.User.ID, householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	members, err := s.admin.ListHouseholdMembers(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"household": household,
		"impact":    impact,
		"members":   members,
	})
}

func (s *Server) handleAdminListHouseholdMembers(w http.ResponseWriter, r *http.Request) {
	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	rows, err := s.admin.ListHouseholdMembers(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleAdminAddHouseholdMember puts an account into a household.
//
// This is the recovery this whole screen exists for: a household whose last
// member is gone has no route of its own left, because every one of them checks
// membership first.
func (s *Server) handleAdminAddHouseholdMember(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		UserID string `json:"user_id"`
		Role   string `json:"role"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	userID, err := uuid.Parse(body.UserID)
	if err != nil {
		writeError(w, r, s.log, badRequest("user_id must be an account id"))
		return
	}
	if body.Role == "" {
		body.Role = string(dbgen.MemberRoleOwner)
	}

	member, err := s.admin.AddHouseholdMember(
		r.Context(), sess.User.ID, householdID, userID, dbgen.MemberRole(body.Role))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, member)
}

func (s *Server) handleAdminSetHouseholdMemberRole(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	userID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body struct {
		Role string `json:"role"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.admin.SetHouseholdMemberRole(
		r.Context(), sess.User.ID, householdID, userID, dbgen.MemberRole(body.Role)); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminRemoveHouseholdMember(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	userID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	if err := s.admin.RemoveHouseholdMember(r.Context(), sess.User.ID, householdID, userID, s.cleanupAccount); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminDeleteHousehold destroys a household and everything in it.
//
// The exact name is required, as it is on the household's own delete route.
// Unlike that one it does not require the household to be empty, because the
// case it exists for is a household with nobody left in it at all.
func (s *Server) handleAdminDeleteHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	confirmName := r.URL.Query().Get("confirm_name")
	impact, err := s.admin.DeleteHousehold(
		r.Context(), sess.User.ID, householdID, confirmName, s.removeFiles)
	switch {
	case err == nil:
	case errors.Is(err, service.ErrHouseholdDeleteNeedsConfirmation):
		writeJSONError(w, http.StatusConflict, "household_delete_needs_confirmation", "",
			"Deleting a household cannot be undone. Confirm with its exact name.",
			map[string]any{"impact": impact})
		return
	default:
		writeError(w, r, s.log, err)
		return
	}

	s.log.InfoContext(r.Context(), "household deleted by an administrator",
		"actor", sess.User.ID, "household", householdID,
		"assets", impact.Assets, "tasks", impact.Tasks, "members", impact.Members)

	w.WriteHeader(http.StatusNoContent)
}

// handleAdminOpenHousehold grants the caller temporary access to a household.
func (s *Server) handleAdminOpenHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	grant, err := s.admin.OpenHousehold(r.Context(), sess.User.ID, householdID, body.Reason)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Logged as well as audited. The audit row is for the household to read;
	// this is for whoever is watching the server.
	s.log.InfoContext(r.Context(), "household opened by an administrator",
		"actor", sess.User.ID, "household", householdID, "expires_at", grant.ExpiresAt.Time)

	writeJSON(w, http.StatusCreated, grantView(grant))
}

func (s *Server) handleAdminCloseHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	householdID, err := adminHouseholdID(r)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.admin.CloseHousehold(r.Context(), sess.User.ID, householdID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.admin.AuditEntries(r.Context(), int32(queryInt(r, "limit", 100)))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleHouseholdAudit is the household's own log, for its members. It is how
// somebody in a household finds out that an administrator came in.
func (s *Server) handleHouseholdAudit(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	rows, err := s.households.AuditEntries(r.Context(), householdID, int32(queryInt(r, "limit", 100)))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func grantView(g dbgen.AdminHouseholdGrant) map[string]any {
	return map[string]any{
		"household_id": g.HouseholdID,
		"reason":       g.Reason,
		"granted_at":   g.GrantedAt.Time,
		"expires_at":   g.ExpiresAt.Time,
	}
}

// queryInt reads a bounded integer from the query string, falling back to a
// default when it is absent or not usable. Callers here only use it for a page
// size, where a bad value is better clamped than refused.
func queryInt(r *http.Request, name string, fallback int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 500 {
		return fallback
	}
	return n
}
