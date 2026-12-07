package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// doList is the array-returning counterpart to do, for the endpoints whose
// body is a JSON array rather than an object.
func (c *client) doList(method, path string, body any) (*http.Response, []map[string]any) {
	c.t.Helper()

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(context.Background(), method, c.server.URL+path, reader)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	var out []map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

// assetTypeID finds a seeded type by name, so a test can name the type it
// wants rather than carrying an id around.
func (c *client) assetTypeID(householdID, name string) string {
	c.t.Helper()
	resp, types := c.doList(http.MethodGet, "/api/v1/households/"+householdID+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("list asset types: %d", resp.StatusCode)
	}
	for _, at := range types {
		if at["name"] == name {
			return at["id"].(string)
		}
	}
	c.t.Fatalf("no asset type named %q", name)
	return ""
}

// createAsset defaults to General, because every asset needs a type and most
// tests do not care which one.
func (c *client) createAsset(householdID string, body map[string]any) string {
	c.t.Helper()
	if _, ok := body["asset_type_id"]; !ok {
		body["asset_type_id"] = c.assetTypeID(householdID, "General")
	}
	resp, out := c.do(http.MethodPost, "/api/v1/households/"+householdID+"/assets", body)
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create asset: %d %v", resp.StatusCode, out)
	}
	return out["id"].(string)
}

func TestNewHouseholdIsSeededWithAssetTypes(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, types := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list asset types = %d", resp.StatusCode)
	}
	if len(types) != 6 {
		t.Fatalf("a new household got %d asset types, want 6", len(types))
	}

	// General is what the create form preselects, so it has to come first.
	if types[0]["name"] != "General" {
		t.Errorf("first asset type = %v, want General", types[0]["name"])
	}

	// The fields must arrive decoded. They are stored as jsonb, which the
	// generated struct types as []byte and encoding/json renders as base64.
	wantSlugs := map[string]bool{
		"general": false, "building": false, "vehicle": false,
		"appliance": false, "hvac": false, "pet": false,
	}
	for _, at := range types {
		fields, ok := at["fields"].([]any)
		if !ok {
			t.Fatalf("asset type %v fields = %T, want an array", at["name"], at["fields"])
		}
		if at["name"] == "Vehicle" && len(fields) == 0 {
			t.Error("the vehicle type has no fields")
		}
		slug, ok := at["catalog_slug"].(string)
		if !ok {
			t.Errorf("asset type %v has no catalog slug", at["name"])
			continue
		}
		if _, expected := wantSlugs[slug]; !expected {
			t.Errorf("new household has unexpected catalog slug %q", slug)
		} else {
			wantSlugs[slug] = true
		}
		if at["catalog_revision"] != float64(1) {
			t.Errorf("asset type %v revision = %v, want 1", at["name"], at["catalog_revision"])
		}
	}
	for slug, found := range wantSlugs {
		if !found {
			t.Errorf("new household is missing catalog slug %q", slug)
		}
	}
}

func TestAssetAttributesRoundTrip(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	hvacType := c.assetTypeID(hh, "HVAC")
	id := c.createAsset(hh, map[string]any{"name": "HVAC", "asset_type_id": hvacType})

	resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name":          "HVAC",
		"asset_type_id": hvacType,
		"notes":         "Basement, north wall",
		"attributes": map[string]any{
			"model_number": "XR14",
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update asset = %d %v", resp.StatusCode, body)
	}

	attrs, ok := body["attributes"].(map[string]any)
	if !ok {
		t.Fatalf("attributes = %T, want an object", body["attributes"])
	}
	if attrs["model_number"] != "XR14" {
		t.Errorf("model_number = %v, want XR14", attrs["model_number"])
	}

	// And again on the read path, which is a different handler.
	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get asset = %d", resp.StatusCode)
	}
	asset := detail["asset"].(map[string]any)
	if asset["notes"] != "Basement, north wall" {
		t.Errorf("notes = %v", asset["notes"])
	}
}

func TestAssetAttributeKeysAreValidated(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/assets", map[string]any{
		"name":          "Odd",
		"asset_type_id": c.assetTypeID(hh, "General"),
		"attributes":    map[string]any{"Not A Key": "x"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a malformed attribute key = %d, want 400", resp.StatusCode)
	}
}

func TestAssetTreeRejectsCycles(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	home := c.createAsset(hh, map[string]any{"name": "The house"})
	hvac := c.createAsset(hh, map[string]any{"name": "HVAC", "parent_id": home})
	filter := c.createAsset(hh, map[string]any{"name": "Filter", "parent_id": hvac})

	// One hop: a node cannot be its own parent.
	general := c.assetTypeID(hh, "General")
	if resp, _ := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+home, map[string]any{
		"name": "The house", "parent_id": home, "asset_type_id": general,
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("self-parent = %d, want 400", resp.StatusCode)
	}

	// Two hops, which only the database trigger catches: the application
	// cannot see the loop by looking at one row.
	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+home, map[string]any{
		"name": "The house", "parent_id": filter, "asset_type_id": general,
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("grandchild as parent = %d %v, want 400", resp.StatusCode, body)
	}
}

func TestDeletingAParentKeepsItsChildren(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	home := c.createAsset(hh, map[string]any{"name": "The house"})
	hvac := c.createAsset(hh, map[string]any{"name": "HVAC", "parent_id": home})

	if resp, _ := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/assets/"+home, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete parent = %d", resp.StatusCode)
	}

	// The child survives at the top level. Cascading would silently destroy
	// history nobody asked to remove.
	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+hvac, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("child after parent delete = %d, want 200", resp.StatusCode)
	}
	if parent := detail["asset"].(map[string]any)["parent_id"]; parent != nil {
		t.Errorf("orphaned child parent_id = %v, want null", parent)
	}
}

func TestAssetsAreIsolatedBetweenHouseholds(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "The truck"})

	// A second account, with no membership anywhere near the first household.
	other := newTestServer(t)
	other.register()

	if resp, _ := other.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+asset, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger reading an asset = %d, want 404", resp.StatusCode)
	}
	if resp, _ := other.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-types", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger listing asset types = %d, want 404", resp.StatusCode)
	}
}

func TestAssetTypeFieldsAreValidated(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	for name, fields := range map[string]any{
		"bad key":           []map[string]any{{"key": "Bad Key", "label": "X", "type": "text"}},
		"unknown type":      []map[string]any{{"key": "ok", "label": "X", "type": "color"}},
		"select no options": []map[string]any{{"key": "ok", "label": "X", "type": "select"}},
		"duplicate key":     []map[string]any{{"key": "a", "label": "X", "type": "text"}, {"key": "a", "label": "Y", "type": "text"}},
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
				"name": "T " + name, "fields": fields,
			})
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

// upload posts one file as multipart, the way the browser does.
func (c *client) upload(householdID, field, ownerID, filename, contentType, content string) (*http.Response, map[string]any) {
	c.t.Helper()

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", filename)
	if err != nil {
		c.t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		c.t.Fatalf("write part: %v", err)
	}
	if field != "" {
		_ = w.WriteField(field, ownerID)
	}
	_ = w.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		c.server.URL+"/api/v1/households/"+householdID+"/attachments", &buf)
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	// The multipart part carries its own type; the browser sets it per part,
	// and the handler falls back to the extension when it does not.
	_ = contentType

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()

	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

