package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

type AssetTypeFamily string

const (
	AssetTypeFamilyCore        AssetTypeFamily = "Core"
	AssetTypeFamilyProperty    AssetTypeFamily = "Property"
	AssetTypeFamilyVehicles    AssetTypeFamily = "Vehicles"
	AssetTypeFamilyAppliances  AssetTypeFamily = "Appliances"
	AssetTypeFamilyHomeSystems AssetTypeFamily = "Home systems"
	AssetTypeFamilyEquipment   AssetTypeFamily = "Equipment"
	AssetTypeFamilySafety      AssetTypeFamily = "Safety"
	AssetTypeFamilyComponents  AssetTypeFamily = "Components"
	AssetTypeFamilyPets        AssetTypeFamily = "Pets"
)

var assetTypeFamilies = map[AssetTypeFamily]struct{}{
	AssetTypeFamilyCore: {}, AssetTypeFamilyProperty: {}, AssetTypeFamilyVehicles: {},
	AssetTypeFamilyAppliances: {}, AssetTypeFamilyHomeSystems: {}, AssetTypeFamilyEquipment: {},
	AssetTypeFamilySafety: {}, AssetTypeFamilyComponents: {}, AssetTypeFamilyPets: {},
}

type AssetTypeCatalogEntry struct {
	Slug     string           `json:"slug"`
	Revision int32            `json:"revision"`
	Family   AssetTypeFamily  `json:"family"`
	Name     string           `json:"name"`
	Fields   []AssetTypeField `json:"fields"`
}

type AssetTypeCatalogItem struct {
	AssetTypeCatalogEntry
	InstalledAssetTypeID *uuid.UUID `json:"installed_asset_type_id"`
	InstalledRevision    *int32     `json:"installed_revision"`
}

type AssetTypeCatalogFieldChange struct {
	Kind   string          `json:"kind"`
	Key    string          `json:"key"`
	Before *AssetTypeField `json:"before,omitempty"`
	After  *AssetTypeField `json:"after,omitempty"`
}

type AssetTypeCatalogUpdatePreview struct {
	Available          bool                          `json:"available"`
	InstalledRevision  *int32                        `json:"installed_revision"`
	TargetRevision     *int32                        `json:"target_revision"`
	Changes            []AssetTypeCatalogFieldChange `json:"changes"`
	AffectedAssetCount int                           `json:"affected_asset_count"`
	FormerValueCount   int                           `json:"former_value_count"`
	InvalidValueCount  int                           `json:"invalid_value_count"`
	CountsCapped       bool                          `json:"counts_capped"`
}

var ErrAssetTypeCatalogConflict = errors.New("the catalog entry cannot be applied")
var ErrAssetTypeCatalogNameConflict = errors.New("an asset type already uses that name")

var measurementFieldKeys = map[string]struct{}{
	"floor_area": {}, "lot_size": {}, "pool_volume": {}, "tub_volume": {},
	"warranty_distance": {}, "engine_size": {}, "front_tire_size": {},
	"rear_tire_size": {}, "tire_size": {}, "battery_capacity": {},
	"frame_size": {}, "wheel_size": {}, "storage_volume": {},
	"thermal_output": {}, "water_tank_volume": {}, "flow_rate": {},
	"grain_capacity": {}, "rated_flow": {}, "pump_depth": {},
	"septic_tank_volume": {}, "deck_width": {}, "generator_output": {},
	"motor_rating": {}, "rated_pressure": {},
}

var assetTypeCatalogEntries = buildAssetTypeCatalog()

var DefaultAssetTypes = coreCatalogEntries(assetTypeCatalogEntries)

func AssetTypeCatalog() []AssetTypeCatalogEntry {
	return cloneCatalogEntries(assetTypeCatalogEntries)
}

func AssetTypeCatalogEntryBySlug(slug string) (AssetTypeCatalogEntry, bool) {
	for _, entry := range assetTypeCatalogEntries {
		if entry.Slug == slug {
			return cloneCatalogEntry(entry), true
		}
	}
	return AssetTypeCatalogEntry{}, false
}

