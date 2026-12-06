package api

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, service.TemplatesFor(r.URL.Query().Get("category")))
}

func (s *Server) handleApplyTemplate(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	var body struct {
		Slug           string     `json:"slug"`
		AssetID        *uuid.UUID `json:"asset_id"`
		MeterID        *uuid.UUID `json:"meter_id"`
		IntervalDays   int        `json:"interval_days"`
		MeterThreshold float64    `json:"meter_threshold"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	tmpl, ok := service.TemplateBySlug(body.Slug)
	if !ok {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	zone, err := s.householdZone(r, householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// Match the template's category to the household's own, so an applied
	// template lands where the user expects rather than uncategorised.
	var categoryID *uuid.UUID
	if err := s.db.InHousehold(r.Context(), []string{householdID.String()}, func(tx pgx.Tx) error {
		cats, err := dbgen.New(tx).ListTaskCategories(r.Context(), householdID)
		if err != nil {
			return err
		}
		for _, c := range cats {
			if c.SeededSlug != nil && *c.SeededSlug == tmpl.Category {
				id := c.ID
				categoryID = &id
				return nil
			}
		}
		return nil
	}); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	taskID, err := s.tasks.ApplyTemplate(r.Context(), service.ApplyTemplateInput{
		HouseholdID:    householdID,
		Slug:           body.Slug,
		AssetID:        body.AssetID,
		MeterID:        body.MeterID,
		Timezone:       zone,
		IntervalDays:   body.IntervalDays,
		MeterThreshold: body.MeterThreshold,
	}, categoryID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"task_id": taskID,
		"title":   tmpl.Title,
		// Returned so the UI can explain the interval it just created, and the
		// user can adjust it knowing what they are trading away.
		"why": tmpl.Why,
	})
}