func TestAttachmentRoundTrip(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "HVAC"})

	resp, body := c.upload(hh, "asset_id", asset, "manual.txt", "text/plain", "MODEL XR14")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)

	fetched, content := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/attachments/"+id)
	if fetched.StatusCode != http.StatusOK {
		t.Fatalf("download = %d", fetched.StatusCode)
	}
	if content != "MODEL XR14" {
		t.Errorf("downloaded %q, want the bytes that went in", content)
	}
	// An uploaded file must never be sniffed into something executable.
	if got := fetched.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	// The browser must ask again each time, or a removed member keeps reading
	// the file from its cache for a year.
	if got := fetched.Header.Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("Cache-Control = %q, want private, no-cache", got)
	}
	revalidate, err := http.NewRequest(http.MethodGet,
		c.server.URL+"/api/v1/households/"+hh+"/attachments/"+id, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	revalidate.Header.Set("If-None-Match", fetched.Header.Get("ETag"))
	unchanged, err := c.http.Do(revalidate)
	if err != nil {
		t.Fatalf("revalidate: %v", err)
	}
	_ = unchanged.Body.Close()
	if unchanged.StatusCode != http.StatusNotModified {
		t.Errorf("revalidation = %d, want 304", unchanged.StatusCode)
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/attachments/"+id, nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete = %d, want 204", resp.StatusCode)
	}
	if resp, _ := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/attachments/"+id); resp.StatusCode != http.StatusNotFound {
		t.Errorf("download after delete = %d, want 404", resp.StatusCode)
	}
}

func TestAttachmentRefusesUnsupportedTypeAndOversize(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "HVAC"})

	if resp, _ := c.upload(hh, "asset_id", asset, "payload.exe", "", "MZ"); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("unsupported type = %d, want 415", resp.StatusCode)
	}

	// The test server caps a file at 1 MiB.
	huge := strings.Repeat("x", (1<<20)+1)
	if resp, _ := c.upload(hh, "asset_id", asset, "big.txt", "", huge); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize upload = %d, want 413", resp.StatusCode)
	}
}

func TestAttachmentNeedsExactlyOneOwner(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	if resp, _ := c.upload(hh, "", "", "orphan.txt", "", "hello"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("attachment with no owner = %d, want 400", resp.StatusCode)
	}
}

func TestSnoozeUsesTheTasksOwnDefault(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Replace the filter",
		"schedule": map[string]any{
			"kind": "after_completion", "local_time": "09:00", "interval_days": 90,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}
	taskID := task["id"].(string)

	if resp, body := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/tasks/"+taskID, map[string]any{
		"snooze_default_days": 30,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("set snooze default = %d %v", resp.StatusCode, body)
	}

	_, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/tasks/"+taskID, nil)
	occurrences := detail["occurrences"].([]any)
	if len(occurrences) == 0 {
		t.Fatal("no occurrence was projected")
	}
	occID := occurrences[0].(map[string]any)["id"].(string)

	// An empty body means "use this chore's default", which is what the plain
	// Snooze button sends.
	resp, snoozed := c.do(http.MethodPost,
		"/api/v1/households/"+hh+"/occurrences/"+occID+"/snooze", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("snooze = %d %v", resp.StatusCode, snoozed)
	}
	until, _ := snoozed["snoozed_until"].(string)
	// The clock is fixed at 2026-09-01, so 30 days lands on 2026-10-01.
	if !strings.HasPrefix(until, "2026-10-01") {
		t.Errorf("snoozed until %q, want the task's 30-day default", until)
	}
}

func TestSnoozeDefaultIsBounded(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Bounded",
		"schedule": map[string]any{"kind": "unscheduled", "local_time": "09:00"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}

	if resp, _ := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/tasks/"+task["id"].(string),
		map[string]any{"snooze_default_days": 400}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("400-day snooze default = %d, want 400 status", resp.StatusCode)
	}
}

// doRaw posts a body that is already encoded, for the import endpoint, which
// takes a whole export document rather than a shape built here.
func (c *client) doRaw(method, path, body string) (*http.Response, map[string]any) {
	c.t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, c.server.URL+path,
		strings.NewReader(body))
	if err != nil {
		c.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp, out
}

func TestAssetValuesAreValidatedAgainstTheType(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	resp, validated := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Validated equipment",
		"fields": []map[string]any{
			{"key": "filter_merv", "label": "Filter MERV", "type": "number"},
			{"key": "system_type", "label": "System type", "type": "select", "options": []string{"Boiler"}},
			{"key": "installed_on", "label": "Installed", "type": "date"},
			{"key": "brand", "label": "Brand", "type": "text"},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create validated type = %d %v", resp.StatusCode, validated)
	}
	hvac := validated["id"].(string)

	for name, attrs := range map[string]map[string]any{
		"unknown key": {"not_a_field": "x"},
		"bad number":  {"filter_merv": "eleven"},
		"bad choice":  {"system_type": "Steam engine"},
		"bad date":    {"installed_on": "12/03/2020"},
		"impossible":  {"installed_on": "2021-02-30"},
		"wrong type":  {"brand": 12},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/assets", map[string]any{
				"name": "Boiler", "asset_type_id": hvac, "attributes": attrs,
			})
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d %v, want 400", resp.StatusCode, body)
			}
		})
	}

	// Zero and false are answers, not absences.
	id := c.createAsset(hh, map[string]any{
		"name": "Boiler", "asset_type_id": hvac,
		"attributes": map[string]any{"filter_merv": 0, "system_type": "Boiler"},
	})
	if id == "" {
		t.Fatal("a zero value was refused")
	}
}

func TestRequiredValuesAreEnforcedExceptWhenArchiving(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, at := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Boat",
		"fields": []map[string]any{
			{"key": "hull_id", "label": "Hull ID", "type": "text", "required": true},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create type = %d %v", resp.StatusCode, at)
	}
	boat := at["id"].(string)

	if resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/assets", map[string]any{
		"name": "Dinghy", "asset_type_id": boat,
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing required value = %d, want 400", resp.StatusCode)
	}

	// A blank string is not an answer to a required field.
	if resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/assets", map[string]any{
		"name": "Dinghy", "asset_type_id": boat,
		"attributes": map[string]any{"hull_id": "   "},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("blank required value = %d, want 400", resp.StatusCode)
	}

	id := c.createAsset(hh, map[string]any{
		"name": "Dinghy", "asset_type_id": boat,
		"attributes": map[string]any{"hull_id": "ABC123"},
	})

	// Now the admin adds a second required field nobody can supply for an
	// asset that is already gone. Archiving must still work, or the asset is
	// trapped in the active list forever.
	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+boat, map[string]any{
		"name": "Boat",
		"fields": []map[string]any{
			{"key": "hull_id", "label": "Hull ID", "type": "text", "required": true},
			{"key": "engine_no", "label": "Engine number", "type": "text", "required": true},
		},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("update type = %d %v", resp.StatusCode, body)
	}

	resp, list := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/assets", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}
	for _, a := range list {
		if a["id"] == id && a["needs_details"] != true {
			t.Error("an asset missing a required value is not flagged")
		}
	}

	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "Dinghy", "asset_type_id": boat, "archived": true,
		"attributes": map[string]any{"hull_id": "ABC123"},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("archiving an incomplete asset = %d %v, want 200", resp.StatusCode, body)
	}

	// And an archived asset stops being flagged, because nobody can act on it.
	resp, list = c.doList(http.MethodGet, "/api/v1/households/"+hh+"/assets?archived=true", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}
	for _, a := range list {
		if a["id"] == id && a["needs_details"] != false {
			t.Error("an archived asset is still flagged as needing details")
		}
	}
}