func AssetTypeCatalogUpdateAvailable(slug *string, revision *int32) bool {
	if slug == nil || revision == nil {
		return false
	}
	entry, ok := AssetTypeCatalogEntryBySlug(*slug)
	return ok && entry.Revision > *revision
}

func (a *Assets) ListAssetTypeCatalog(ctx context.Context, householdID uuid.UUID) ([]AssetTypeCatalogItem, error) {
	var rows []dbgen.AssetType
	err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		var err error
		rows, err = dbgen.New(tx).ListAssetTypes(ctx, householdID)
		return err
	})
	if err != nil {
		return nil, err
	}

	installed := make(map[string]dbgen.AssetType, len(rows))
	for _, row := range rows {
		if row.CatalogSlug != nil {
			installed[*row.CatalogSlug] = row
		}
	}

	entries := AssetTypeCatalog()
	out := make([]AssetTypeCatalogItem, 0, len(entries))
	for _, item := range entries {
		view := AssetTypeCatalogItem{AssetTypeCatalogEntry: item}
		if row, ok := installed[item.Slug]; ok {
			id := row.ID
			view.InstalledAssetTypeID = &id
			view.InstalledRevision = row.CatalogRevision
		}
		out = append(out, view)
	}
	return out, nil
}

func (a *Assets) InstallAssetTypeCatalogEntry(
	ctx context.Context, householdID uuid.UUID, slug string, requestedName *string,
) (dbgen.AssetType, bool, error) {
	item, ok := AssetTypeCatalogEntryBySlug(slug)
	if !ok {
		return dbgen.AssetType{}, false, ErrNotFound
	}
	name := item.Name
	if requestedName != nil {
		var err error
		name, err = requiredText(*requestedName, "name", 100)
		if err != nil {
			return dbgen.AssetType{}, false, err
		}
	}
	fields, err := validateFields(item.Fields)
	if err != nil {
		return dbgen.AssetType{}, false, err
	}

	var out dbgen.AssetType
	created := false
	err = a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		slugValue := item.Slug
		existing, err := q.GetAssetTypeByCatalogSlug(ctx, dbgen.GetAssetTypeByCatalogSlugParams{
			HouseholdID: householdID, CatalogSlug: &slugValue,
		})
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		revision := item.Revision
		out, err = q.InstallAssetTypeCatalogEntry(ctx, dbgen.InstallAssetTypeCatalogEntryParams{
			HouseholdID: householdID, Name: name, Fields: fields,
			CatalogSlug: &slugValue, CatalogRevision: &revision,
		})
		if err == nil {
			created = true
			return nil
		}
		if errors.Is(err, pgx.ErrNoRows) {
			out, err = q.GetAssetTypeByCatalogSlug(ctx, dbgen.GetAssetTypeByCatalogSlugParams{
				HouseholdID: householdID, CatalogSlug: &slugValue,
			})
			return err
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			return err
		}
		switch pgErr.ConstraintName {
		case "asset_types_household_name_key":
			return ErrAssetTypeCatalogNameConflict
		default:
			return err
		}
	})
	return out, created, err
}

const assetTypeCatalogPreviewLimit = 500

func (a *Assets) PreviewAssetTypeCatalogUpdate(
	ctx context.Context, householdID, typeID uuid.UUID,
) (AssetTypeCatalogUpdatePreview, error) {
	preview := AssetTypeCatalogUpdatePreview{Changes: []AssetTypeCatalogFieldChange{}}
	err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		row, err := q.GetAssetType(ctx, dbgen.GetAssetTypeParams{HouseholdID: householdID, ID: typeID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		preview.InstalledRevision = row.CatalogRevision
		if !AssetTypeCatalogUpdateAvailable(row.CatalogSlug, row.CatalogRevision) {
			return nil
		}

		item, _ := AssetTypeCatalogEntryBySlug(*row.CatalogSlug)
		target := item.Revision
		preview.Available = true
		preview.TargetRevision = &target
		before, err := decodeFields(row.Fields)
		if err != nil {
			return err
		}
		preview.Changes = catalogFieldChanges(before, item.Fields)

		attributes, err := q.ListAssetAttributesOfType(ctx, dbgen.ListAssetAttributesOfTypeParams{
			HouseholdID: householdID, AssetTypeID: typeID, Limit: assetTypeCatalogPreviewLimit + 1,
		})
		if err != nil {
			return err
		}
		if len(attributes) > assetTypeCatalogPreviewLimit {
			preview.CountsCapped = true
			attributes = attributes[:assetTypeCatalogPreviewLimit]
		}
		countCatalogUpdateEffects(&preview, before, item.Fields, attributes)
		return nil
	})
	return preview, err
}

