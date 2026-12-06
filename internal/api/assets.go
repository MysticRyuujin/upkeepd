package api

import (
	"time"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// assetBody is the writable shape of an asset. It replaces the record rather
// than merging, so the form always sends every field and clearing one is
// expressible.
type assetBody struct {
	Name        string         `json:"name"`
	Notes       *string        `json:"notes"`
	AssetTypeID uuid.UUID      `json:"asset_type_id"`
	ParentID    *uuid.UUID     `json:"parent_id"`
	Attributes  map[string]any `json:"attributes"`
	Archived    bool           `json:"archived"`
}

func (b assetBody) toInput() service.AssetInput {
	return service.AssetInput{
		Name:        b.Name,
		Notes:       b.Notes,
		AssetTypeID: b.AssetTypeID,
		ParentID:    b.ParentID,
		Attributes:  b.Attributes,
		Archived:    b.Archived,
	}
}

// assetView decodes the attributes column before sending it.
//
// The generated struct types jsonb as []byte, which encoding/json renders as
// base64. A client would receive "e30=" where it expects an object, so every
// path that returns an asset goes through here.
func assetView(a dbgen.Asset) map[string]any {
	attrs := map[string]any{}
	if len(a.Attributes) > 0 {
		_ = json.Unmarshal(a.Attributes, &attrs)
	}
	var archivedAt *time.Time
	if a.ArchivedAt.Valid {
		archivedAt = &a.ArchivedAt.Time
	}
	return map[string]any{
		"id":            a.ID,
		"name":          a.Name,
		"notes":         a.Notes,
		"asset_type_id": a.AssetTypeID,
		"parent_id":     a.ParentID,
		"attributes":    attrs,
		"archived_at":   archivedAt,
		"archived":      a.ArchivedAt.Valid,
		"created_at":    a.CreatedAt.Time,
		"updated_at":    a.UpdatedAt.Time,
	}
}

// assetViewsWithDetails adds needs_details to each row.
//
// The flag is derived rather than stored, so a type change updates every asset
// at once. Each distinct type is decoded once for the whole list rather than
// per asset. An archived asset never reports it: archiving is exempt from the
// required check, so flagging one would report work nobody can do.
func assetViewsWithDetails(rows []dbgen.Asset, types []dbgen.AssetType) []map[string]any {
	fieldsByType := make(map[uuid.UUID][]service.AssetTypeField, len(types))
	for _, t := range types {
		fields := []service.AssetTypeField{}
		if len(t.Fields) > 0 {
			_ = json.Unmarshal(t.Fields, &fields)
		}
		fieldsByType[t.ID] = fields
	}

	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		view := assetView(a)
		if !a.ArchivedAt.Valid {
			attrs, _ := view["attributes"].(map[string]any)
			view["needs_details"] = len(service.MissingDetails(fieldsByType[a.AssetTypeID], attrs)) > 0
		} else {
			view["needs_details"] = false
		}
		out = append(out, view)
	}
	return out
}

func (s *Server) handleCreateAsset(w http.ResponseWriter, r *http.Request) {
	var body assetBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	asset, err := s.assets.Create(r.Context(), householdID, body.toInput())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, assetView(asset))
}