// A field removed from a type leaves its values on the assets. A new field
// with that key would show them as its own, so the save is refused.
func TestNewFieldCannotTakeAKeyThatHoldsFormerValues(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	fields := func(keys ...string) []map[string]any {
		out := []map[string]any{}
		for _, key := range keys {
			out = append(out, map[string]any{"key": key, "label": "Label of " + key, "type": "text"})
		}
		return out
	}
	newType := func(c *client, hh string) string {
		t.Helper()
		resp, at := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
			"name": "Boat", "fields": fields("hull_id", "colour"),
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create type = %d %v", resp.StatusCode, at)
		}
		return at["id"].(string)
	}
	save := func(c *client, hh, typeID string, keys ...string) (*http.Response, map[string]any) {
		return c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+typeID, map[string]any{
			"name": "Boat", "fields": fields(keys...),
		})
	}

	boat := newType(c, hh)
	c.createAsset(hh, map[string]any{
		"name": "Dinghy", "asset_type_id": boat,
		"attributes": map[string]any{"hull_id": "ABC123"},
	})

	// Another household holds a value under the key that this one never used.
	other := newTestServer(t)
	other.register()
	otherHH := other.createHousehold()
	otherBoat := newType(other, otherHH)
	other.createAsset(otherHH, map[string]any{
		"name": "Yacht", "asset_type_id": otherBoat,
		"attributes": map[string]any{"colour": "white"},
	})

	if resp, body := save(c, hh, boat); resp.StatusCode != http.StatusOK {
		t.Fatalf("remove both fields = %d %v", resp.StatusCode, body)
	}

	resp, body := save(c, hh, boat, "hull_id")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("add a field whose key holds former values = %d %v, want 409", resp.StatusCode, body)
	}
	apiErr, _ := body["error"].(map[string]any)
	if apiErr["code"] != "asset_field_key_in_use" {
		t.Errorf("code = %v, want asset_field_key_in_use", apiErr["code"])
	}
	if message, _ := apiErr["message"].(string); !strings.Contains(message, "Choose another label") ||
		!strings.Contains(message, "Label of hull_id") {
		t.Errorf("message = %q, want one that names the field and says what to do", message)
	}

	// No asset of this household holds a value under these keys.
	if resp, body := save(c, hh, boat, "colour", "engine_no"); resp.StatusCode != http.StatusOK {
		t.Fatalf("add fields with free keys = %d %v, want 200", resp.StatusCode, body)
	}
	// A field that stays is not a new field, whatever the assets hold.
	if resp, body := save(other, otherHH, otherBoat, "hull_id", "colour"); resp.StatusCode != http.StatusOK {
		t.Fatalf("save an unchanged definition = %d %v, want 200", resp.StatusCode, body)
	}
}

func TestFormerValuesSurviveATypeChange(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	hvac := c.assetTypeID(hh, "HVAC")
	general := c.assetTypeID(hh, "General")

	id := c.createAsset(hh, map[string]any{
		"name": "Boiler", "asset_type_id": hvac,
		"attributes": map[string]any{"brand": "Vaillant"},
	})

	// General declares no fields, so brand becomes a former value. Sending it
	// back unchanged is allowed; that is what keeps the value editable.
	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "Boiler", "asset_type_id": general,
		"attributes": map[string]any{"brand": "Vaillant"},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("type change = %d %v", resp.StatusCode, body)
	}

	// Changing a former value is not, because the type does not define it.
	if resp, _ := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "Boiler", "asset_type_id": general,
		"attributes": map[string]any{"brand": "Worcester"},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("changing a former value = %d, want 400", resp.StatusCode)
	}

	// Dropping it is, so the user can free room against the 100-value cap.
	if resp, _ := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "Boiler", "asset_type_id": general,
		"attributes": map[string]any{},
	}); resp.StatusCode != http.StatusOK {
		t.Errorf("removing a former value = %d, want 200", resp.StatusCode)
	}
}

func TestAssetTypeDeletionIsRefusedWhileInUse(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	hvac := c.assetTypeID(hh, "HVAC")
	c.createAsset(hh, map[string]any{"name": "Boiler", "asset_type_id": hvac})

	resp, body := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/asset-types/"+hvac, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete a type in use = %d %v, want 409", resp.StatusCode, body)
	}
	if body["assets"] != float64(1) {
		t.Errorf("asset count = %v, want 1", body["assets"])
	}
}

func TestDuplicateAssetTypeNameIsRejected(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	// Case-insensitive: "vehicle" and "Vehicle" are the same type to a person,
	// and two of them in one picker is a bug report.
	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "vehicle", "fields": []map[string]any{},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("duplicate type name = %d %v, want 400", resp.StatusCode, body)
	}
}

func TestDestructiveAssetDeleteNeedsTheName(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	home := c.createAsset(hh, map[string]any{"name": "The house"})
	c.createAsset(hh, map[string]any{"name": "HVAC", "parent_id": home})

	// Only children and tasks: reversible, so one plain call is enough. That
	// is covered by TestDeletingAParentKeepsItsChildren. Here the asset owns a
	// meter, which is not.
	truck := c.createAsset(hh, map[string]any{"name": "The truck"})
	resp, meter := c.do(http.MethodPost, "/api/v1/households/"+hh+"/meters", map[string]any{
		"asset_id": truck, "name": "Odometer", "unit": "km",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create meter = %d %v", resp.StatusCode, meter)
	}

	resp, body := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/assets/"+truck, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("unconfirmed destructive delete = %d %v, want 409", resp.StatusCode, body)
	}
	impact, ok := body["impact"].(map[string]any)
	if !ok {
		t.Fatalf("impact = %T, want the counts", body["impact"])
	}
	if impact["meters"] != float64(1) {
		t.Errorf("meters = %v, want 1", impact["meters"])
	}

	// A wrong name is refused the same way, so a stale dialog cannot delete
	// the wrong asset.
	if resp, _ := c.do(http.MethodDelete,
		"/api/v1/households/"+hh+"/assets/"+truck+"?confirm_name=The+car", nil,
	); resp.StatusCode != http.StatusConflict {
		t.Errorf("wrong name = %d, want 409", resp.StatusCode)
	}

	if resp, _ := c.do(http.MethodDelete,
		"/api/v1/households/"+hh+"/assets/"+truck+"?confirm_name=The+truck", nil,
	); resp.StatusCode != http.StatusNoContent {
		t.Errorf("confirmed delete = %d, want 204", resp.StatusCode)
	}
}