func (a *Assets) ApplyAssetTypeCatalogUpdate(
	ctx context.Context, householdID, typeID uuid.UUID, requestedRevision int32,
) (dbgen.AssetType, error) {
	var out dbgen.AssetType
	err := a.db.InHousehold(ctx, []string{householdID.String()}, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		row, err := q.GetAssetType(ctx, dbgen.GetAssetTypeParams{HouseholdID: householdID, ID: typeID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !AssetTypeCatalogUpdateAvailable(row.CatalogSlug, row.CatalogRevision) {
			return ErrAssetTypeCatalogConflict
		}
		item, _ := AssetTypeCatalogEntryBySlug(*row.CatalogSlug)
		if requestedRevision != item.Revision {
			return ErrAssetTypeCatalogConflict
		}
		fields, err := validateFields(item.Fields)
		if err != nil {
			return err
		}
		target := item.Revision
		out, err = q.ApplyAssetTypeCatalogDefinition(ctx, dbgen.ApplyAssetTypeCatalogDefinitionParams{
			Fields: fields, TargetRevision: &target, HouseholdID: householdID,
			ID: typeID, InstalledRevision: row.CatalogRevision,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssetTypeCatalogConflict
		}
		return err
	})
	return out, err
}

func catalogFieldChanges(before, after []AssetTypeField) []AssetTypeCatalogFieldChange {
	beforeByKey := make(map[string]AssetTypeField, len(before))
	afterByKey := make(map[string]AssetTypeField, len(after))
	for _, field := range before {
		beforeByKey[field.Key] = field
	}
	for _, field := range after {
		afterByKey[field.Key] = field
	}

	changes := []AssetTypeCatalogFieldChange{}
	for _, field := range before {
		next, exists := afterByKey[field.Key]
		if !exists {
			removed := field
			changes = append(changes, AssetTypeCatalogFieldChange{Kind: "removed", Key: field.Key, Before: &removed})
			continue
		}
		if !sameAssetTypeField(field, next) {
			oldCopy, newCopy := field, next
			changes = append(changes, AssetTypeCatalogFieldChange{
				Kind: "changed", Key: field.Key, Before: &oldCopy, After: &newCopy,
			})
		}
	}
	for _, field := range after {
		if _, exists := beforeByKey[field.Key]; exists {
			continue
		}
		added := field
		changes = append(changes, AssetTypeCatalogFieldChange{Kind: "added", Key: field.Key, After: &added})
	}
	return changes
}

func sameAssetTypeField(a, b AssetTypeField) bool {
	return a.Key == b.Key && a.Label == b.Label && a.Type == b.Type &&
		a.Required == b.Required && a.Hint == b.Hint && slices.Equal(a.Options, b.Options)
}

func countCatalogUpdateEffects(
	preview *AssetTypeCatalogUpdatePreview,
	before, after []AssetTypeField,
	encodedAttributes [][]byte,
) {
	beforeKeys := make(map[string]struct{}, len(before))
	afterByKey := make(map[string]AssetTypeField, len(after))
	for _, field := range before {
		beforeKeys[field.Key] = struct{}{}
	}
	for _, field := range after {
		afterByKey[field.Key] = field
	}

	for _, raw := range encodedAttributes {
		attributes, err := decodeAttributes(raw)
		if err != nil {
			continue
		}
		affected := false
		for key, value := range attributes {
			if _, wasActive := beforeKeys[key]; wasActive {
				if _, staysActive := afterByKey[key]; !staysActive && present(value) {
					preview.FormerValueCount++
					affected = true
					continue
				}
			}
			if field, active := afterByKey[key]; active && value != nil && present(value) {
				if validateValue(field, value) != nil {
					preview.InvalidValueCount++
					affected = true
				}
			}
		}
		if affected {
			preview.AffectedAssetCount++
		}
	}
}

func cloneCatalogEntries(entries []AssetTypeCatalogEntry) []AssetTypeCatalogEntry {
	out := make([]AssetTypeCatalogEntry, len(entries))
	for i, entry := range entries {
		out[i] = cloneCatalogEntry(entry)
	}
	return out
}

func coreCatalogEntries(entries []AssetTypeCatalogEntry) []AssetTypeCatalogEntry {
	var out []AssetTypeCatalogEntry
	for _, entry := range entries {
		if !strings.Contains(entry.Slug, ".") {
			out = append(out, cloneCatalogEntry(entry))
		}
	}
	return out
}

func cloneCatalogEntry(entry AssetTypeCatalogEntry) AssetTypeCatalogEntry {
	entry.Fields = slices.Clone(entry.Fields)
	for i := range entry.Fields {
		entry.Fields[i].Options = slices.Clone(entry.Fields[i].Options)
	}
	return entry
}

func combineFields(parts ...[]AssetTypeField) []AssetTypeField {
	var out []AssetTypeField
	for _, part := range parts {
		for _, field := range part {
			field.Options = slices.Clone(field.Options)
			out = append(out, field)
		}
	}
	return out
}

func textField(key, label string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldText}
}

func textFieldWithHint(key, label, hint string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldText, Hint: hint}
}