func (s *Server) handleUpdateAsset(w http.ResponseWriter, r *http.Request) {
	assetID, err := uuid.Parse(chiURLParam(r, "assetID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body assetBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	asset, err := s.assets.Update(r.Context(), householdID, assetID, body.toInput())
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, assetView(asset))
}

func (s *Server) handleDeleteAsset(w http.ResponseWriter, r *http.Request) {
	assetID, err := uuid.Parse(chiURLParam(r, "assetID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	// Permanent deletion is an admin action; a member archives instead.
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// No request body. A plain DELETE succeeds when only children and tasks
	// are affected, because both survive unlinked. When meters or attachments
	// would go with it, the service refuses and the client repeats the call
	// with the asset's exact name.
	confirmName := r.URL.Query().Get("confirm_name")
	impact, err := s.assets.Delete(r.Context(), householdID, assetID, confirmName, s.removeFiles)
	if errors.Is(err, service.ErrAssetDeleteNeedsConfirmation) {
		writeJSONError(w, http.StatusConflict, "asset_delete_needs_confirmation", "",
			"Deleting this asset also deletes data that cannot be recovered. Confirm with its name.",
			map[string]any{"impact": impact})
		return
	}
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleGetAsset returns one asset with everything hanging off it: its meters
// and their latest readings, its children, its attachments, and the tasks
// that name it. One request, because the detail screen needs all of it.
func (s *Server) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	assetID, err := uuid.Parse(chiURLParam(r, "assetID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		asset, err := q.GetAsset(r.Context(), dbgen.GetAssetParams{HouseholdID: id, ID: assetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, service.ErrNotFound
		}
		if err != nil {
			return nil, 0, err
		}

		meters, err := q.ListMetersForAsset(r.Context(), dbgen.ListMetersForAssetParams{
			HouseholdID: id, AssetID: assetID,
		})
		if err != nil {
			return nil, 0, err
		}

		readings := make(map[string]any, len(meters))
		for _, m := range meters {
			latest, err := q.LatestMeterReading(r.Context(), dbgen.LatestMeterReadingParams{
				HouseholdID: id, MeterID: m.ID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, 0, err
			}
			readings[m.ID.String()] = map[string]any{
				"value":       service.NumericFloat(latest.Value),
				"observed_at": latest.ObservedAt.Time,
			}
		}

		attachments, err := q.ListAssetAttachments(r.Context(), dbgen.ListAssetAttachmentsParams{
			HouseholdID: id, AssetID: &assetID,
		})
		if err != nil {
			return nil, 0, err
		}

		all, err := q.ListAssets(r.Context(), dbgen.ListAssetsParams{
			HouseholdID: id, IncludeArchived: true,
		})
		if err != nil {
			return nil, 0, err
		}
		children := make([]map[string]any, 0)
		for _, candidate := range all {
			if candidate.ParentID != nil && *candidate.ParentID == assetID {
				children = append(children, assetView(candidate))
			}
		}

		tasks, err := q.ListTasks(r.Context(), dbgen.ListTasksParams{
			HouseholdID: id, IncludeArchived: false,
		})
		if err != nil {
			return nil, 0, err
		}
		related := make([]dbgen.Task, 0)
		for _, t := range tasks {
			if t.AssetID != nil && *t.AssetID == assetID {
				related = append(related, t)
			}
		}

		byID := make(map[uuid.UUID]dbgen.Asset, len(all))
		for _, candidate := range all {
			byID[candidate.ID] = candidate
		}
		// Walk up for the breadcrumb. Bounded by the same depth limit the
		// database enforces, so a corrupted row cannot spin here.
		ancestors := make([]map[string]any, 0)
		for cursor, hops := asset.ParentID, 0; cursor != nil && hops < 32; hops++ {
			parent, ok := byID[*cursor]
			if !ok {
				break
			}
			ancestors = append([]map[string]any{assetView(parent)}, ancestors...)
			cursor = parent.ParentID
		}

		assetType, err := q.GetAssetType(r.Context(), dbgen.GetAssetTypeParams{
			HouseholdID: id, ID: asset.AssetTypeID,
		})
		if err != nil {
			return nil, 0, err
		}
		fields := []service.AssetTypeField{}
		if len(assetType.Fields) > 0 {
			_ = json.Unmarshal(assetType.Fields, &fields)
		}

		view := assetView(asset)
		attrs, _ := view["attributes"].(map[string]any)
		missing := service.MissingDetails(fields, attrs)
		view["needs_details"] = !asset.ArchivedAt.Valid && len(missing) > 0

		// What a permanent delete would change, so the confirmation names real
		// numbers. The server counts again at delete time, so these are for
		// the dialog rather than the decision.
		impactRow, err := q.AssetDeleteImpact(r.Context(), dbgen.AssetDeleteImpactParams{
			HouseholdID: id, ParentID: &assetID,
		})
		if err != nil {
			return nil, 0, err
		}

		out := map[string]any{
			"asset":           view,
			"asset_type":      assetTypeView(assetType),
			"missing_details": missing,
			"ancestors":       ancestors,
			"meters":          meters,
			"latest_readings": readings,
			"attachments":     attachmentViews(attachments),
			"children":        children,
			"tasks":           related,
			"delete_impact": map[string]any{
				"children":    impactRow.Children,
				"tasks":       impactRow.Tasks,
				"meters":      impactRow.Meters,
				"readings":    impactRow.Readings,
				"attachments": impactRow.Attachments,
			},
		}
		return out, http.StatusOK, nil
	})
}

// assetTypeBody is the writable shape of an asset type.
type assetTypeBody struct {
	Name   string                   `json:"name"`
	Fields []service.AssetTypeField `json:"fields"`
}

// assetTypeView decodes the stored field list so a client receives structured
// fields rather than a JSON string it has to parse a second time.
func assetTypeView(t dbgen.AssetType) map[string]any {
	fields := []service.AssetTypeField{}
	if len(t.Fields) > 0 {
		_ = json.Unmarshal(t.Fields, &fields)
	}
	// Unmarshalling a stored null leaves the slice nil, which would send the
	// client null where it expects an array.
	if fields == nil {
		fields = []service.AssetTypeField{}
	}
	return map[string]any{
		"id":                       t.ID,
		"name":                     t.Name,
		"fields":                   fields,
		"catalog_slug":             t.CatalogSlug,
		"catalog_revision":         t.CatalogRevision,
		"catalog_update_available": service.AssetTypeCatalogUpdateAvailable(t.CatalogSlug, t.CatalogRevision),
	}
}

func (s *Server) handleListAssetTypes(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListAssetTypes(r.Context(), id)
		if err != nil {
			return nil, 0, err
		}
		out := make([]map[string]any, 0, len(rows))
		for _, t := range rows {
			out = append(out, assetTypeView(t))
		}
		return out, http.StatusOK, nil
	})
}

// Asset types are a shared definition: one member's edit changes every other
// member's forms, so writing them is an admin action.
func (s *Server) handleCreateAssetType(w http.ResponseWriter, r *http.Request) {
	var body assetTypeBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	at, err := s.assets.CreateAssetType(r.Context(), householdID, body.Name, body.Fields)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, assetTypeView(at))
}

