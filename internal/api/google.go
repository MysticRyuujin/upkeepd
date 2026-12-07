package api

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/calendar/google"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func (s *Server) handleGoogleGuide(w http.ResponseWriter, r *http.Request) {
	guide, err := s.google.Guide(r.Context())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Push needs a public HTTPS address Google can reach. A LAN-only install
	// polls instead, and saying so up front beats the user wondering why
	// nothing arrives.
	writeJSON(w, http.StatusOK, map[string]any{
		"redirect_uri":   guide.RedirectURI,
		"steps":          guide.Steps,
		"notes":          guide.Notes,
		"configured":     guide.Configured,
		"push_supported": s.google.PushSupported(),
	})
}

func (s *Server) handleConfigureGoogle(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.google.Configure(r.Context(), body.ClientID, body.ClientSecret, sess.User.ID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGoogleConnect(w http.ResponseWriter, r *http.Request) {
	householdID, sess, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Surfaces string `json:"surfaces"`
	}
	if err := decodeOptionalJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Tasks by default. It is the only surface that completes both ways, and
	// writing both puts every chore into Google Calendar twice.
	surfaces := dbgen.CalendarSurfaceTasks
	if body.Surfaces != "" {
		surfaces = dbgen.CalendarSurface(body.Surfaces)
		switch surfaces {
		case dbgen.CalendarSurfaceEvents, dbgen.CalendarSurfaceTasks, dbgen.CalendarSurfaceBoth:
		default:
			writeError(w, r, s.log, badRequest("surfaces must be events, tasks, or both"))
			return
		}
	}

	url, err := s.google.BeginAuth(r.Context(), householdID, sess.User.ID, surfaces)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Returned rather than redirected: the caller is the SPA, which opens it
	// itself so it can restore its own state when the user comes back.
	writeJSON(w, http.StatusOK, map[string]string{"authorization_url": url})
}

// handleGoogleCallback receives the OAuth redirect.
//
// Google sends the browser here, so the response is a page rather than JSON.
func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	completionHeaders(w)

	q := r.URL.Query()
	if reason := q.Get("error"); reason != "" {
		// The user declined, or Google refused. Neither is an Upkeepd fault.
		s.renderCompletion(w, r, completionView{
			Status:  http.StatusOK,
			Heading: "Not connected",
			Message: "Google reported: " + reason + ". Nothing was changed.",
		})
		return
	}

	// The route sits outside the session group because Google sends the
	// browser here, so the session is read by hand. The cookie is Lax, and
	// this is a top-level navigation, so it arrives.
	sess, err := s.sessionFrom(r)
	if err != nil || !sess.MFASatisfied {
		s.renderCompletion(w, r, completionView{
			Status:  http.StatusUnauthorized,
			Heading: "Not connected",
			Message: "Sign in to Upkeepd in this browser, then start the connection again.",
		})
		return
	}

	account, err := s.google.CompleteAuth(r.Context(), sess.User.ID, q.Get("state"), q.Get("code"))
	if err != nil {
		status := http.StatusBadRequest
		var message string
		switch {
		case errors.Is(err, service.ErrForbidden):
			status = http.StatusForbidden
			message = "You are no longer an admin of that household, so nothing was connected."
		case errors.Is(err, google.ErrStateInvalid):
			message = "This authorization link has expired. Start again from Upkeepd."
		case errors.Is(err, google.ErrNoRefreshToken):
			message = "Google did not return a refresh token, so the connection " +
				"would stop working within an hour. Remove Upkeepd from your " +
				"Google account permissions and connect again."
		case errors.Is(err, service.ErrProviderNotConfigured):
			message = "This instance has no Google credentials configured yet."
		case errors.Is(err, service.ErrInvalidInput):
			message = err.Error()
		default:
			s.log.Error("google oauth callback", "error", err)
			status = http.StatusInternalServerError
			message = "Something went wrong finishing the connection."
		}
		s.renderCompletion(w, r, completionView{
			Status: status, Heading: "Not connected", Message: message,
		})
		return
	}

	// Sync immediately, so the calendar fills in while the user is still
	// looking at it rather than at the next scheduled pass.
	if err := s.sync.Enqueue(r.Context(), account.HouseholdID, account.ID); err != nil {
		s.log.Error("enqueue first sync", "account", account.ID, "error", err)
	}
	if err := s.google.EnsureWatch(r.Context(), account); err != nil &&
		!errors.Is(err, service.ErrPushUnavailable) {
		s.log.Warn("open watch channel", "account", account.ID, "error", err)
	}

	// Naming the wrong destination is worse than naming none: an account that
	// writes tasks has no Upkeepd calendar, because one is only created when
	// there are events to put in it.
	where := "in a calendar named Upkeepd"
	switch account.Surfaces {
	case dbgen.CalendarSurfaceTasks:
		where = "in a Google Tasks list named Upkeepd"
	case dbgen.CalendarSurfaceBoth:
		where = "in a calendar and a Google Tasks list, both named Upkeepd"
	}
	s.renderCompletion(w, r, completionView{
		Status:  http.StatusOK,
		Heading: "Connected",
		Task:    account.DisplayName,
		Message: "Your chores will appear " + where + ". You can close this page.",
	})
}

