package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// handleFeed serves a published calendar.
//
// There is no session: the URL is the credential. That is what lets Proton,
// which offers no API at all, subscribe to anything.
func (s *Server) handleFeed(w http.ResponseWriter, r *http.Request) {
	// Clients append .ics, and several of them decide how to treat a
	// subscription from the extension before reading the content type.
	token := strings.TrimSuffix(chiURLParam(r, "token"), ".ics")

	body, err := s.feeds.Render(r.Context(), token)
	if err != nil {
		if errors.Is(err, service.ErrFeedUnknown) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		writeError(w, r, s.log, err)
		return
	}

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	// The body carries every task in scope, and possibly completion links, so
	// no shared cache may keep a copy.
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Content-Disposition", `inline; filename="upkeepd.ics"`)
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Write(body)
}

func (s *Server) handleListFeeds(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	feeds, err := s.feeds.List(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Never the secret. It is shown once at creation and cannot be recovered,
	// which is the whole point of storing only its hash.
	out := make([]map[string]any, 0, len(feeds))
	for _, f := range feeds {
		entry := map[string]any{
			"id":           f.ID,
			"name":         f.Name,
			"scope":        f.Scope,
			"visibility":   f.Visibility,
			"action_links": f.ActionLinks,
			"created_at":   f.CreatedAt.Time,
		}
		if f.LastReadAt.Valid {
			entry["last_read_at"] = f.LastReadAt.Time
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateFeed(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name           string     `json:"name"`
		Scope          string     `json:"scope"`
		Visibility     string     `json:"visibility"`
		UserID         *uuid.UUID `json:"user_id"`
		TaskCategoryID *uuid.UUID `json:"task_category_id"`
		ActionLinks    *bool      `json:"action_links"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	householdID, sess, err := s.householdAsMember(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	scope := dbgen.FeedScope(body.Scope)
	switch scope {
	case dbgen.FeedScopeHousehold, dbgen.FeedScopeUser, dbgen.FeedScopeCategory:
	case "":
		scope = dbgen.FeedScopeHousehold
	default:
		writeError(w, r, s.log, badRequest("scope must be household, user, or category"))
		return
	}

	visibility := dbgen.FeedVisibility(body.Visibility)
	switch visibility {
	case dbgen.FeedVisibilityPrivate, dbgen.FeedVisibilityShared:
	case "":
		visibility = dbgen.FeedVisibilityPrivate
	default:
		writeError(w, r, s.log, badRequest("visibility must be private or shared"))
		return
	}

	// Private feeds carry action links by default: the URL already exposes
	// every task in scope, so granting completion to that same audience is a
	// small step, and it is what makes completing from a calendar work.
	actionLinks := visibility == dbgen.FeedVisibilityPrivate
	if body.ActionLinks != nil {
		actionLinks = *body.ActionLinks
	}

	feed, url, err := s.feeds.Create(r.Context(), service.NewFeedInput{
		HouseholdID:    householdID,
		Name:           body.Name,
		Scope:          scope,
		Visibility:     visibility,
		UserID:         body.UserID,
		TaskCategoryID: body.TaskCategoryID,
		ActionLinks:    actionLinks,
		CreatedBy:      sess.User.ID,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":           feed.ID,
		"name":         feed.Name,
		"scope":        feed.Scope,
		"visibility":   feed.Visibility,
		"action_links": feed.ActionLinks,
		// Shown once. Only the hash is stored, so this cannot be recovered.
		"url": url,
		"notice": "Copy this URL now. It is not shown again, and anyone holding " +
			"it can read every task in the feed" +
			map[bool]string{true: ", and mark those tasks done.", false: "."}[feed.ActionLinks],
	})
}

func (s *Server) handleRevokeFeed(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	feedID, err := uuid.Parse(chiURLParam(r, "feedID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	if err := s.feeds.Revoke(r.Context(), householdID, feedID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