// joinAs adds a second signed-in account to a household with the given role,
// without going through the invite flow, which needs mail this instance has
// not configured.
func (c *client) joinAs(householdID, role string) *client {
	c.t.Helper()
	jar := newJar()
	member := &client{t: c.t, server: c.server, srv: c.srv, db: c.db, jar: jar, http: &http.Client{Jar: jar}}
	userID := member.register()

	// Scoped to the household: an unscoped insert is refused by row-level
	// security, which is the isolation working rather than a test problem.
	if err := c.db.InHousehold(context.Background(), uuid.MustParse(householdID), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`INSERT INTO household_members (household_id, user_id, role) VALUES ($1, $2, $3::member_role)`,
			householdID, userID, role)
		return err
	}); err != nil {
		c.t.Fatalf("add %s: %v", role, err)
	}
	return member
}

// Asset types and task categories are shared definitions: one member's edit
// changes what every other member sees, so writing them needs admin.
func TestSharedDefinitionsAreAdminOnly(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	general := c.assetTypeID(hh, "General")

	resp, cats := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/task-categories", nil)
	if resp.StatusCode != http.StatusOK || len(cats) == 0 {
		t.Fatalf("list task categories = %d", resp.StatusCode)
	}
	category := cats[0]["id"].(string)

	member := c.joinAs(hh, "member")

	// Reading is a member's right.
	if resp, _ := member.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-types", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("member listing asset types = %d, want 200", resp.StatusCode)
	}
	if resp, _ := member.doList(http.MethodGet, "/api/v1/households/"+hh+"/task-categories", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("member listing task categories = %d, want 200", resp.StatusCode)
	}

	// Writing is not. 404 rather than 403 is the house style: a distinct
	// "forbidden" confirms the id names something real.
	writes := map[string]struct {
		method, path string
		body         any
	}{
		"create type": {http.MethodPost, "/api/v1/households/" + hh + "/asset-types",
			map[string]any{"name": "Boat", "fields": []map[string]any{}}},
		"update type": {http.MethodPut, "/api/v1/households/" + hh + "/asset-types/" + general,
			map[string]any{"name": "General", "fields": []map[string]any{}}},
		"delete type": {http.MethodDelete, "/api/v1/households/" + hh + "/asset-types/" + general, nil},
		"create category": {http.MethodPost, "/api/v1/households/" + hh + "/task-categories",
			map[string]any{"name": "Boats"}},
		"update category": {http.MethodPut, "/api/v1/households/" + hh + "/task-categories/" + category,
			map[string]any{"name": "Boats"}},
		"delete category": {http.MethodDelete, "/api/v1/households/" + hh + "/task-categories/" + category, nil},
	}
	for name, tc := range writes {
		t.Run(name, func(t *testing.T) {
			resp, body := member.do(tc.method, tc.path, tc.body)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("member %s = %d %v, want 404", name, resp.StatusCode, body)
			}
		})
	}

	// A member can still create and archive an asset, which is the point of
	// separating shared definitions from the records that use them.
	id := member.createAsset(hh, map[string]any{"name": "Kayak", "asset_type_id": general})
	if resp, _ := member.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "Kayak", "asset_type_id": general, "archived": true,
	}); resp.StatusCode != http.StatusOK {
		t.Errorf("member archiving an asset = %d, want 200", resp.StatusCode)
	}

	// Permanent deletion is an admin action; archive is the member's route.
	if resp, _ := member.do(http.MethodDelete, "/api/v1/households/"+hh+"/assets/"+id, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("member deleting an asset = %d, want 404", resp.StatusCode)
	}

	// An admin can do every one of them.
	admin := c.joinAs(hh, "admin")
	if resp, body := admin.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Boat", "fields": []map[string]any{},
	}); resp.StatusCode != http.StatusCreated {
		t.Errorf("admin creating a type = %d %v, want 201", resp.StatusCode, body)
	}
	if resp, _ := admin.do(http.MethodDelete, "/api/v1/households/"+hh+"/assets/"+id, nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("admin deleting an asset = %d, want 204", resp.StatusCode)
	}
}

func TestTaskCategoryDeleteReportsWhatItChanges(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, cats := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/task-categories", nil)
	if resp.StatusCode != http.StatusOK || len(cats) == 0 {
		t.Fatalf("list task categories = %d", resp.StatusCode)
	}
	category := cats[0]["id"].(string)

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Sweep", "task_category_id": category,
		"schedule": map[string]any{"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=WEEKLY"},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, body)
	}

	// A feed scoped to the category is deleted with it, so the count has to be
	// visible before the user agrees.
	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/feeds", map[string]any{
		"name": "Sweeping", "scope": "category", "task_category_id": category,
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create feed = %d %v", resp.StatusCode, body)
	}

	resp, use := c.do(http.MethodGet, "/api/v1/households/"+hh+"/task-categories/"+category+"/use", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("use = %d %v", resp.StatusCode, use)
	}
	if use["tasks"] != float64(1) {
		t.Errorf("tasks = %v, want 1", use["tasks"])
	}
	if use["feeds"] != float64(1) {
		t.Errorf("feeds = %v, want 1", use["feeds"])
	}
}

