package api

import (
	"net/http"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func (s *Server) handleConnectCalDAV(w http.ResponseWriter, r *http.Request) {
	householdID, sess, err := s.householdAsMember(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		DisplayName string `json:"display_name"`
		ServerURL   string `json:"server_url"`
		Username    string `json:"username"`
		Password    string `json:"password"`
		// Home lab users run Nextcloud and Radicale on their own network, so
		// this has to be possible, but it is opt-in rather than the default.
		AllowPrivate bool `json:"allow_private"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	account, err := s.caldav.Connect(r.Context(), service.ConnectInput{
		HouseholdID:  householdID,
		UserID:       sess.User.ID,
		DisplayName:  body.DisplayName,
		ServerURL:    body.ServerURL,
		Username:     body.Username,
		Password:     body.Password,
		AllowPrivate: body.AllowPrivate,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	if err := s.sync.Enqueue(r.Context(), householdID, account.ID); err != nil {
		s.log.Error("enqueue first caldav sync", "account", account.ID, "error", err)
	}

	// The limits are returned with the account so the UI can be honest about
	// what this provider can actually do, rather than letting the user find
	// out by being disappointed.
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":           account.ID,
		"provider":     account.Provider,
		"display_name": account.DisplayName,
		"limits":       service.LimitsFor(account),
	})
}
