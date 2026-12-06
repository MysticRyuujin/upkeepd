package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAssetTypeCatalogDefinitions(t *testing.T) {
	if err := validateAssetTypeCatalog(assetTypeCatalogEntries); err != nil {
		t.Fatalf("catalog is invalid: %v", err)
	}

	appliance, ok := AssetTypeCatalogEntryBySlug("appliance")
	if !ok {
		t.Fatal("core Appliance is missing")
	}
	for _, field := range appliance.Fields {
		if field.Key == "filter_size" || field.Key == "manual_url" || field.Key == "installer" {
			t.Errorf("core Appliance has unrelated field %q", field.Key)
		}
	}

	vehicle, ok := AssetTypeCatalogEntryBySlug("vehicle")
	if !ok {
		t.Fatal("core Vehicle is missing")
	}
	wantTrim := false
	for _, field := range vehicle.Fields {
		if field.Key == "trim" {
			wantTrim = true
		}
		if field.Key == "oil_type" || field.Key == "tire_size" {
			t.Errorf("core Vehicle has exact-type field %q", field.Key)
		}
	}
	if !wantTrim {
		t.Error("core Vehicle has no Trim field")
	}
}

func TestAssetTypeCatalogReturnsIndependentDefinitions(t *testing.T) {
	first := AssetTypeCatalog()
	first[0].Name = "Changed"
	first[1].Fields[0].Label = "Changed"

	second := AssetTypeCatalog()
	if second[0].Name == "Changed" || second[1].Fields[0].Label == "Changed" {
		t.Fatal("catalog callers share mutable definitions")
	}
}

func TestCatalogUpdateEffects(t *testing.T) {
	before := []AssetTypeField{
		textField("brand", "Brand"),
		textField("old_value", "Old value"),
		selectField("mode", "Mode", "A", "B"),
	}
	after := []AssetTypeField{
		textField("brand", "Maker"),
		selectField("mode", "Mode", "A"),
		textField("new_value", "New value"),
	}
	changes := catalogFieldChanges(before, after)
	if len(changes) != 4 {
		t.Fatalf("changes = %d, want 4", len(changes))
	}

	encoded := func(value map[string]any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	preview := AssetTypeCatalogUpdatePreview{}
	countCatalogUpdateEffects(&preview, before, after, [][]byte{
		encoded(map[string]any{"brand": "Acme", "old_value": "kept", "mode": "B"}),
		encoded(map[string]any{"brand": "Other"}),
	})
	if preview.AffectedAssetCount != 1 || preview.FormerValueCount != 1 || preview.InvalidValueCount != 1 {
		t.Fatalf("preview counts = %+v", preview)
	}
}

func TestAssetBoundTemplatesRequireAnAsset(t *testing.T) {
	want := map[string]bool{
		"hvac-filter": true, "water-filter": true, "water-heater-flush": true,
		"dryer-vent": true, "fridge-coils": true, "dishwasher-clean": true,
		"washing-machine-clean": true, "mower-service": true, "heating-service": true,
	}
	for _, template := range Templates {
		if want[template.Slug] && !template.NeedsAsset {
			t.Errorf("template %q does not require an asset", template.Slug)
		}
		delete(want, template.Slug)
	}
	for slug := range want {
		t.Errorf("template %q is missing", slug)
	}

	for _, slug := range []string{"mow-lawn", "smoke-alarm-test", "smoke-alarm-battery"} {
		template, ok := TemplateBySlug(slug)
		if !ok {
			t.Fatalf("template %q is missing", slug)
		}
		if template.NeedsAsset {
			t.Errorf("template %q should stay unbound", slug)
		}
	}
}

func TestExportVersionBreaksBeforeReadingOldData(t *testing.T) {
	if ExportVersion != 3 {
		t.Fatalf("ExportVersion = %d, want 3", ExportVersion)
	}
	transfer := &Transfer{}
	_, err := transfer.Import(context.Background(), uuid.New(), Export{Version: 2})
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("version 2 import error = %v", err)
	}
}