func numberField(key, label string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldNumber}
}

func dateField(key, label string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldDate}
}

func boolField(key, label string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldBool}
}

func selectField(key, label string, options ...string) AssetTypeField {
	return AssetTypeField{Key: key, Label: label, Type: FieldSelect, Options: options}
}

func measurementField(key, label, examples string) AssetTypeField {
	return textFieldWithHint(key, label, "Include the unit, for example "+examples)
}

func equipmentIdentityFields() []AssetTypeField {
	return []AssetTypeField{
		textField("brand", "Brand"),
		textField("model_number", "Model number"),
		textField("serial_number", "Serial number"),
		dateField("purchased_on", "Purchased"),
		dateField("warranty_ends", "Warranty ends"),
	}
}

func installedEquipmentFields() []AssetTypeField {
	return combineFields(equipmentIdentityFields(), []AssetTypeField{
		dateField("installed_on", "Installed"),
		textField("installer", "Installed by"),
	})
}

func roadVehicleFields() []AssetTypeField {
	return []AssetTypeField{
		textField("make", "Make"),
		textField("model", "Model"),
		textField("trim", "Trim"),
		numberField("model_year", "Year"),
		textFieldWithHint("vin", "VIN", "17 characters, on the dashboard or door jamb"),
		textField("plate", "License plate"),
		dateField("purchased_on", "Purchased"),
		dateField("warranty_ends", "Warranty ends"),
		measurementField("warranty_distance", "Warranty distance", "36,000 mi or 60,000 km"),
	}
}

func buildingIdentityFields() []AssetTypeField {
	return []AssetTypeField{
		{Key: "address", Label: "Address", Type: FieldAddress},
		numberField("year_built", "Year built"),
		measurementField("floor_area", "Floor area", "2,100 sq ft or 195 m²"),
		textField("roof_type", "Roof type"),
		dateField("roof_replaced", "Roof replaced"),
	}
}

func datedAlarmFields() []AssetTypeField {
	return []AssetTypeField{
		textField("brand", "Brand"),
		textField("model_number", "Model number"),
		textField("serial_number", "Serial number"),
		dateField("manufactured_on", "Manufactured"),
		dateField("replace_by", "Replace by"),
	}
}

func entry(slug string, family AssetTypeFamily, name string, fields []AssetTypeField) AssetTypeCatalogEntry {
	return AssetTypeCatalogEntry{Slug: slug, Revision: 1, Family: family, Name: name, Fields: fields}
}

