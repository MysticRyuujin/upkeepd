package api

import (
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// handleGlobalAgenda returns one agenda across every household the caller
// belongs to.
//
// A household is a sharing boundary, not a place. Locations are assets, so
// switching household to see a different building was never the intent: the
// useful view is everything at once, filtered by location or category. Each
// entry carries the location it sits under, which is the top-level ancestor
// of its asset, so the client can filter without walking the tree itself.
// completedWindowDays bounds how far back "show completed" looks. Long enough
// to cover a monthly chore, short enough that the view stays a view of now.
const completedWindowDays = 90

func (s *Server) handleGlobalAgenda(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 400 {
			writeError(w, r, s.log, badRequest("days must be between 1 and 400"))
			return
		}
		days = n
	}

	// Granted households included, or an administrator who opened one could
	// reach its own agenda and not see it here.
	memberships, granted, err := s.householdsInView(r, sess)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if len(memberships)+len(granted) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"entries": []any{}, "unscheduled": []any{}, "locations": []any{},
			"task_categories": []any{}, "households": []any{},
		})
		return
	}

	ids := make([]string, 0, len(memberships)+len(granted))
	uuids := make([]uuid.UUID, 0, len(memberships)+len(granted))
	for _, m := range memberships {
		ids = append(ids, m.HouseholdID.String())
		uuids = append(uuids, m.HouseholdID)
	}
	for id := range granted {
		ids = append(ids, id.String())
		uuids = append(uuids, id)
	}

	// Off unless asked for. The agenda answers "what needs doing"; a finished
	// chore is only ever context for that, so it never crowds the default view.
	includeCompleted := r.URL.Query().Get("include_completed") == "true"

	now := s.clock.Now()
	var out map[string]any

	// One transaction scoped to every household at once. The isolation policy
	// takes a list, so this is the ordinary path rather than a bypass.
	err = s.db.InHousehold(r.Context(), ids, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		assets, err := q.ListAssetsAcross(r.Context(), uuids)
		if err != nil {
			return err
		}
		unscheduledRows, err := q.ListUnscheduledTasksAcross(r.Context(), uuids)
		if err != nil {
			return err
		}
		categories, err := q.ListTaskCategoriesAcross(r.Context(), uuids)
		if err != nil {
			return err
		}
		houses, err := q.ListHouseholdsByID(r.Context(), uuids)
		if err != nil {
			return err
		}
		rows, err := q.ListAgendaAcross(r.Context(), dbgen.ListAgendaAcrossParams{
			HouseholdIds: uuids,
			Until:        pgtype.Timestamptz{Time: now.AddDate(0, 0, days), Valid: true},
			MaxRows:      1000,
		})
		if err != nil {
			return err
		}

		byAsset := make(map[uuid.UUID]dbgen.Asset, len(assets))
		for _, a := range assets {
			byAsset[a.ID] = a
		}
		byCategory := make(map[uuid.UUID]dbgen.TaskCategory, len(categories))
		for _, c := range categories {
			byCategory[c.ID] = c
		}
		byHousehold := make(map[uuid.UUID]dbgen.Household, len(houses))
		for _, h := range houses {
			byHousehold[h.ID] = h
		}

		// A location is a top-level asset: the house, the cabin, the truck.
		// Anything with no asset at all belongs to no location, which is a
		// real answer rather than a gap.
		locations := make([]map[string]any, 0)
		for _, a := range assets {
			if a.ParentID == nil && !a.ArchivedAt.Valid {
				locations = append(locations, map[string]any{
					"id": a.ID, "name": a.Name, "household_id": a.HouseholdID,
				})
			}
		}

		decorate := func(task dbgen.Task) map[string]any {
			entry := map[string]any{
				"task": task, "household_id": task.HouseholdID,
			}
			if h, ok := byHousehold[task.HouseholdID]; ok {
				entry["household_name"] = h.Name
			}
			if task.TaskCategoryID != nil {
				if c, ok := byCategory[*task.TaskCategoryID]; ok {
					entry["category"] = map[string]any{"id": c.ID, "name": c.Name, "color": c.Color}
				}
			}
			if task.AssetID != nil {
				if a, ok := byAsset[*task.AssetID]; ok {
					entry["asset"] = map[string]any{"id": a.ID, "name": a.Name}
				}
				if root, ok := rootAsset(byAsset, *task.AssetID); ok {
					entry["location"] = map[string]any{"id": root.ID, "name": root.Name}
				}
			}
			return entry
		}

		entries := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			occ := domain.Occurrence{
				State:       domain.OccurrenceState(row.TaskOccurrence.State),
				DueAt:       row.TaskOccurrence.DueAt.Time,
				WindowEndAt: row.TaskOccurrence.WindowEndAt.Time,
			}
			if row.TaskOccurrence.SnoozedUntil.Valid {
				occ.SnoozedUntil = row.TaskOccurrence.SnoozedUntil.Time
			}

			entry := decorate(row.Task)
			entry["occurrence"] = row.TaskOccurrence
			entry["overdue"] = occ.Overdue(now)
			entry["actionable"] = occ.Actionable(now)
			entries = append(entries, entry)
		}

		if includeCompleted {
			// A separate query with its own window, because folding completions
			// into the agenda query would fill its ascending row limit with the
			// oldest ones and drop the upcoming chores off the end.
			done, err := q.ListCompletedAcross(r.Context(), dbgen.ListCompletedAcrossParams{
				HouseholdIds: uuids,
				Since:        pgtype.Timestamptz{Time: now.AddDate(0, 0, -completedWindowDays), Valid: true},
				Until:        pgtype.Timestamptz{Time: now.AddDate(0, 0, days), Valid: true},
				MaxRows:      500,
			})
			if err != nil {
				return err
			}
			for _, row := range done {
				entry := decorate(row.Task)
				entry["occurrence"] = row.TaskOccurrence
				entry["overdue"] = false
				entry["actionable"] = false
				entries = append(entries, entry)
			}
		}

		unscheduled := make([]map[string]any, 0, len(unscheduledRows))
		for _, task := range unscheduledRows {
			unscheduled = append(unscheduled, decorate(task))
		}

		households := make([]map[string]any, 0, len(houses))
		for _, h := range houses {
			households = append(households, map[string]any{
				"id": h.ID, "name": h.Name, "timezone": h.Timezone,
			})
		}

		out = map[string]any{
			"entries":         entries,
			"unscheduled":     unscheduled,
			"locations":       locations,
			"task_categories": taskCategoryViews(categories),
			"households":      households,
		}
		return nil
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// rootAsset walks to the top of the tree. Bounded by the same depth limit the
// database enforces, so a corrupted parent chain cannot spin here.
func rootAsset(byID map[uuid.UUID]dbgen.Asset, start uuid.UUID) (dbgen.Asset, bool) {
	current, ok := byID[start]
	if !ok {
		return dbgen.Asset{}, false
	}
	for hops := 0; current.ParentID != nil && hops < 32; hops++ {
		parent, ok := byID[*current.ParentID]
		if !ok {
			break
		}
		current = parent
	}
	return current, true
}

func taskCategoryViews(rows []dbgen.TaskCategory) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		out = append(out, map[string]any{
			"id": c.ID, "name": c.Name, "color": c.Color,
			"icon": c.Icon, "household_id": c.HouseholdID,
		})
	}
	return out
}
