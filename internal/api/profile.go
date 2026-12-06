package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// handleUpdateProfile edits the caller's own account.
//
// Separate from the admin routes, which are about other people's accounts. A
// user renaming themselves needs no privilege beyond being signed in.
func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		DisplayName *string `json:"display_name"`
		Email       *string `json:"email"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if body.DisplayName == nil && body.Email == nil {
		writeError(w, r, s.log, badRequest("give display_name, email, or both"))
		return
	}

	user := sess.User
	var err error
	if body.DisplayName != nil {
		if user, err = s.profiles.UpdateName(r.Context(), sess.User.ID, *body.DisplayName); err != nil {
			writeError(w, r, s.log, err)
			return
		}
	}
	if body.Email != nil {
		mail := s.enrollment.MailConfigured()
		if user, err = s.profiles.UpdateEmail(r.Context(), sess.User, *body.Email, mail); err != nil {
			writeError(w, r, s.log, err)
			return
		}
		// The change waits for the link mailed here. Nothing is pending when
		// the request withdrew a change by naming the current address.
		if mail && user.PendingEmail != nil {
			if err := s.enrollment.SendVerification(r.Context(), user); err != nil {
				s.log.WarnContext(r.Context(), "could not send the confirmation for a changed address", "error", err)
			}
		}
	}
	view := userView(user)
	// The caller's own account, so an address waiting for its confirmation
	// is theirs to see.
	view["pending_email"] = user.PendingEmail
	writeJSON(w, http.StatusOK, view)
}

// handleSetAvatar accepts a profile picture as multipart/form-data.
func (s *Server) handleSetAvatar(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	// Capped before parsing, for the same reason as attachments: the parser
	// spools anything past its memory budget to disk.
	r.Body = http.MaxBytesReader(w, r.Body, maxAvatarRequestBytes)

	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, r, s.log, fmt.Errorf("%w: the limit is 2 MB", service.ErrAvatarTooLarge))
			return
		}
		writeError(w, r, s.log, badRequest("expected a multipart/form-data upload with an image field"))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile("image")
	if err != nil {
		writeError(w, r, s.log, badRequest("no image was attached"))
		return
	}
	defer func() { _ = file.Close() }()

	contentType := contentTypeOf(header.Header.Get("Content-Type"), header.Filename)
	if err := s.profiles.SetAvatar(r.Context(), sess.User.ID, contentType, file); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteAvatar removes the caller's picture.
func (s *Server) handleDeleteAvatar(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())
	if err := s.profiles.ClearAvatar(r.Context(), sess.User.ID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleGetAvatar serves any signed-in user's picture.
//
// Readable by any authenticated caller rather than only its owner: an avatar
// is shown beside a name in a member list, and hiding it from the people who
// share a household with you would make the feature pointless.
func (s *Server) handleGetAvatar(w http.ResponseWriter, r *http.Request) {
	userID, err := uuid.Parse(chiURLParam(r, "userID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	body, contentType, err := s.profiles.OpenAvatar(r.Context(), userID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	defer func() { _ = body.Close() }()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// The stored name carries a content hash, so a changed picture is a
	// different URL and this can be cached hard.
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, "avatar", time.Time{}, body)
}

// handleUpdateHousehold renames a household or changes how its schedules are
// read. Admin or owner, like the other household-wide settings.
func (s *Server) handleUpdateHousehold(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Locale and week start are optional here, so they are pointers: sending
	// neither must leave them alone rather than blanking the locale and
	// resetting the week to Sunday.
	var body struct {
		Name       string  `json:"name"`
		Timezone   string  `json:"timezone"`
		Locale     *string `json:"locale"`
		UnitSystem string  `json:"unit_system"`
		WeekStart  *int16  `json:"week_start"`

		RollOverdueEvents *bool `json:"roll_overdue_events"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	current, err := s.households.Get(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	in := service.UpdateHouseholdInput{
		Name:       body.Name,
		Timezone:   body.Timezone,
		UnitSystem: body.UnitSystem,
		Locale:     current.Locale,
		WeekStart:  current.WeekStart,

		RollOverdueEvents: current.RollOverdueEvents,
	}
	if body.Locale != nil {
		in.Locale = *body.Locale
	}
	if body.WeekStart != nil {
		in.WeekStart = *body.WeekStart
	}
	if body.RollOverdueEvents != nil {
		in.RollOverdueEvents = *body.RollOverdueEvents
	}

	hh, err := s.households.Update(r.Context(), householdID, in)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, hh)
}

// handleSetMemberRole promotes or demotes a member.
func (s *Server) handleSetMemberRole(w http.ResponseWriter, r *http.Request) {
	householdID, _, actor, err := s.householdAsMemberWithRole(r, dbgen.MemberRoleAdmin)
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

	member, err := s.households.SetMemberRole(
		r.Context(), householdID, userID, dbgen.MemberRole(body.Role), actor)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user_id": member.UserID, "role": member.Role,
	})
}

// maxAvatarRequestBytes is the 2 MB image plus room for the multipart
// envelope around it.
const maxAvatarRequestBytes = (2 << 20) + (1 << 19)

// handleHouseholdDeleteImpact reports what deleting this household would
// destroy, so the dialog can say it before anyone commits to typing the name.
func (s *Server) handleHouseholdDeleteImpact(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleOwner)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	impact, err := s.households.DeleteImpact(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, impact)
}

// handleDeleteHousehold removes a household and everything in it.
//
// Owner only, and only once the owner is the last member. The exact name goes
// in the query string rather than a body, because a DELETE with a body is
// awkward for several HTTP clients and this mirrors the asset delete.
func (s *Server) handleDeleteHousehold(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleOwner)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	confirmName := r.URL.Query().Get("confirm_name")
	impact, err := s.households.Delete(r.Context(), householdID, confirmName, s.removeFiles)
	switch {
	case errors.Is(err, service.ErrHouseholdNotEmpty):
		writeJSONError(w, http.StatusConflict, "household_not_empty", "",
			"Remove the other members before deleting this household.",
			map[string]any{"impact": impact})
		return
	case errors.Is(err, service.ErrHouseholdDeleteNeedsConfirmation):
		writeJSONError(w, http.StatusConflict, "household_delete_needs_confirmation", "",
			"Deleting a household cannot be undone. Confirm with its exact name.",
			map[string]any{"impact": impact})
		return
	case err != nil:
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