func (s *Server) handleListCalendarAccounts(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	accounts, err := s.google.ListAccounts(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Never the tokens. Only what the UI needs to show state and offer a
	// reconnect.
	out := make([]map[string]any, 0, len(accounts))
	for _, a := range accounts {
		entry := map[string]any{
			"id":           a.ID,
			"provider":     a.Provider,
			"display_name": a.DisplayName,
			"connected":    !a.DisconnectedAt.Valid,
			"created_at":   a.CreatedAt.Time,
			// What this provider can actually do. Stated up front rather than
			// discovered by disappointment.
			"limits":   service.LimitsFor(a),
			"surfaces": a.Surfaces,
			// What Google granted, which bounds what surfaces may become:
			// widening past it needs the consent screen, not this API.
			"surfaces_permitted": service.SurfacesFromScopes(a.Scopes),
		}
		switch {
		case a.LastError == nil:
		case a.DisconnectedAt.Valid:
			entry["needs_reconnect_because"] = *a.LastError
		default:
			// A fault a reconnect does not fix, such as an API that is not
			// enabled in the Google Cloud project.
			entry["sync_error"] = *a.LastError
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDisconnectCalendar(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	accountID, err := uuid.Parse(chiURLParam(r, "accountID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	if err := s.google.Disconnect(r.Context(), householdID, accountID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	accountID, err := uuid.Parse(chiURLParam(r, "accountID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	if err := s.sync.Enqueue(r.Context(), householdID, accountID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	// Accepted rather than OK: the work is queued, not done.
	w.WriteHeader(http.StatusAccepted)
}

// handleGoogleWebhook receives a change notification.
//
// The payload carries no change data, only a signal that something moved, so
// the response is always to queue an incremental sync. Nothing in the request
// is trusted beyond the channel identity.
func (s *Server) handleGoogleWebhook(w http.ResponseWriter, r *http.Request) {
	channelID := r.Header.Get("X-Goog-Channel-ID")
	resourceID := r.Header.Get("X-Goog-Resource-ID")
	token := r.Header.Get("X-Goog-Channel-Token")
	state := r.Header.Get("X-Goog-Resource-State")

	if channelID == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	notification, err := s.google.VerifyNotification(r.Context(), channelID, resourceID, token)
	if err != nil {
		// Unverified notifications get a 200 as well: Google retries anything
		// else, and a channel this instance no longer knows about would
		// otherwise be retried indefinitely.
		s.log.Debug("unverified google notification", "channel", channelID)
		w.WriteHeader(http.StatusOK)
		return
	}

	// "sync" is the handshake Google sends when a channel opens. There is
	// nothing to fetch for it.
	if state != "sync" {
		if err := s.sync.Enqueue(r.Context(), notification.HouseholdID, notification.AccountID); err != nil {
			s.log.Error("enqueue sync from notification", "account", notification.AccountID, "error", err)
		}
	}
	w.WriteHeader(http.StatusOK)
}

// handleSetCalendarSurfaces changes which surfaces an account writes to.
//
// Separate from connecting, because narrowing needs no new consent: an account
// already permitted to write both can be told to write one without going back
// to Google. Widening does need consent, and the service says so rather than
// storing an intent every sync would ignore.
func (s *Server) handleSetCalendarSurfaces(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	accountID, err := uuid.Parse(chiURLParam(r, "accountID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	var body struct {
		Surfaces string `json:"surfaces"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	account, err := s.google.SetSurfaces(
		r.Context(), householdID, accountID, dbgen.CalendarSurface(body.Surfaces))
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Queued rather than waited on: dropping a surface tombstones its rows and
	// the sync is what takes them out of the provider, so the caller should
	// not have to trigger that themselves to see the change land.
	if err := s.sync.Enqueue(r.Context(), householdID, accountID); err != nil {
		s.log.WarnContext(r.Context(), "could not queue a sync after a surface change",
			"account", accountID, "error", err)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":       account.ID,
		"surfaces": account.Surfaces,
	})
}