func (s *Server) handleUpdateAssetType(w http.ResponseWriter, r *http.Request) {
	typeID, err := uuid.Parse(chiURLParam(r, "assetTypeID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body assetTypeBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	at, err := s.assets.UpdateAssetType(r.Context(), householdID, typeID, body.Name, body.Fields)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, assetTypeView(at))
}

func (s *Server) handleDeleteAssetType(w http.ResponseWriter, r *http.Request) {
	typeID, err := uuid.Parse(chiURLParam(r, "assetTypeID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	use, err := s.assets.DeleteAssetType(r.Context(), householdID, typeID)
	if errors.Is(err, service.ErrAssetTypeInUse) {
		message := fmt.Sprintf("%d assets still use this type. Move them to another type first.", use.Assets)
		if use.Assets == 1 {
			message = "1 asset still uses this type. Move it to another type first."
		}
		if use.Last {
			message = "This is the household's only asset type, and every asset needs one."
		}
		writeJSONError(w, http.StatusConflict, "asset_type_in_use", "", message,
			map[string]any{"assets": use.Assets, "last": use.Last})
		return
	}
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListAssetTypeCatalog(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	items, err := s.assets.ListAssetTypeCatalog(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleInstallAssetTypeCatalogEntry(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	at, created, err := s.assets.InstallAssetTypeCatalogEntry(
		r.Context(), householdID, chiURLParam(r, "catalogSlug"), body.Name,
	)
	if errors.Is(err, service.ErrAssetTypeCatalogNameConflict) {
		writeJSONError(w, http.StatusConflict, "asset_type_name_conflict", "name",
			"An asset type already uses that name.", nil)
		return
	}
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, assetTypeView(at))
}

func (s *Server) handlePreviewAssetTypeCatalogUpdate(w http.ResponseWriter, r *http.Request) {
	typeID, err := uuid.Parse(chiURLParam(r, "assetTypeID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	preview, err := s.assets.PreviewAssetTypeCatalogUpdate(r.Context(), householdID, typeID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleApplyAssetTypeCatalogUpdate(w http.ResponseWriter, r *http.Request) {
	typeID, err := uuid.Parse(chiURLParam(r, "assetTypeID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body struct {
		Revision int32 `json:"revision"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleAdmin)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	at, err := s.assets.ApplyAssetTypeCatalogUpdate(r.Context(), householdID, typeID, body.Revision)
	if errors.Is(err, service.ErrAssetTypeCatalogConflict) {
		writeJSONError(w, http.StatusConflict, "catalog_update_conflict", "revision",
			"That catalog update is not available.", nil)
		return
	}
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, assetTypeView(at))
}

func (s *Server) handleUpdateMeter(w http.ResponseWriter, r *http.Request) {
	meterID, err := uuid.Parse(chiURLParam(r, "meterID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body struct {
		Name       string `json:"name"`
		Unit       string `json:"unit"`
		Cumulative *bool  `json:"cumulative"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	cumulative := true
	if body.Cumulative != nil {
		cumulative = *body.Cumulative
	}
	meter, err := s.assets.UpdateMeter(r.Context(), householdID, meterID, body.Name, body.Unit, cumulative)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, meter)
}

func (s *Server) handleDeleteMeter(w http.ResponseWriter, r *http.Request) {
	meterID, err := uuid.Parse(chiURLParam(r, "meterID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.assets.DeleteMeter(r.Context(), householdID, meterID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListMeterReadings(w http.ResponseWriter, r *http.Request) {
	meterID, err := uuid.Parse(chiURLParam(r, "meterID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	// The query takes a window and a row cap, so both need a value: left at
	// their zero values it asks for LIMIT 0 since the epoch and returns
	// nothing at all.
	since := s.clock.Now().AddDate(-5, 0, 0)
	if raw := r.URL.Query().Get("days"); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 1 || days > 3650 {
			writeError(w, r, s.log, badRequest("days must be between 1 and 3650"))
			return
		}
		since = s.clock.Now().AddDate(0, 0, -days)
	}

	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListMeterReadings(r.Context(), dbgen.ListMeterReadingsParams{
			HouseholdID: id,
			MeterID:     meterID,
			Since:       pgtype.Timestamptz{Time: since, Valid: true},
			MaxRows:     500,
		})
		if err != nil {
			return nil, 0, err
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, map[string]any{
				"id":          row.ID,
				"value":       service.NumericFloat(row.Value),
				"observed_at": row.ObservedAt.Time,
				"source":      row.Source,
				"note":        row.Note,
			})
		}
		return out, http.StatusOK, nil
	})
}

// removeFiles is the hook the asset service calls inside its delete
// transaction. Nil when the job package is not wired, which only happens in
// tests that never delete an asset with attachments.
func (s *Server) removeFiles(
	ctx context.Context, tx pgx.Tx, householdID uuid.UUID, storageKeys []string,
) error {
	if s.attachmentJobs == nil {
		return nil
	}
	return s.attachmentJobs.EnqueueRemoval(ctx, tx, householdID, storageKeys)
}