func revisedEntry(slug string, revision int32, family AssetTypeFamily, name string, fields []AssetTypeField) AssetTypeCatalogEntry {
	return AssetTypeCatalogEntry{Slug: slug, Revision: revision, Family: family, Name: name, Fields: fields}
}

func buildAssetTypeCatalog() []AssetTypeCatalogEntry {
	powerSources := []string{"Battery", "Hardwired", "Hardwired with battery backup"}
	sanitizers := []string{"Chlorine", "Bromine", "Salt water", "Mineral", "Other"}

	return []AssetTypeCatalogEntry{
		entry("general", AssetTypeFamilyCore, "General", nil),
		entry("building", AssetTypeFamilyProperty, "Building", buildingIdentityFields()),
		entry("vehicle", AssetTypeFamilyVehicles, "Vehicle", []AssetTypeField{
			textField("make", "Make"), textField("model", "Model"), textField("trim", "Trim"),
			numberField("model_year", "Year"), dateField("purchased_on", "Purchased"),
			dateField("warranty_ends", "Warranty ends"),
		}),
		entry("appliance", AssetTypeFamilyAppliances, "Appliance", equipmentIdentityFields()),
		entry("hvac", AssetTypeFamilyHomeSystems, "HVAC", []AssetTypeField{
			textField("brand", "Brand"), textField("model_number", "Model number"),
			textField("serial_number", "Serial number"), dateField("installed_on", "Installed"),
			textField("installer", "Installed by"),
		}),
		entry("pet", AssetTypeFamilyPets, "Pet", []AssetTypeField{
			textField("species", "Species"), textField("breed", "Breed"),
			dateField("born_on", "Date of birth"), textField("microchip", "Microchip number"),
			textField("vet", "Veterinary practice"), boolField("insured", "Insured"),
		}),

		entry("property.home", AssetTypeFamilyProperty, "Home", combineFields(buildingIdentityFields(), []AssetTypeField{
			measurementField("lot_size", "Lot size", "0.31 acres or 0.13 ha"),
			numberField("bedrooms", "Bedrooms"),
			{Key: "bathrooms", Label: "Bathrooms", Type: FieldNumber, Hint: "Halves count, so 2.5 is fine"},
			numberField("stories", "Stories"),
			selectField("water_source", "Water", "Municipal", "Well", "Shared well", "Cistern"),
			selectField("sewer_type", "Sewer", "Municipal sewer", "Septic", "Cesspool", "Lagoon"),
			dateField("purchased_on", "Purchased"),
			textFieldWithHint("purchase_price", "Purchase price", "Include the currency, for example USD 350,000"),
			textFieldWithHint("parcel_number", "Parcel number", "APN, from the tax bill"),
			textField("insurer", "Insurer"), textField("policy_number", "Policy number"),
		})),
		entry("property.outbuilding", AssetTypeFamilyProperty, "Outbuilding", buildingIdentityFields()),
		entry("property.pool", AssetTypeFamilyProperty, "Pool", combineFields(installedEquipmentFields(), []AssetTypeField{
			measurementField("pool_volume", "Pool volume", "15,000 gal or 57,000 L"),
			selectField("sanitizer_type", "Sanitizer type", sanitizers...),
			selectField("surface_material", "Surface material", "Concrete", "Fiberglass", "Vinyl liner", "Tile", "Other"),
		})),
		entry("property.hot_tub", AssetTypeFamilyProperty, "Hot tub", combineFields(installedEquipmentFields(), []AssetTypeField{
			measurementField("tub_volume", "Tub volume", "400 gal or 1,500 L"),
			selectField("sanitizer_type", "Sanitizer type", sanitizers...),
		})),

		entry("vehicle.combustion", AssetTypeFamilyVehicles, "Gas or diesel vehicle", combineFields(roadVehicleFields(), []AssetTypeField{
			textFieldWithHint("fuel_type", "Fuel type", "For example gasoline, diesel, or flex fuel"),
			measurementField("engine_size", "Engine size", "2.0 L or 350 cu in"),
			textFieldWithHint("oil_type", "Oil type", "For example 0W-20 full synthetic"),
			measurementField("front_tire_size", "Front tire size", "225/45R17"),
			measurementField("rear_tire_size", "Rear tire size", "225/45R17"),
		})),
		entry("vehicle.electric", AssetTypeFamilyVehicles, "Electric vehicle", combineFields(roadVehicleFields(), []AssetTypeField{
			measurementField("battery_capacity", "Battery capacity", "75 kWh"),
			textField("charge_connector", "Charge connector"),
			measurementField("front_tire_size", "Front tire size", "225/45R17"),
			measurementField("rear_tire_size", "Rear tire size", "225/45R17"),
		})),
		entry("vehicle.motorcycle", AssetTypeFamilyVehicles, "Motorcycle", combineFields(roadVehicleFields(), []AssetTypeField{
			measurementField("engine_size", "Engine size", "900 cc"),
			textFieldWithHint("oil_type", "Oil type", "For example 10W-40 synthetic"),
			selectField("final_drive", "Final drive", "Chain", "Belt", "Shaft"),
			measurementField("front_tire_size", "Front tire size", "120/70ZR17"),
			measurementField("rear_tire_size", "Rear tire size", "180/55ZR17"),
		})),
		entry("vehicle.motorhome", AssetTypeFamilyVehicles, "Motorhome", combineFields(roadVehicleFields(), []AssetTypeField{
			textFieldWithHint("fuel_type", "Fuel type", "For example gasoline or diesel"),
			measurementField("engine_size", "Engine size", "6.7 L"),
			textField("oil_type", "Oil type"),
			measurementField("front_tire_size", "Front tire size", "235/80R22.5"),
			measurementField("rear_tire_size", "Rear tire size", "235/80R22.5"),
		})),
		entry("vehicle.trailer", AssetTypeFamilyVehicles, "Trailer", []AssetTypeField{
			textField("make", "Make"), textField("model", "Model"), numberField("model_year", "Year"),
			textField("vin", "VIN"), textField("plate", "License plate"), dateField("purchased_on", "Purchased"),
			dateField("warranty_ends", "Warranty ends"), numberField("axle_count", "Axle count"),
			measurementField("tire_size", "Tire size", "ST205/75R15"),
		}),
		entry("vehicle.bicycle", AssetTypeFamilyVehicles, "Bicycle", []AssetTypeField{
			textField("make", "Make"), textField("model", "Model"), numberField("model_year", "Year"),
			textField("serial_number", "Serial number"), measurementField("frame_size", "Frame size", "54 cm"),
			measurementField("wheel_size", "Wheel size", "700c or 29 in"),
			measurementField("tire_size", "Tire size", "700x32c or 29x2.4 in"),
		}),

		entry("appliance.refrigerator", AssetTypeFamilyAppliances, "Refrigerator", combineFields(equipmentIdentityFields(), []AssetTypeField{
			measurementField("storage_volume", "Storage volume", "25 cu ft or 708 L"),
		})),
		entry("appliance.freezer", AssetTypeFamilyAppliances, "Freezer", combineFields(equipmentIdentityFields(), []AssetTypeField{
			measurementField("storage_volume", "Storage volume", "15 cu ft or 425 L"),
		})),
		entry("appliance.dishwasher", AssetTypeFamilyAppliances, "Dishwasher", installedEquipmentFields()),
		entry("appliance.washing_machine", AssetTypeFamilyAppliances, "Washing machine", equipmentIdentityFields()),
		entry("appliance.clothes_dryer", AssetTypeFamilyAppliances, "Clothes dryer", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textFieldWithHint("energy_source", "Energy source", "For example electricity or natural gas"),
		})),
		entry("appliance.range_oven", AssetTypeFamilyAppliances, "Range or oven", combineFields(installedEquipmentFields(), []AssetTypeField{
			textFieldWithHint("energy_source", "Energy source", "For example electricity, natural gas, or propane"),
		})),

		entry("system.furnace", AssetTypeFamilyHomeSystems, "Furnace", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"),
		})),
		entry("system.boiler", AssetTypeFamilyHomeSystems, "Boiler", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"),
		})),
		entry("system.heat_pump", AssetTypeFamilyHomeSystems, "Heat pump", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("refrigerant", "Refrigerant"), measurementField("thermal_output", "Thermal output", "36,000 BTU/h or 10.5 kW"),
		})),
		entry("system.air_conditioner", AssetTypeFamilyHomeSystems, "Air conditioner", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("refrigerant", "Refrigerant"), measurementField("thermal_output", "Thermal output", "36,000 BTU/h or 10.5 kW"),
		})),
		entry("system.mini_split", AssetTypeFamilyHomeSystems, "Mini split", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("refrigerant", "Refrigerant"), measurementField("thermal_output", "Thermal output", "18,000 BTU/h or 5.3 kW"),
		})),
		entry("system.air_handler", AssetTypeFamilyHomeSystems, "Air handler", installedEquipmentFields()),
		entry("system.tank_water_heater", AssetTypeFamilyHomeSystems, "Tank water heater", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("energy_source", "Energy source"), measurementField("water_tank_volume", "Tank volume", "50 gal or 190 L"),
		})),
		entry("system.tankless_water_heater", AssetTypeFamilyHomeSystems, "Tankless water heater", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("energy_source", "Energy source"), measurementField("flow_rate", "Flow rate", "9 gal/min or 34 L/min"),
		})),
		entry("system.water_softener", AssetTypeFamilyHomeSystems, "Water softener", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("salt_type", "Salt type"), measurementField("grain_capacity", "Grain capacity", "32,000 grains"),
		})),
		entry("system.sump_pump", AssetTypeFamilyHomeSystems, "Sump pump", combineFields(installedEquipmentFields(), []AssetTypeField{
			measurementField("rated_flow", "Rated flow", "2,500 gal/h or 9,500 L/h"), textField("backup_type", "Backup type"),
		})),
		entry("system.well_pump", AssetTypeFamilyHomeSystems, "Well pump", combineFields(installedEquipmentFields(), []AssetTypeField{
			measurementField("rated_flow", "Rated flow", "10 gal/min or 38 L/min"), measurementField("pump_depth", "Pump depth", "150 ft or 46 m"),
		})),
		entry("system.septic_system", AssetTypeFamilyHomeSystems, "Septic system", combineFields(installedEquipmentFields(), []AssetTypeField{
			measurementField("septic_tank_volume", "Tank volume", "1,000 gal or 3,800 L"),
		})),
		entry("system.water_treatment", AssetTypeFamilyHomeSystems, "Water treatment", combineFields(installedEquipmentFields(), []AssetTypeField{
			textField("treatment_type", "Treatment type"),
		})),

		entry("equipment.lawn_mower", AssetTypeFamilyEquipment, "Lawn mower", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"), textField("engine_model", "Engine model"), textField("oil_type", "Oil type"),
			measurementField("deck_width", "Deck width", "21 in or 53 cm"),
		})),
		entry("equipment.generator", AssetTypeFamilyEquipment, "Generator", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"), measurementField("generator_output", "Generator output", "7,500 W"),
			textField("engine_model", "Engine model"), textField("oil_type", "Oil type"),
		})),
		entry("equipment.garage_door_opener", AssetTypeFamilyEquipment, "Garage door opener", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textField("drive_type", "Drive type"), measurementField("motor_rating", "Motor rating", "1/2 hp or 370 W"),
		})),
		entry("equipment.pressure_washer", AssetTypeFamilyEquipment, "Pressure washer", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"), textField("engine_model", "Engine model"), textField("oil_type", "Oil type"),
			measurementField("rated_pressure", "Rated pressure", "3,000 psi or 207 bar"),
		})),
		entry("equipment.snow_blower", AssetTypeFamilyEquipment, "Snow blower", combineFields(equipmentIdentityFields(), []AssetTypeField{
			textField("fuel_type", "Fuel type"), textField("engine_model", "Engine model"), textField("oil_type", "Oil type"),
			numberField("stage_count", "Stage count"),
		})),

		entry("safety.smoke_alarm", AssetTypeFamilySafety, "Smoke alarm", combineFields(datedAlarmFields(), []AssetTypeField{
			selectField("power_source", "Power source", powerSources...), textField("battery_type", "Battery type"),
		})),
		entry("safety.carbon_monoxide_alarm", AssetTypeFamilySafety, "Carbon monoxide alarm", combineFields(datedAlarmFields(), []AssetTypeField{
			selectField("power_source", "Power source", powerSources...), textField("battery_type", "Battery type"),
		})),
		entry("safety.fire_extinguisher", AssetTypeFamilySafety, "Fire extinguisher", []AssetTypeField{
			textField("brand", "Brand"), textField("model_number", "Model number"), textField("serial_number", "Serial number"),
			dateField("manufactured_on", "Manufactured"), textField("fire_rating", "Fire rating"), dateField("replace_by", "Replace by"),
		}),

		revisedEntry("component.filter", 2, AssetTypeFamilyComponents, "Filter", []AssetTypeField{
			textField("brand", "Brand"), textField("model_number", "Model number"), textField("part_number", "Part number"),
			textFieldWithHint("filter_size", "Filter size", "Include dimensions, for example 20x25x1 in"),
			textFieldWithHint("filter_rating", "Filter rating", "For example MERV 11, HEPA, or 5 micron"),
		}),
	}
}

var catalogSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z][a-z0-9_]*)?$`)

func validateAssetTypeCatalog(entries []AssetTypeCatalogEntry) error {
	seenSlugs := make(map[string]struct{}, len(entries))
	seenNames := make(map[string]struct{}, len(entries))
	shared := make(map[string]AssetTypeField)
	core := map[string]bool{
		"general": false, "building": false, "vehicle": false,
		"appliance": false, "hvac": false, "pet": false,
	}

	for _, item := range entries {
		if !catalogSlugPattern.MatchString(item.Slug) {
			return fmt.Errorf("catalog slug %q is invalid", item.Slug)
		}
		if _, exists := seenSlugs[item.Slug]; exists {
			return fmt.Errorf("catalog slug %q is used twice", item.Slug)
		}
		seenSlugs[item.Slug] = struct{}{}
		if item.Revision <= 0 {
			return fmt.Errorf("catalog entry %q has a non-positive revision", item.Slug)
		}
		if _, ok := assetTypeFamilies[item.Family]; !ok {
			return fmt.Errorf("catalog entry %q has unknown family %q", item.Slug, item.Family)
		}
		name := strings.ToLower(strings.TrimSpace(item.Name))
		if name == "" {
			return fmt.Errorf("catalog entry %q has no name", item.Slug)
		}
		if _, exists := seenNames[name]; exists {
			return fmt.Errorf("catalog name %q is used twice", item.Name)
		}
		seenNames[name] = struct{}{}
		if _, err := validateFields(item.Fields); err != nil {
			return fmt.Errorf("catalog entry %q: %w", item.Slug, err)
		}
		if _, isCore := core[item.Slug]; isCore {
			core[item.Slug] = true
		} else if !strings.Contains(item.Slug, ".") {
			return fmt.Errorf("catalog entry %q has no group prefix", item.Slug)
		}

		for _, field := range item.Fields {
			if field.Required {
				return fmt.Errorf("catalog field %q on %q is required", field.Key, item.Slug)
			}
			if _, measured := measurementFieldKeys[field.Key]; measured {
				if field.Type != FieldText || !strings.Contains(strings.ToLower(field.Hint), "unit") {
					return fmt.Errorf("measurement field %q must be Text and name its unit", field.Key)
				}
			}
			before, exists := shared[field.Key]
			if !exists {
				shared[field.Key] = field
				continue
			}
			if before.Type != field.Type {
				return fmt.Errorf("catalog field %q uses both %q and %q", field.Key, before.Type, field.Type)
			}
			if field.Type == FieldSelect && !slices.Equal(before.Options, field.Options) {
				return fmt.Errorf("catalog Select field %q has different options", field.Key)
			}
		}
	}

	for slug, found := range core {
		if !found {
			return fmt.Errorf("core catalog entry %q is missing", slug)
		}
	}
	return nil
}