// Deleting an asset cascades its attachment rows inside Postgres, which never
// reaches the service that owns the files. The removal is enqueued in the same
// transaction, so the bytes go even if the process dies right after the commit.
func TestDeletingAnAssetQueuesItsFileRemoval(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "HVAC"})

	resp, body := c.upload(hh, "asset_id", asset, "manual.txt", "text/plain", "MODEL XR14")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	if resp, body := c.do(http.MethodDelete,
		"/api/v1/households/"+hh+"/assets/"+asset+"?confirm_name=HVAC", nil,
	); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d %v", resp.StatusCode, body)
	}

	// The row went with the asset, and a job to remove the file is committed
	// alongside it rather than depending on the request surviving.
	//
	// Matched on the payload rather than on the job's household column, which
	// this kind deliberately leaves unset: the same job cleans up after a
	// deleted household, and a foreign key to one would have nothing to point
	// at and would take the job with it.
	var queued int
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT count(*) FROM jobs WHERE kind = 'upkeepd.attachments.remove_files'
			   AND payload->>'household_id' = $1`, hh).Scan(&queued)
	}); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if queued != 1 {
		t.Errorf("queued file-removal jobs = %d, want 1", queued)
	}
}

// A link is an attachment with no bytes. It uses no quota, the download route
// refuses it, and deleting it leaves nothing on disk.
func TestAttachmentLinks(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "Furnace"})

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/attachment-links", map[string]any{
		"asset_id": asset,
		"url":      "https://drive.google.com/drive/folders/abc123",
		"title":    "Warranty paperwork",
		"note":     "Scanned in 2021.",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add link = %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)
	if body["is_link"] != true {
		t.Errorf("is_link = %v, want true", body["is_link"])
	}
	if body["byte_size"] != nil {
		t.Errorf("byte_size = %v, want null on a link", body["byte_size"])
	}
	if body["title"] != "Warranty paperwork" {
		t.Errorf("title = %v", body["title"])
	}

	resp, body = c.do(http.MethodPatch, "/api/v1/households/"+hh+"/attachments/"+id, map[string]any{
		"url":   "https://example.com/new-warranty.pdf",
		"title": "Updated warranty",
		"note":  "Use this copy.",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("edit link = %d %v", resp.StatusCode, body)
	}
	if body["link_url"] != "https://example.com/new-warranty.pdf" {
		t.Errorf("link_url = %v, want updated URL", body["link_url"])
	}
	if body["title"] != "Updated warranty" || body["note"] != "Use this copy." {
		t.Errorf("edited details = %v", body)
	}

	resp, _ = c.do(http.MethodPatch, "/api/v1/households/"+hh+"/attachments/"+id, map[string]any{
		"url": "javascript:alert(1)",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("edit link with unsafe URL = %d, want 400", resp.StatusCode)
	}

	// Not a stored file, so there is nothing to stream.
	if resp, _ := c.do(http.MethodGet, "/api/v1/households/"+hh+"/attachments/"+id, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("downloading a link = %d, want 400", resp.StatusCode)
	}

	for name, url := range map[string]string{
		"not a url":    "drive.google.com/folders/abc",
		"wrong scheme": "ftp://example.com/manual.pdf",
		"javascript":   "javascript:alert(1)",
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/attachment-links", map[string]any{
				"asset_id": asset, "url": url,
			})
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}

	if resp, _ := c.do(http.MethodDelete, "/api/v1/households/"+hh+"/attachments/"+id, nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete a link = %d, want 204", resp.StatusCode)
	}
}

func TestAttachmentCanBeRenamedAndAnnotated(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "Furnace"})

	resp, body := c.upload(hh, "asset_id", asset, "IMG_4821.txt", "text/plain", "MODEL XR14")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)
	if body["title"] != nil {
		t.Errorf("title = %v, want null before it is named", body["title"])
	}

	resp, body = c.do(http.MethodPatch, "/api/v1/households/"+hh+"/attachments/"+id, map[string]any{
		"title": "Model plate", "note": "Left side, behind the panel.",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename = %d %v", resp.StatusCode, body)
	}
	if body["title"] != "Model plate" {
		t.Errorf("title = %v, want Model plate", body["title"])
	}
	if body["filename"] != "IMG_4821.txt" {
		t.Errorf("filename = %v, want it unchanged", body["filename"])
	}

	resp, _ = c.do(http.MethodPatch, "/api/v1/households/"+hh+"/attachments/"+id, map[string]any{
		"url": "https://example.com/not-a-stored-file",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("add URL to stored file = %d, want 400", resp.StatusCode)
	}

	// Clearing the title falls back to the filename rather than storing "".
	resp, body = c.do(http.MethodPatch, "/api/v1/households/"+hh+"/attachments/"+id, map[string]any{
		"title": "   ",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear title = %d %v", resp.StatusCode, body)
	}
	if body["title"] != nil {
		t.Errorf("cleared title = %v, want null", body["title"])
	}

	// The download still works, and still uses the real filename.
	fetched, content := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/attachments/"+id)
	if fetched.StatusCode != http.StatusOK || content != "MODEL XR14" {
		t.Errorf("download after rename = %d %q", fetched.StatusCode, content)
	}
}

// An address is text with somewhere to look it up. The server stores it like
// any other string; the client builds the search links from the value.
func TestAddressFieldRoundTrip(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, at := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name":   "Cabin",
		"fields": []map[string]any{{"key": "address", "label": "Address", "type": "address"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create type = %d %v", resp.StatusCode, at)
	}
	cabin := at["id"].(string)

	id := c.createAsset(hh, map[string]any{
		"name": "The cabin", "asset_type_id": cabin,
		"attributes": map[string]any{"address": "1600 Pennsylvania Ave NW, Washington, DC 20500"},
	})

	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get = %d", resp.StatusCode)
	}
	attrs := detail["asset"].(map[string]any)["attributes"].(map[string]any)
	if attrs["address"] != "1600 Pennsylvania Ave NW, Washington, DC 20500" {
		t.Errorf("address = %v", attrs["address"])
	}

	// A number is not an address.
	if resp, _ := c.do(http.MethodPost, "/api/v1/households/"+hh+"/assets", map[string]any{
		"name": "Bad", "asset_type_id": cabin,
		"attributes": map[string]any{"address": 1600},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("numeric address = %d, want 400", resp.StatusCode)
	}
}

func TestCoreVehicleAndBuildingUseBroadFields(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, types := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}

	want := map[string][]string{
		"Vehicle":  {"make", "model", "trim", "model_year", "purchased_on", "warranty_ends"},
		"Building": {"address", "year_built", "floor_area", "roof_type", "roof_replaced"},
	}
	unwanted := map[string][]string{
		"Vehicle":  {"plate", "warranty_odometer", "warranty_distance", "oil_type", "tire_size"},
		"Building": {"bedrooms", "bathrooms", "lot_size", "water_source", "sewer_type", "parcel_number"},
	}
	for _, at := range types {
		keys := map[string]string{}
		for _, raw := range at["fields"].([]any) {
			f := raw.(map[string]any)
			keys[f["key"].(string)] = f["type"].(string)
		}
		for _, key := range want[at["name"].(string)] {
			if _, ok := keys[key]; !ok {
				t.Errorf("%v is missing the %q field", at["name"], key)
			}
		}
		for _, key := range unwanted[at["name"].(string)] {
			if _, ok := keys[key]; ok {
				t.Errorf("%v has the exact-type field %q", at["name"], key)
			}
		}
		if at["name"] == "Building" && keys["address"] != "address" {
			t.Errorf("building address type = %q, want address", keys["address"])
		}
	}
}

func TestAssetTypeCatalogInstallAndEdit(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, catalog := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-type-catalog", nil)
	if resp.StatusCode != http.StatusOK || len(catalog) < 20 {
		t.Fatalf("list catalog = %d with %d entries", resp.StatusCode, len(catalog))
	}
	var refrigerator map[string]any
	for _, item := range catalog {
		if item["slug"] == "appliance.refrigerator" {
			refrigerator = item
			break
		}
	}
	if refrigerator == nil {
		t.Fatal("catalog has no Refrigerator")
	}
	if refrigerator["installed_asset_type_id"] != nil {
		t.Fatal("Refrigerator starts installed")
	}

	path := "/api/v1/households/" + hh + "/asset-type-catalog/appliance.refrigerator"
	resp, installed := c.do(http.MethodPut, path, map[string]any{})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("install Refrigerator = %d %v", resp.StatusCode, installed)
	}
	if installed["catalog_slug"] != "appliance.refrigerator" || installed["catalog_revision"] != float64(1) {
		t.Fatalf("installed catalog source = %v revision %v", installed["catalog_slug"], installed["catalog_revision"])
	}
	if installed["catalog_update_available"] != false {
		t.Errorf("new install update flag = %v, want false", installed["catalog_update_available"])
	}
	if !reflect.DeepEqual(installed["fields"], refrigerator["fields"]) {
		t.Errorf("installed fields = %v, want %v", installed["fields"], refrigerator["fields"])
	}
	for _, raw := range installed["fields"].([]any) {
		if raw.(map[string]any)["key"] == "filter_size" {
			t.Fatal("Refrigerator has a Filter size field")
		}
	}

	resp, retry := c.do(http.MethodPut, path, map[string]any{})
	if resp.StatusCode != http.StatusOK || retry["id"] != installed["id"] {
		t.Fatalf("install retry = %d %v", resp.StatusCode, retry)
	}

	id := installed["id"].(string)
	resp, rejected := c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+id, map[string]any{
		"name": "Kitchen refrigerator", "fields": installed["fields"], "catalog_revision": 9,
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("edit catalog metadata = %d %v, want 400", resp.StatusCode, rejected)
	}
	resp, edited := c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+id, map[string]any{
		"name": "Kitchen refrigerator", "fields": installed["fields"],
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("edit installed type = %d %v", resp.StatusCode, edited)
	}
	if edited["catalog_slug"] != "appliance.refrigerator" || edited["catalog_revision"] != float64(1) {
		t.Fatalf("edit changed catalog source = %v revision %v", edited["catalog_slug"], edited["catalog_revision"])
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		t.Fatal(err)
	}
	if document["version"] != float64(3) {
		t.Errorf("export version = %v, want 3", document["version"])
	}
	foundExported := false
	for _, value := range document["asset_types"].([]any) {
		assetType := value.(map[string]any)
		if assetType["ref"] != id {
			continue
		}
		foundExported = true
		if assetType["catalog_slug"] != "appliance.refrigerator" || assetType["catalog_revision"] != float64(1) {
			t.Errorf("exported catalog source = %v", assetType)
		}
		if _, exists := assetType["icon"]; exists {
			t.Error("exported asset type still has an icon")
		}
	}
	if !foundExported {
		t.Fatal("edited catalog type was not exported")
	}

	resp, imported := c.doRaw(http.MethodPost, "/api/v1/households/import", raw)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, imported)
	}
	newHousehold := imported["household_id"].(string)
	resp, importedTypes := c.doList(http.MethodGet, "/api/v1/households/"+newHousehold+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list imported types = %d", resp.StatusCode)
	}
	foundImported := false
	for _, assetType := range importedTypes {
		if assetType["catalog_slug"] == "appliance.refrigerator" {
			foundImported = true
			if assetType["name"] != "Kitchen refrigerator" {
				t.Errorf("imported catalog type = %v", assetType)
			}
		}
	}
	if !foundImported {
		t.Fatal("import dropped catalog metadata")
	}

	for _, value := range document["asset_types"].([]any) {
		assetType := value.(map[string]any)
		if assetType["ref"] == id {
			assetType["catalog_slug"] = "future.refrigerator"
			assetType["catalog_revision"] = float64(9)
		}
	}
	unknownRaw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	resp, unknownImport := c.doRaw(http.MethodPost, "/api/v1/households/import", string(unknownRaw))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import unknown catalog slug = %d %v", resp.StatusCode, unknownImport)
	}
	unknownHousehold := unknownImport["household_id"].(string)
	resp, unknownTypes := c.doList(http.MethodGet,
		"/api/v1/households/"+unknownHousehold+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list unknown catalog import = %d", resp.StatusCode)
	}
	foundUnknown := false
	unknownTypeID := ""
	for _, assetType := range unknownTypes {
		if assetType["catalog_slug"] == "future.refrigerator" {
			foundUnknown = true
			unknownTypeID = assetType["id"].(string)
			if assetType["catalog_update_available"] != false {
				t.Error("unknown catalog slug offers an update")
			}
			if !reflect.DeepEqual(assetType["fields"], edited["fields"]) {
				t.Errorf("unknown catalog import replaced fields: %v", assetType["fields"])
			}
		}
	}
	if !foundUnknown {
		t.Fatal("import cleared an unknown catalog slug")
	}
	resp, body := c.do(http.MethodPut,
		"/api/v1/households/"+unknownHousehold+"/asset-types/"+unknownTypeID+"/catalog-definition",
		map[string]any{"revision": 10})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("unknown catalog update = %d %v, want 409", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Bad source", "fields": []map[string]any{}, "catalog_slug": "general",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("custom catalog metadata = %d %v, want 400", resp.StatusCode, body)
	}
}

func TestAssetTypeCatalogNameConflictAndPermissions(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Freezer", "fields": []map[string]any{},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create custom Freezer = %d %v", resp.StatusCode, body)
	}

	path := "/api/v1/households/" + hh + "/asset-type-catalog/appliance.freezer"
	if resp, body := c.do(http.MethodPut, path, map[string]any{}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("catalog name conflict = %d %v, want 409", resp.StatusCode, body)
	}
	if resp, body := c.do(http.MethodPut, path, map[string]any{"name": "Basement freezer"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("alternate catalog name = %d %v", resp.StatusCode, body)
	}
	admin := c.joinAs(hh, "admin")
	if resp, body := admin.do(http.MethodPut,
		"/api/v1/households/"+hh+"/asset-type-catalog/vehicle.electric", map[string]any{}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("admin catalog install = %d %v", resp.StatusCode, body)
	}
	if resp, assets := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/assets", nil); resp.StatusCode != http.StatusOK || len(assets) != 0 {
		t.Errorf("catalog installation created assets: status %d, assets %v", resp.StatusCode, assets)
	}

	member := c.joinAs(hh, "member")
	if resp, _ := member.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-type-catalog", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("member catalog read = %d, want 200", resp.StatusCode)
	}
	if resp, body := member.do(http.MethodPut,
		"/api/v1/households/"+hh+"/asset-type-catalog/vehicle.electric", map[string]any{}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("member catalog install = %d %v, want 404", resp.StatusCode, body)
	}
}

func TestCatalogUpdateRejectsATypeWithoutAnUpdate(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	general := c.assetTypeID(hh, "General")

	path := "/api/v1/households/" + hh + "/asset-types/" + general
	resp, preview := c.do(http.MethodGet, path+"/catalog-update", nil)
	if resp.StatusCode != http.StatusOK || preview["available"] != false {
		t.Fatalf("current catalog preview = %d %v", resp.StatusCode, preview)
	}
	resp, body := c.do(http.MethodPut, path+"/catalog-definition", map[string]any{"revision": 1})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("apply current catalog = %d %v, want 409", resp.StatusCode, body)
	}

	resp, custom := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Custom", "fields": []map[string]any{},
	})
	if resp.StatusCode != http.StatusCreated || custom["catalog_update_available"] != false {
		t.Fatalf("create custom type = %d %v", resp.StatusCode, custom)
	}
	customPath := "/api/v1/households/" + hh + "/asset-types/" + custom["id"].(string)
	resp, preview = c.do(http.MethodGet, customPath+"/catalog-update", nil)
	if resp.StatusCode != http.StatusOK || preview["available"] != false {
		t.Fatalf("custom catalog preview = %d %v", resp.StatusCode, preview)
	}
	resp, body = c.do(http.MethodPut, customPath+"/catalog-definition", map[string]any{"revision": 1})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("apply catalog to custom type = %d %v, want 409", resp.StatusCode, body)
	}
}

func TestCatalogUpdatePreviewAndApply(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	householdID := uuid.MustParse(hh)

	oldFields, err := json.Marshal([]map[string]any{
		{"key": "size", "label": "Size", "type": "text"},
		{"key": "rating", "label": "Rating", "type": "text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var oldTypeID uuid.UUID
	err = c.db.InHousehold(context.Background(), uuid.MustParse(hh), func(tx pgx.Tx) error {
		slug := "component.filter"
		revision := int32(1)
		row, err := dbgen.New(tx).CreateAssetType(context.Background(), dbgen.CreateAssetTypeParams{
			HouseholdID: householdID, Name: "Filter", Fields: oldFields,
			CatalogSlug: &slug, CatalogRevision: &revision,
		})
		oldTypeID = row.ID
		return err
	})
	if err != nil {
		t.Fatalf("create old catalog type: %v", err)
	}

	assetID := c.createAsset(hh, map[string]any{
		"name": "Furnace filter", "asset_type_id": oldTypeID.String(),
		"attributes": map[string]any{"size": "20x25x1 in"},
	})
	err = c.db.InHousehold(context.Background(), uuid.MustParse(hh), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `
			INSERT INTO assets (household_id, asset_type_id, name, attributes)
			SELECT $1, $2, 'Filter ' || n, '{"size":"16x20x1 in"}'::jsonb
			FROM generate_series(1, 500) AS n`, householdID, oldTypeID)
		return err
	})
	if err != nil {
		t.Fatalf("create preview assets: %v", err)
	}

	resp, types := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/asset-types", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list asset types = %d", resp.StatusCode)
	}
	for _, assetType := range types {
		if assetType["id"] == oldTypeID.String() && assetType["catalog_update_available"] != true {
			t.Error("old Filter has no update flag")
		}
	}

	path := "/api/v1/households/" + hh + "/asset-types/" + oldTypeID.String()
	resp, preview := c.do(http.MethodGet, path+"/catalog-update", nil)
	if resp.StatusCode != http.StatusOK || preview["available"] != true {
		t.Fatalf("preview update = %d %v", resp.StatusCode, preview)
	}
	if preview["target_revision"] != float64(2) || preview["affected_asset_count"] != float64(500) || preview["former_value_count"] != float64(500) || preview["counts_capped"] != true {
		t.Errorf("preview counts = %v", preview)
	}

	resp, stale := c.do(http.MethodPut, path+"/catalog-definition", map[string]any{"revision": 1})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("apply stale revision = %d %v, want 409", resp.StatusCode, stale)
	}
	resp, updated := c.do(http.MethodPut, path+"/catalog-definition", map[string]any{"revision": 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("apply update = %d %v", resp.StatusCode, updated)
	}
	if updated["name"] != "Filter" || updated["catalog_revision"] != float64(2) {
		t.Errorf("updated type = %v", updated)
	}

	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+assetID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get updated asset = %d", resp.StatusCode)
	}
	attributes := detail["asset"].(map[string]any)["attributes"].(map[string]any)
	if attributes["size"] != "20x25x1 in" {
		t.Errorf("catalog update changed asset values: %v", attributes)
	}
	resp, assets := c.doList(http.MethodGet, "/api/v1/households/"+hh+"/assets", nil)
	if resp.StatusCode != http.StatusOK || len(assets) != 501 {
		t.Errorf("catalog update changed asset rows: status %d, count %d", resp.StatusCode, len(assets))
	}
}

// The preview is what makes a recurrence rule legible: it answers "when does
// this actually run?" with the same code the scheduler uses.
func TestSchedulePreview(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	preview := func(schedule map[string]any) (int, map[string]any) {
		resp, body := c.do(http.MethodPost,
			"/api/v1/households/"+hh+"/schedule/preview", schedule)
		return resp.StatusCode, body
	}

	// The test clock is 2026-09-01, a Tuesday.
	status, body := preview(map[string]any{
		"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=WEEKLY;BYDAY=TU",
	})
	if status != http.StatusOK {
		t.Fatalf("weekly preview = %d %v", status, body)
	}
	dates, _ := body["dates"].([]any)
	if len(dates) != 5 {
		t.Fatalf("got %d dates, want 5: %v", len(dates), body)
	}
	for _, raw := range dates {
		at, err := time.Parse(time.RFC3339, raw.(string))
		if err != nil {
			t.Fatalf("date %v: %v", raw, err)
		}
		if at.Weekday() != time.Tuesday {
			t.Errorf("date %s is a %s, want Tuesday", raw, at.Weekday())
		}
	}
	if body["forecast"] != false {
		t.Errorf("forecast = %v, want false for a fixed rule", body["forecast"])
	}

	// The monthly ordinal form, which is the one nobody can write by hand.
	status, body = preview(map[string]any{
		"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=MONTHLY;BYDAY=1SA",
	})
	if status != http.StatusOK {
		t.Fatalf("monthly preview = %d %v", status, body)
	}
	for _, raw := range body["dates"].([]any) {
		at, _ := time.Parse(time.RFC3339, raw.(string))
		if at.Weekday() != time.Saturday || at.Day() > 7 {
			t.Errorf("%s is not the first Saturday of its month", raw)
		}
	}

	// A rule that runs out stops rather than erroring. COUNT is anchored at
	// the epoch, because a stored rule carries no DTSTART, so COUNT=2 is two
	// occurrences in 1970 and nothing since. That is why the form's help says
	// COUNT will not do what someone expects.
	status, body = preview(map[string]any{
		"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=WEEKLY;BYDAY=TU;COUNT=2",
	})
	if status != http.StatusOK {
		t.Fatalf("bounded preview = %d %v", status, body)
	}
	if got := len(body["dates"].([]any)); got != 0 {
		t.Errorf("COUNT=2 gave %d dates, want 0: it is spent long before now", got)
	}

	// UNTIL takes a real date, so it does bound the run.
	status, body = preview(map[string]any{
		"kind": "fixed", "local_time": "09:00",
		"rrule": "FREQ=WEEKLY;BYDAY=TU;UNTIL=20260922T000000Z",
	})
	if status != http.StatusOK {
		t.Fatalf("until preview = %d %v", status, body)
	}
	if got := len(body["dates"].([]any)); got != 3 {
		t.Errorf("UNTIL gave %d dates, want 3", got)
	}

	// A one-time schedule has exactly one date, and no repeat of it.
	status, body = preview(map[string]any{
		"kind": "one_time", "local_time": "09:00", "due_on": "2026-12-24",
	})
	if status != http.StatusOK {
		t.Fatalf("one-time preview = %d %v", status, body)
	}
	if got := len(body["dates"].([]any)); got != 1 {
		t.Errorf("one-time gave %d dates, want 1", got)
	}

	// A usage schedule is labelled, because its dates are the time bound only.
	status, body = preview(map[string]any{
		"kind": "meter", "local_time": "09:00", "meter_interval_days": 180,
		"meter_conditions": []map[string]any{{"meter_id": uuid.New(), "threshold": 5000}},
	})
	if status != http.StatusOK {
		t.Fatalf("meter preview = %d %v", status, body)
	}
	if body["forecast"] != true {
		t.Errorf("forecast = %v, want true for a usage schedule", body["forecast"])
	}

	// A bad rule says so rather than returning nothing.
	if status, _ := preview(map[string]any{
		"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=NONSENSE",
	}); status != http.StatusBadRequest {
		t.Errorf("invalid rule = %d, want 400", status)
	}
}

// A sweep must not delete an upload that is still committing. Upload writes
// the bytes before it inserts the row, so a sweep in that gap would leave a
// live row pointing at nothing.
func TestSweepOrphansSparesRecentFiles(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "Boiler"})

	resp, body := c.upload(hh, "asset_id", asset, "manual.txt", "text/plain", "MODEL XR14")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)

	// Stands in for bytes on disk whose row has not committed yet.
	dir := filepath.Join(c.attachDir, hh)
	inFlight := filepath.Join(dir, "in-flight.txt")
	if err := os.WriteFile(inFlight, []byte("half an upload"), 0o600); err != nil {
		t.Fatalf("write in-flight file: %v", err)
	}

	householdID := uuid.MustParse(hh)
	removed, err := c.srv.attachments.SweepOrphans(context.Background(), householdID)
	if err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	if removed != 0 {
		t.Errorf("swept %d files, want 0 while the upload is inside the grace period", removed)
	}
	if _, err := os.Stat(inFlight); err != nil {
		t.Errorf("in-flight file was deleted: %v", err)
	}

	// The committed upload still downloads, which is the failure this guards.
	fetched, content := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/attachments/"+id)
	if fetched.StatusCode != http.StatusOK || content != "MODEL XR14" {
		t.Errorf("download after sweep = %d %q", fetched.StatusCode, content)
	}

	// Past the grace period it is a genuine orphan and goes.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(inFlight, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	removed, err = c.srv.attachments.SweepOrphans(context.Background(), householdID)
	if err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	if removed != 1 {
		t.Errorf("swept %d files, want 1 once the file is older than the grace period", removed)
	}
	if _, err := os.Stat(inFlight); !os.IsNotExist(err) {
		t.Errorf("stale orphan survived the sweep: %v", err)
	}
}

// TestDeletingATaskQueuesItsFileRemoval is the half the asset path already had.
//
// The attachment rows go with the task by cascade, and a cascade cannot reach
// the filesystem. Without the job the bytes sat on disk until the daily orphan
// sweep, while the quota, counted from the rows, had already given them back.
func TestDeletingATaskQueuesItsFileRemoval(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Service the mower",
		"schedule": map[string]any{"kind": "unscheduled", "all_day": true},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, body)
	}
	task := body["id"].(string)

	if resp, body := c.upload(hh, "task_id", task, "receipt.txt", "text/plain", "PAID"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	if resp, body := c.do(http.MethodDelete,
		"/api/v1/households/"+hh+"/tasks/"+task, nil,
	); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d %v", resp.StatusCode, body)
	}

	var queued int
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT count(*) FROM jobs WHERE kind = 'upkeepd.attachments.remove_files'
			   AND payload->>'household_id' = $1`, hh).Scan(&queued)
	}); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if queued != 1 {
		t.Errorf("queued file-removal jobs = %d, want 1", queued)
	}
}

// archived_at is null until the asset is archived. A client cannot tell Go's
// zero time, 0001-01-01, from a real date.
func TestAssetArchivedAtIsNullUntilArchived(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	hvacType := c.assetTypeID(hh, "HVAC")
	id := c.createAsset(hh, map[string]any{"name": "HVAC", "asset_type_id": hvacType})

	_, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+id, nil)
	asset := detail["asset"].(map[string]any)
	if v, present := asset["archived_at"]; !present || v != nil {
		t.Errorf("archived_at = %v (present %v), want null", v, present)
	}

	resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/assets/"+id, map[string]any{
		"name": "HVAC", "asset_type_id": hvacType, "archived": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive asset = %d %v", resp.StatusCode, body)
	}
	if s, ok := body["archived_at"].(string); !ok || s == "" || s[:4] == "0001" {
		t.Errorf("archived_at after archiving = %v, want a real timestamp", body["archived_at"])
	}
}

func TestAttachmentPatchKeepsOmittedFields(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "Furnace"})

	resp, body := c.upload(hh, "asset_id", asset, "IMG_4821.txt", "text/plain", "MODEL XR14")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}
	path := "/api/v1/households/" + hh + "/attachments/" + body["id"].(string)

	if resp, body := c.do(http.MethodPatch, path, map[string]any{
		"title": "Model plate", "note": "Left side, behind the panel.",
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("set both = %d %v", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodPatch, path, map[string]any{"title": "Serial plate"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("title only = %d %v", resp.StatusCode, body)
	}
	if body["title"] != "Serial plate" || body["note"] != "Left side, behind the panel." {
		t.Errorf("after a title-only patch: title %v, note %v, want the note kept", body["title"], body["note"])
	}

	resp, body = c.do(http.MethodPatch, path, map[string]any{"note": "Right side."})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("note only = %d %v", resp.StatusCode, body)
	}
	if body["title"] != "Serial plate" || body["note"] != "Right side." {
		t.Errorf("after a note-only patch: title %v, note %v, want the title kept", body["title"], body["note"])
	}

	// Null and the empty string both clear a field, and only the one named.
	resp, body = c.do(http.MethodPatch, path, map[string]any{"note": nil})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("null note = %d %v", resp.StatusCode, body)
	}
	if body["title"] != "Serial plate" || body["note"] != nil {
		t.Errorf("after a null note: title %v, note %v, want only the note cleared", body["title"], body["note"])
	}
	resp, body = c.do(http.MethodPatch, path, map[string]any{"title": ""})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty title = %d %v", resp.StatusCode, body)
	}
	if body["title"] != nil {
		t.Errorf("after an empty title: title %v, want null", body["title"])
	}
}

func TestSnoozeErrorsKeepTheirStatus(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, task := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title": "Replace the filter",
		"schedule": map[string]any{
			"kind": "after_completion", "local_time": "09:00", "interval_days": 90,
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, task)
	}
	occID := c.firstOccurrence(hh, task["id"].(string))
	base := "/api/v1/households/" + hh + "/occurrences/"

	resp, body := c.do(http.MethodPost, base+uuid.NewString()+"/snooze", map[string]any{"days": 1})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("snooze an unknown occurrence = %d %v, want 404", resp.StatusCode, body)
	}

	// The clock is fixed at 2026-09-01.
	resp, body = c.do(http.MethodPost, base+occID+"/snooze", map[string]any{"until": "2026-08-01T00:00:00Z"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("snooze into the past = %d %v, want 400", resp.StatusCode, body)
	}
	if detail, _ := body["error"].(map[string]any); detail["message"] != "snooze until 2026-08-01T00:00:00Z is not in the future" {
		t.Errorf("message = %v", detail["message"])
	}

	resp, body = c.do(http.MethodPost, base+occID+"/snooze", map[string]any{"days": 100000000})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("snooze for a hundred million days = %d %v, want 400", resp.StatusCode, body)
	}

	if resp, body := c.do(http.MethodPost, base+occID+"/skip", map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("skip = %d %v", resp.StatusCode, body)
	}
	resp, body = c.do(http.MethodPost, base+occID+"/snooze", map[string]any{"days": 1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("snooze a skipped occurrence = %d %v, want 400", resp.StatusCode, body)
	}
}
