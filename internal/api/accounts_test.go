package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func TestRegistrationNeverGrantsAdmin(t *testing.T) {
	// The rule this replaces made the first row in users an administrator.
	// Registering is not an appointment, however empty the instance is.
	c := newTestServer(t)
	c.register()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if admin := me["user"].(map[string]any)["is_admin"]; admin != false {
		t.Fatalf("a registered account is_admin = %v, want false", admin)
	}
}

func TestAdminEndpointsRefuseNonAdmins(t *testing.T) {
	c := newTestServer(t)
	c.register()

	for _, path := range []string{"/api/v1/admin", "/api/v1/admin/accounts"} {
		if resp, _ := c.do(http.MethodGet, path, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s as a plain user = %d, want 403", path, resp.StatusCode)
		}
	}
}

func TestAdminCannotDisableTheirOwnAccount(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if me["user"].(map[string]any)["is_admin"] != true {
		t.Skip("this account is not the instance admin")
	}

	// Disabling yourself locks the instance out of its own admin screen with
	// no way back short of SQL.
	if resp, _ := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+userID,
		map[string]any{"disabled": true}); resp.StatusCode != http.StatusConflict {
		t.Errorf("self-disable = %d, want 409", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+userID,
		map[string]any{"is_admin": false}); resp.StatusCode != http.StatusConflict {
		t.Errorf("standing down as the last admin = %d, want 409", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodDelete, "/api/v1/admin/accounts/"+userID, nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("deleting your own account = %d, want 409", resp.StatusCode)
	}
}

func TestEmailFlowsRefuseWithoutARelay(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	// The test server has no SMTP configured, which is the ordinary state of a
	// fresh instance. Every flow that needs mail must say so rather than
	// accepting a request whose message would never arrive.
	cases := map[string]struct {
		method, path string
		body         any
	}{
		"invite": {
			http.MethodPost, "/api/v1/households/" + hh + "/invites",
			map[string]any{"email": "friend@example.com", "role": "member"},
		},
		"verification": {http.MethodPost, "/api/v1/auth/email/send-verification", nil},
		"test mail":    {http.MethodPost, "/api/v1/admin/mail/test", map[string]any{}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp, body := c.do(tc.method, tc.path, tc.body)
			if name == "test mail" && resp.StatusCode == http.StatusForbidden {
				t.Skip("this account is not the instance admin")
			}
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("status = %d %v, want 503", resp.StatusCode, body)
			}
			if code := body["error"].(map[string]any)["code"]; code != "mail_not_configured" {
				t.Errorf("code = %v, want mail_not_configured", code)
			}
		})
	}
}

func TestPasswordResetDoesNotRevealWhoHasAnAccount(t *testing.T) {
	c := newTestServer(t)

	// Accepted either way. Answering differently for a known address turns
	// this form into a way to enumerate accounts.
	resp, _ := c.do(http.MethodPost, "/api/v1/auth/password/forgot",
		map[string]any{"email": "nobody-at-all@example.com"})
	if resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusAccepted {
		t.Errorf("status = %d, want 202 or 503", resp.StatusCode)
	}
}

func TestSSOIsAbsentWhenNotConfigured(t *testing.T) {
	c := newTestServer(t)

	resp, body := c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth options = %d", resp.StatusCode)
	}
	sso := body["sso"].(map[string]any)
	if sso["enabled"] != false {
		t.Errorf("sso enabled = %v on an unconfigured instance", sso["enabled"])
	}
	if body["password_reset"] != false {
		t.Errorf("password_reset = %v with no relay", body["password_reset"])
	}

	// The start endpoint must refuse rather than redirect somewhere useless.
	if resp, _ := c.fetch(http.MethodGet, "/api/v1/auth/sso/start"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("sso start = %d, want 404", resp.StatusCode)
	}
}

func TestInvitePreviewRejectsAnUnknownToken(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if resp, _ := c.do(http.MethodGet, "/api/v1/invites/preview?token=not-a-real-token", nil); resp.StatusCode != http.StatusGone {
		t.Errorf("unknown invite token = %d, want 410", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodGet, "/api/v1/invites/preview", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing invite token = %d, want 400", resp.StatusCode)
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	_, household := c.do(http.MethodGet, "/api/v1/households/"+hh+"/", nil)
	if resp, body := c.do(http.MethodPatch, "/api/v1/households/"+hh+"/", map[string]any{
		"name": household["name"], "timezone": household["timezone"],
		"unit_system": household["unit_system"], "roll_overdue_events": true,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("enable roll_overdue_events = %d %v", resp.StatusCode, body)
	}

	home := c.createAsset(hh, map[string]any{"name": "The house"})
	hvac := c.createAsset(hh, map[string]any{
		"name": "HVAC", "parent_id": home,
		"asset_type_id": c.assetTypeID(hh, "HVAC"),
		"attributes":    map[string]any{"model_number": "XR14"},
	})

	resp, meter := c.do(http.MethodPost, "/api/v1/households/"+hh+"/meters", map[string]any{
		"asset_id": hvac, "name": "Hours", "unit": "h",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create meter = %d %v", resp.StatusCode, meter)
	}
	if resp, _ := c.do(http.MethodPost,
		"/api/v1/households/"+hh+"/meters/"+meter["id"].(string)+"/readings",
		map[string]any{"value": 1200}); resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("add reading = %d", resp.StatusCode)
	}

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Replace the filter",
		"asset_id": hvac,
		"schedule": map[string]any{"kind": "after_completion", "local_time": "09:00", "interval_days": 90},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, body)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}

	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", raw)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if warnings, _ := result["warnings"].([]any); len(warnings) > 0 {
		t.Errorf("import warnings: %v", warnings)
	}

	// The import lands in a NEW household, so it can never overwrite the one
	// it came from.
	newID := result["household_id"].(string)
	if newID == hh {
		t.Fatal("import reused the source household")
	}
	if got := result["assets"]; got != float64(2) {
		t.Errorf("imported assets = %v, want 2", got)
	}
	if got := result["tasks"]; got != float64(1) {
		t.Errorf("imported tasks = %v, want 1", got)
	}
	if got := result["meter_readings"]; got != float64(1) {
		t.Errorf("imported readings = %v, want 1", got)
	}

	// The tree survives the round trip.
	_, assets := c.doList(http.MethodGet, "/api/v1/households/"+newID+"/assets", nil)
	var parented int
	for _, a := range assets {
		if a["parent_id"] != nil {
			parented++
			if attrs, _ := a["attributes"].(map[string]any); attrs["model_number"] != "XR14" {
				t.Errorf("imported attributes = %v", attrs)
			}
		}
	}
	if parented != 1 {
		t.Errorf("%d imported assets have a parent, want 1", parented)
	}

	if _, imported := c.do(http.MethodGet, "/api/v1/households/"+newID+"/", nil); imported["roll_overdue_events"] != true {
		t.Errorf("imported roll_overdue_events = %v, want true", imported["roll_overdue_events"])
	}
}

func TestImportRejectsAnUnknownVersion(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if resp, _ := c.do(http.MethodPost, "/api/v1/households/import", map[string]any{
		"version":   999,
		"household": map[string]any{"name": "From the future", "timezone": "UTC"},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("future export version = %d, want 400", resp.StatusCode)
	}

	if resp, _ := c.doRaw(http.MethodPost, "/api/v1/households/import", "not json at all"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("garbage import = %d, want 400", resp.StatusCode)
	}
}

func TestExportIsOwnerOnly(t *testing.T) {
	owner := newTestServer(t)
	owner.register()
	hh := owner.createHousehold()

	stranger := newTestServer(t)
	stranger.register()

	if resp, _ := stranger.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("stranger exporting = %d, want 404", resp.StatusCode)
	}
}

func TestAdminAccountListCountsHouseholds(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	if me["user"].(map[string]any)["is_admin"] != true {
		t.Skip("this account is not the instance admin")
	}
	userID := me["user"].(map[string]any)["id"].(string)

	c.createHousehold()
	c.createHousehold()

	_, accounts := c.doList(http.MethodGet, "/api/v1/admin/accounts", nil)
	for _, account := range accounts {
		if account["id"] != userID {
			continue
		}
		// household_members is policy-protected, so an unscoped read of it
		// returns nothing and this quietly reported 0 for everybody.
		if got := account["household_count"]; got != float64(2) {
			t.Fatalf("household_count = %v, want 2", got)
		}
		return
	}
	t.Fatal("the admin account was not in its own account list")
}

// A former value is one whose field the type no longer declares. An export
// carries it, so the importer has to accept a key its type does not define, or
// any household that ever removed a field produces an unimportable file.
func TestExportWithFormerValuesImports(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	resp, assetType := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Boiler",
		"fields": []map[string]any{
			{"key": "brand", "label": "Brand", "type": "text"},
			{"key": "refrigerant", "label": "Refrigerant", "type": "text"},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create type = %d %v", resp.StatusCode, assetType)
	}
	hvac := assetType["id"].(string)

	id := c.createAsset(hh, map[string]any{
		"name": "Boiler", "asset_type_id": hvac,
		"attributes": map[string]any{"brand": "Vaillant", "refrigerant": "R410A"},
	})

	// Drop the field. The value stays on the asset as a former value.
	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+hvac, map[string]any{
		"name": "Boiler",
		"fields": []map[string]any{
			{"key": "brand", "label": "Brand", "type": "text"},
		},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("shrink the type = %d %v", resp.StatusCode, body)
	}

	resp, detail := c.do(http.MethodGet, "/api/v1/households/"+hh+"/assets/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get asset = %d", resp.StatusCode)
	}
	attrs := detail["asset"].(map[string]any)["attributes"].(map[string]any)
	if attrs["refrigerant"] != "R410A" {
		t.Fatalf("former value lost before export: %v", attrs)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}

	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", raw)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if warnings, _ := result["warnings"].([]any); len(warnings) > 0 {
		t.Errorf("import warnings: %v", warnings)
	}

	newID := result["household_id"].(string)
	_, assets := c.doList(http.MethodGet, "/api/v1/households/"+newID+"/assets", nil)
	var found bool
	for _, a := range assets {
		if a["name"] != "Boiler" {
			continue
		}
		found = true
		imported := a["attributes"].(map[string]any)
		if imported["refrigerant"] != "R410A" {
			t.Errorf("former value after the round trip = %v, want R410A", imported["refrigerant"])
		}
		if imported["brand"] != "Vaillant" {
			t.Errorf("active value after the round trip = %v, want Vaillant", imported["brand"])
		}
	}
	if !found {
		t.Error("the boiler did not survive the round trip")
	}
}

// Import does not enforce required fields: refusing the record would lose it.
// The asset lands and the result says how many arrived incomplete.
func TestImportKeepsAssetsMissingRequiredValues(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	resp, at := c.do(http.MethodPost, "/api/v1/households/"+hh+"/asset-types", map[string]any{
		"name": "Boat", "fields": []map[string]any{{"key": "hull_id", "label": "Hull ID", "type": "text"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create type = %d %v", resp.StatusCode, at)
	}
	boat := at["id"].(string)
	c.createAsset(hh, map[string]any{"name": "Dinghy", "asset_type_id": boat})

	// Now make the field required. The existing asset cannot satisfy it, and
	// the export still has to round trip.
	if resp, body := c.do(http.MethodPut, "/api/v1/households/"+hh+"/asset-types/"+boat, map[string]any{
		"name": "Boat",
		"fields": []map[string]any{
			{"key": "hull_id", "label": "Hull ID", "type": "text", "required": true},
		},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("require the field = %d %v", resp.StatusCode, body)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}

	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", raw)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if got := result["incomplete_assets"]; got != float64(1) {
		t.Errorf("incomplete_assets = %v, want 1", got)
	}
	if got := result["assets"]; got != float64(1) {
		t.Errorf("imported assets = %v, want 1", got)
	}
}

// A file may declare a field key the validator normalizes, because nothing
// stops a hand-edited or third-party export from capitalizing one. The stored
// type gets the normalized key, so the asset must be validated against that
// and not against the file's spelling.
func TestImportNormalizesFieldKeysBeforeValidating(t *testing.T) {
	c := newTestServer(t)
	c.register()

	doc := fmt.Sprintf(`{
	  "version": %d,
	  "exported_at": "2026-09-01T12:00:00Z",
	  "household": {"name": "Keyed", "timezone": "UTC", "locale": "en", "unit_system": "metric", "week_start": 1},
	  "task_categories": [],
	  "asset_types": [{
	    "ref": "t1", "name": "Car",
	    "fields": [{"key": "Make", "label": "Make", "type": "text", "required": true}]
	  }],
	  "assets": [{"ref": "a1", "name": "Estate", "asset_type_ref": "t1", "attributes": {"make": "Volvo"}}],
	  "meters": [], "tasks": [], "attachments": []
	}`, service.ExportVersion)

	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", doc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if warnings, _ := result["warnings"].([]any); len(warnings) > 0 {
		t.Errorf("import warnings: %v", warnings)
	}
	// The value satisfies the required field, so nothing is missing.
	if got := result["incomplete_assets"]; got != float64(0) {
		t.Errorf("incomplete_assets = %v, want 0: the value matches the stored key", got)
	}

	newID := result["household_id"].(string)
	_, types := c.doList(http.MethodGet, "/api/v1/households/"+newID+"/asset-types", nil)
	var stored string
	for _, at := range types {
		if at["name"] != "Car" {
			continue
		}
		fields := at["fields"].([]any)
		stored = fields[0].(map[string]any)["key"].(string)
	}
	if stored != "make" {
		t.Errorf("stored field key = %q, want the normalized %q", stored, "make")
	}

	_, assets := c.doList(http.MethodGet, "/api/v1/households/"+newID+"/assets", nil)
	var found bool
	for _, a := range assets {
		if a["name"] != "Estate" {
			continue
		}
		found = true
		if got := a["attributes"].(map[string]any)["make"]; got != "Volvo" {
			t.Errorf("make = %v, want Volvo", got)
		}
		if missing, _ := a["missing_details"].([]any); len(missing) > 0 {
			t.Errorf("missing_details = %v, want none", missing)
		}
	}
	if !found {
		t.Error("the imported asset is missing")
	}
}

// A duplicate row inside an import must not take the whole transaction with
// it. Postgres aborts a transaction at the first statement error, so the
// warn-and-continue paths have to run inside savepoints or the commit fails
// while the result still reports a partial success.
func TestImportSurvivesADuplicateRow(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	categories, _ := doc["task_categories"].([]any)
	if len(categories) == 0 {
		t.Skip("the export carries no task categories to duplicate")
	}
	// Same name, different ref: the household's case-insensitive unique index
	// rejects the second, which is the failure the savepoint has to contain.
	first, _ := categories[0].(map[string]any)
	clone := map[string]any{}
	for k, v := range first {
		clone[k] = v
	}
	clone["ref"] = "duplicate-ref"
	clone["seeded_slug"] = nil
	doc["task_categories"] = append(categories, clone)

	patched, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode export: %v", err)
	}

	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", string(patched))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	warnings, _ := result["warnings"].([]any)
	if len(warnings) == 0 {
		t.Error("the duplicate produced no warning")
	}
	// The rest of the import still landed, which is what the savepoint buys.
	if got, _ := result["task_categories"].(float64); int(got) != len(categories) {
		t.Errorf("imported categories = %v, want %d", got, len(categories))
	}
}

// The export carries a task's whole history, and completions is unique on
// occurrence_id, so every entry needs an occurrence of its own.
func TestImportRestoresSeveralCompletions(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Change the oil",
		"schedule": map[string]any{"kind": "after_completion", "local_time": "09:00", "interval_days": 180},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, body)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	tasks, _ := doc["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("exported %d tasks, want 1", len(tasks))
	}
	task, _ := tasks[0].(map[string]any)
	task["completions"] = []any{
		map[string]any{"performed_at": "2025-01-15T09:00:00Z", "note": "first"},
		map[string]any{"performed_at": "2025-07-15T09:00:00Z", "note": "second"},
		map[string]any{"performed_at": "2026-01-15T09:00:00Z", "note": "third"},
	}

	patched, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode export: %v", err)
	}
	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", string(patched))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if got, _ := result["completions"].(float64); int(got) != 3 {
		t.Errorf("restored completions = %v, want 3 (warnings: %v)", got, result["warnings"])
	}
}

// Online password guessing is bounded by counting failures. Recording one
// inside the transaction that then rolls back with ErrBadCredentials counts
// nothing, and the limit never engages however many guesses arrive.
func TestRepeatedWrongPasswordsAreThrottled(t *testing.T) {
	c := newTestServer(t)
	email := c.registerEmail()

	var lastStatus int
	for range 12 {
		resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": email, "password": "not-the-right-password",
		})
		lastStatus = resp.StatusCode
		if lastStatus == http.StatusTooManyRequests {
			break
		}
	}
	if lastStatus != http.StatusTooManyRequests {
		t.Fatalf("twelve wrong passwords ended with %d, want 429", lastStatus)
	}

	// The lockout has to hold against the real password too, or it is not a
	// lockout, it is a hint that the guess was close.
	resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("login while throttled = %d, want 429", resp.StatusCode)
	}
}

// Deleting a household enqueues a job to remove its attachment files. That job
// must not be tied to the household it is cleaning up after: the row is gone
// by the time it is written, so a foreign key to it fails the delete outright.
func TestDeleteHouseholdWithAttachments(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	asset := c.createAsset(hh, map[string]any{"name": "The house"})
	resp, body := c.upload(hh, "asset_id", asset, "manual.txt", "text/plain", "hello")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodDelete,
		"/api/v1/households/"+hh+"?confirm_name=Test%20House", nil)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete household = %d %v", resp.StatusCode, body)
	}
}

// A task's imported history has to move its schedule. The task is created
// before its completions are known, so its first occurrence lands at the
// import time; once the history arrives it belongs one interval after the last
// completion instead.
func TestImportedHistoryMovesTheNextDueDate(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Change the oil",
		"schedule": map[string]any{"kind": "after_completion", "local_time": "09:00", "interval_days": 30},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d %v", resp.StatusCode, body)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	tasks, _ := doc["tasks"].([]any)
	task, _ := tasks[0].(map[string]any)
	performed := time.Now().UTC().AddDate(0, 0, -10).Format(time.RFC3339)
	task["completions"] = []any{map[string]any{"performed_at": performed}}

	patched, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode export: %v", err)
	}
	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", string(patched))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}

	newID := result["household_id"].(string)
	_, entries := c.doList(http.MethodGet, "/api/v1/households/"+newID+"/tasks", nil)
	if len(entries) != 1 {
		t.Fatalf("imported %d tasks, want 1", len(entries))
	}

	var due time.Time
	if err := c.db.InHousehold(context.Background(), uuid.MustParse(newID), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT due_at FROM task_occurrences
			 WHERE household_id = $1 AND state IN ('planned','open','snoozed')
			 ORDER BY due_at LIMIT 1`, newID).Scan(&due)
	}); err != nil {
		t.Fatalf("read next occurrence: %v", err)
	}

	// Done 10 days ago on a 30 day interval, so it is due in about 20 days,
	// not at the moment of the import.
	if days := time.Until(due).Hours() / 24; days < 15 || days > 25 {
		t.Errorf("next due in %.0f days, want about 20 (anchored on the imported completion)", days)
	}
}

// A disabled administrator cannot sign in, so counting one as cover lets the
// last usable administrator be demoted and leaves nobody able to administer
// the instance.
func TestADisabledAdminDoesNotCountAsCover(t *testing.T) {
	c := newTestServer(t)
	first := c.register()
	// Granted directly: whether this account happened to be the first on the
	// instance depends on what else has run against this database.
	c.grantAdmin(first)

	// A second admin, then disabled, so only the first can actually sign in.
	second := c.registerEmail()
	var secondID string
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT id::text FROM users WHERE email = $1`, second).Scan(&secondID)
	}); err != nil {
		t.Fatalf("read second user: %v", err)
	}

	if resp, body := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+secondID,
		map[string]any{"is_admin": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("promote = %d %v", resp.StatusCode, body)
	}
	if resp, body := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+secondID,
		map[string]any{"disabled": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("disable = %d %v", resp.StatusCode, body)
	}

	// Now demoting the only admin who can sign in must be refused, even though
	// a disabled admin row still exists.
	resp, body := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+first,
		map[string]any{"is_admin": false})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("demoting the last usable admin = %d %v, want 409", resp.StatusCode, body)
	}
}

// One request that demotes and disables an administrator applies both. As
// two separate writes the disable would land first, and the demotion would
// then be refused for leaving one usable administrator.
func TestAdminPatchAppliesBothChangesTogether(t *testing.T) {
	c := newTestServer(t)
	first := c.register()
	c.grantAdmin(first)

	second := c.secondClient()
	secondID := second.register()
	c.grantAdmin(secondID)

	resp, body := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+secondID,
		map[string]any{"is_admin": false, "disabled": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("demote and disable = %d %v", resp.StatusCode, body)
	}
	if body["is_admin"] != false || body["disabled"] != true {
		t.Errorf("is_admin %v, disabled %v, want false and true", body["is_admin"], body["disabled"])
	}

	// A disabled administrator is not cover, so taking the role from one
	// while enabling the account leaves the same single usable administrator.
	c.grantAdmin(secondID)
	resp, body = c.do(http.MethodPatch, "/api/v1/admin/accounts/"+secondID,
		map[string]any{"is_admin": false, "disabled": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("demote and enable = %d %v", resp.StatusCode, body)
	}
	if body["is_admin"] != false || body["disabled"] != false {
		t.Errorf("is_admin %v, disabled %v, want false and false", body["is_admin"], body["disabled"])
	}
}

// Enabling the account again restores neither its tokens nor its sessions.
func TestDisablingAnAccountRevokesItsTokens(t *testing.T) {
	c := newTestServer(t)
	c.grantAdmin(c.register())

	second := c.secondClient()
	secondID := second.register()
	_, token := second.do(http.MethodPost, "/api/v1/tokens",
		map[string]any{"name": "automation", "scopes": []string{"read", "write"}})
	if resp, _ := second.bearer(http.MethodGet, "/api/v1/me", token["token"].(string)); resp.StatusCode != http.StatusOK {
		t.Fatalf("token before the disable = %d, want 200, so this tests nothing", resp.StatusCode)
	}

	for _, disabled := range []bool{true, false} {
		if resp, body := c.do(http.MethodPatch, "/api/v1/admin/accounts/"+secondID,
			map[string]any{"disabled": disabled}); resp.StatusCode != http.StatusOK {
			t.Fatalf("disabled %v = %d %v", disabled, resp.StatusCode, body)
		}
	}

	if resp, _ := second.bearer(http.MethodGet, "/api/v1/me", token["token"].(string)); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("token after disable and enable = %d, want 401", resp.StatusCode)
	}
	if resp, _ := second.do(http.MethodGet, "/api/v1/me", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("session after disable and enable = %d, want 401", resp.StatusCode)
	}
}

func TestAdminTestMailAcceptsNoBody(t *testing.T) {
	c := newTestServer(t)
	c.grantAdmin(c.register())

	// No relay is configured, so reaching the mailer is a 503. A 400 means
	// the missing body was refused before that.
	resp, body := c.do(http.MethodPost, "/api/v1/admin/mail/test", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("test mail with no body = %d %v, want 503", resp.StatusCode, body)
	}
}

// An outage is not a guess. Recording a transient failure as a wrong password
// lets a database wobble spend an account's whole throttle budget.
func TestOnlyWrongPasswordsCountAgainstTheThrottle(t *testing.T) {
	c := newTestServer(t)
	email := c.registerEmail()

	// Well-formed requests that are refused for reasons other than the
	// password must leave the budget alone.
	for range 20 {
		if resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
			"email": "nobody-" + uuid.NewString() + "@example.com", "password": "whatever-long-enough",
		}); resp.StatusCode == http.StatusTooManyRequests {
			t.Fatal("guesses against other accounts consumed this account's budget")
		}
	}

	// The real account still signs in.
	resp, body := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-long-enough-password",
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("login = %d %v, want 200", resp.StatusCode, body)
	}
}

// TestInviteCannotOutrankTheInviter closes the third way into a household.
// Changing a role and removing a member both refuse to act above the actor's
// rank; an invitation is the one that did not, so a household admin could
// invite themselves at a second address as an owner and outrank everybody.
func TestInviteCannotOutrankTheInviter(t *testing.T) {
	c := newTestServer(t)

	owner := c.register()
	householdID := c.createHousehold()

	// A second account, made an admin of the same household.
	other := c.secondClient()
	otherID := other.register()

	// Put them in as an admin through the registry, which is the only route
	// that adds a member without an invitation.
	c.grantAdmin(owner)
	resp, body := c.do(http.MethodPost,
		"/api/v1/admin/households/"+householdID+"/members",
		map[string]any{"user_id": otherID, "role": "admin"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add admin: %d %v", resp.StatusCode, body)
	}

	// An admin may invite a member or another admin.
	for _, role := range []string{"member", "admin"} {
		resp, body := other.do(http.MethodPost,
			"/api/v1/households/"+householdID+"/invites",
			map[string]any{"email": uuid.NewString() + "@example.com", "role": role})
		// Mail is unconfigured in tests, so the refusal to look for is the
		// authorization one rather than a success.
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			t.Errorf("an admin was refused inviting a %s: %d %v", role, resp.StatusCode, body)
		}
	}

	// It may not invite an owner.
	resp, body = other.do(http.MethodPost,
		"/api/v1/households/"+householdID+"/invites",
		map[string]any{"email": uuid.NewString() + "@example.com", "role": "owner"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("an admin invited an owner: %d %v, want the forbidden 404", resp.StatusCode, body)
	}
}

// TestExportImportCarriesLinks closes a silent loss.
//
// The export wrote every attachment into the document and the import ignored
// them entirely. A stored file cannot come back that way, because its bytes
// travel beside the document rather than in it, but a link is only a URL: it
// was written out and then dropped, so the record went with it.
func TestExportImportCarriesLinks(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	asset := c.createAsset(hh, map[string]any{"name": "Furnace"})

	if resp, body := c.do(http.MethodPost, "/api/v1/households/"+hh+"/attachment-links", map[string]any{
		"asset_id": asset,
		"url":      "https://example.com/manual.pdf",
		"title":    "Manual",
		"note":     "Section 4 covers the filter.",
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add link = %d %v", resp.StatusCode, body)
	}

	// A stored file alongside it, which cannot survive and must be reported
	// rather than passed over in silence.
	if resp, body := c.upload(hh, "asset_id", asset, "plate.txt", "text/plain", "XR14"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %v", resp.StatusCode, body)
	}

	exportResp, raw := c.fetch(http.MethodGet, "/api/v1/households/"+hh+"/export")
	if exportResp.StatusCode != http.StatusOK {
		t.Fatalf("export = %d", exportResp.StatusCode)
	}
	resp, result := c.doRaw(http.MethodPost, "/api/v1/households/import", raw)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %v", resp.StatusCode, result)
	}
	if got := result["links"]; got != float64(1) {
		t.Errorf("imported links = %v, want 1", got)
	}
	if got := result["skipped_files"]; got != float64(1) {
		t.Errorf("skipped files = %v, want 1", got)
	}

	into := result["household_id"].(string)
	resp, listed := c.doList(http.MethodGet, "/api/v1/households/"+into+"/attachments", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list attachments = %d", resp.StatusCode)
	}
	var links int
	for _, m := range listed {
		if m["is_link"] == true {
			links++
			if m["link_url"] != "https://example.com/manual.pdf" {
				t.Errorf("link_url = %v", m["link_url"])
			}
			if m["title"] != "Manual" {
				t.Errorf("title = %v", m["title"])
			}
		}
	}
	if links != 1 {
		t.Errorf("links in the imported household = %d, want 1", links)
	}
}

// seedEmailedToken writes a reset or confirmation link straight to the table,
// for the same reason seedInvite does: the test server has no mail relay.
func (c *client) seedEmailedToken(purpose, userID, sentTo string) string {
	c.t.Helper()
	secret, hash, err := auth.NewToken()
	if err != nil {
		c.t.Fatalf("new token: %v", err)
	}
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`INSERT INTO auth_tokens (token_hash, purpose, user_id, email, expires_at)
			 VALUES ($1, $2::token_purpose, $3, $4, now() + interval '1 hour')`,
			hash, purpose, userID, sentTo)
		return err
	}); err != nil {
		c.t.Fatalf("seed %s token: %v", purpose, err)
	}
	return secret
}

func (c *client) me() map[string]any {
	c.t.Helper()
	resp, body := c.do(http.MethodGet, "/api/v1/me", nil)
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("me = %d %v", resp.StatusCode, body)
	}
	return body["user"].(map[string]any)
}

// squat registers an account, moves it to an address its owner cannot read,
// and keeps an API token. The test server has no relay, so the address applies
// at once and stays unconfirmed.
func (c *client) squat(address string) (userID, token string) {
	c.t.Helper()
	userID = c.register()
	resp, body := c.do(http.MethodPatch, "/api/v1/me", map[string]any{"email": address})
	if resp.StatusCode != http.StatusOK || body["email_verified"] != false {
		c.t.Fatalf("change email = %d %v", resp.StatusCode, body)
	}
	resp, body = c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "kept", "scopes": []string{"admin"},
	})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create token = %d %v", resp.StatusCode, body)
	}
	return userID, body["token"].(string)
}

func (c *client) mustBeLockedOut(address, token string) {
	c.t.Helper()
	if resp, _ := c.do(http.MethodGet, "/api/v1/me", nil); resp.StatusCode != http.StatusUnauthorized {
		c.t.Errorf("the earlier session still works: %d, want 401", resp.StatusCode)
	}
	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusUnauthorized {
		c.t.Errorf("the earlier API token still works: %d, want 401", resp.StatusCode)
	}
	if resp, _ := c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": address, "password": "a-long-enough-password",
	}); resp.StatusCode != http.StatusUnauthorized {
		c.t.Errorf("the earlier password still works: %d, want 401", resp.StatusCode)
	}
}

// An account can name any address while no relay can confirm it. When the
// person who really holds that address arrives through the identity provider,
// they get the account and whoever set it up keeps no way in.
func TestSSOToAnUnverifiedAccountRevokesItsCredentials(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()

	victim := "victim-" + uuid.NewString() + "@example.com"
	squatterID, token := c.squat(victim)

	user, created, err := c.srv.accounts.LinkOIDC(ctx, auth.Claims{
		Issuer: "https://idp.example", Subject: "victim-" + uuid.NewString(),
		Email: victim, EmailVerified: true, Name: "Victim",
	}, true, config.Access{Registration: config.RegistrationInvite}, "")
	if err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	if created || user.ID.String() != squatterID {
		t.Fatalf("linked to %s (created=%v), want the existing account %s", user.ID, created, squatterID)
	}
	if !user.EmailVerifiedAt.Valid {
		t.Error("the address the provider vouched for is still unconfirmed")
	}
	c.mustBeLockedOut(victim, token)

	// The person the provider vouched for does get in.
	if _, err := c.srv.accounts.StartSession(ctx, user, netip.Addr{}, "test"); err != nil {
		t.Errorf("StartSession for the linked user: %v", err)
	}
}

// A sign-in that verified its credential before the reset must not open a
// session after it. The account row it read carries the old epoch.
func TestSignInAcrossACredentialResetOpensNoSession(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()

	victim := "victim-" + uuid.NewString() + "@example.com"
	squatterID, _ := c.squat(victim)

	before := c.userRow(squatterID)

	if _, _, err := c.srv.accounts.LinkOIDC(ctx, auth.Claims{
		Issuer: "https://idp.example", Subject: "victim-" + uuid.NewString(),
		Email: victim, EmailVerified: true,
	}, true, config.Access{Registration: config.RegistrationInvite}, ""); err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	if _, err := c.srv.accounts.StartSession(ctx, before, netip.Addr{}, "test"); !errors.Is(err, service.ErrSessionInvalid) {
		t.Fatalf("StartSession with the account as read before the reset = %v, want ErrSessionInvalid", err)
	}
}

// The cross-household form of the same squat: the address belongs to somebody
// about to be invited, and the kept token would read the household they join.
func TestSquattedInviteeAddressGivesNoHouseholdAccess(t *testing.T) {
	owner := newTestServer(t)
	owner.register()
	hh := owner.createHousehold()
	ctx := context.Background()

	invitee := "invitee-" + uuid.NewString() + "@example.com"
	squatter := owner.secondClient()
	_, token := squatter.squat(invitee)

	invite := owner.seedInvite(hh, invitee, "member")
	user, _, err := owner.srv.accounts.LinkOIDC(ctx, auth.Claims{
		Issuer: "https://idp.example", Subject: "invitee-" + uuid.NewString(),
		Email: invitee, EmailVerified: true,
	}, true, config.Access{Registration: config.RegistrationInvite}, invite)
	if err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	if _, err := owner.srv.enrollment.AcceptInvite(ctx, invite, user); err != nil {
		t.Fatalf("AcceptInvite: %v", err)
	}

	resp, _ := squatter.bearer(http.MethodGet, "/api/v1/households/"+hh+"/tasks", token)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the squatter's token read the household: %d, want 401", resp.StatusCode)
	}
}

// A reset link is the first proof anybody has given of an unconfirmed address,
// so it takes the account from whoever set the address.
func TestPasswordResetOnAnUnverifiedAccountRevokesItsCredentials(t *testing.T) {
	c := newTestServer(t)

	victim := "victim-" + uuid.NewString() + "@example.com"
	squatterID, token := c.squat(victim)
	link := c.seedEmailedToken("password_reset", squatterID, victim)

	owner := c.secondClient()
	if resp, body := owner.do(http.MethodPost, "/api/v1/auth/password/reset", map[string]any{
		"token": link, "password": "the-real-owners-password",
	}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("reset = %d %v", resp.StatusCode, body)
	}
	c.mustBeLockedOut(victim, token)

	resp, body := owner.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": victim, "password": "the-real-owners-password",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login with the new password = %d %v", resp.StatusCode, body)
	}
	if verified := owner.me()["email_verified"]; verified != true {
		t.Errorf("email_verified = %v after the reset link was followed, want true", verified)
	}
}

// On a confirmed account a reset is the owner's own, so only what a stolen
// password could have minted goes: sessions and API tokens.
func TestPasswordResetRevokesAPITokens(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	email := c.me()["email"].(string)
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return dbgen.New(tx).MarkEmailVerified(context.Background(), uuid.MustParse(userID))
	}); err != nil {
		t.Fatalf("mark verified: %v", err)
	}
	c.enrolTOTP()

	resp, body := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{
		"name": "script", "scopes": []string{"read"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create token = %d %v", resp.StatusCode, body)
	}
	token := body["token"].(string)

	link := c.seedEmailedToken("password_reset", userID, email)
	if resp, body := c.do(http.MethodPost, "/api/v1/auth/password/reset", map[string]any{
		"token": link, "password": "a-brand-new-password",
	}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("reset = %d %v", resp.StatusCode, body)
	}

	if resp, _ := c.bearer(http.MethodGet, "/api/v1/me", token); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("API token after a reset = %d, want 401", resp.StatusCode)
	}
	// The second factor stays: this account's address was already proved.
	resp, body = c.do(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": email, "password": "a-brand-new-password",
	})
	if resp.StatusCode != http.StatusOK || body["second_factor_required"] != true {
		t.Errorf("login after a reset = %d %v, want the second factor still required", resp.StatusCode, body)
	}
}

// An invitation at a lower role, accepted by somebody already in the
// household, must leave their role alone.
func TestAcceptingAnInviteDoesNotChangeAnExistingRole(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	email := c.me()["email"].(string)

	invite := c.seedInvite(hh, email, "member")
	resp, body := c.do(http.MethodPost, "/api/v1/invites/accept", map[string]any{"token": invite})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("accept as an existing member = %d %v, want 409", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "already_member" {
		t.Errorf("code = %v, want already_member", code)
	}

	_, me := c.do(http.MethodGet, "/api/v1/me", nil)
	for _, entry := range me["households"].([]any) {
		household := entry.(map[string]any)
		if household["household_id"] == hh && household["role"] != "owner" {
			t.Errorf("role = %v after the invitation, want owner", household["role"])
		}
	}
}

// userRow reads an account as a request would have it after authenticating.
func (c *client) userRow(userID string) dbgen.User {
	c.t.Helper()
	var user dbgen.User
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		var err error
		user, err = dbgen.New(tx).GetUserByID(context.Background(), uuid.MustParse(userID))
		return err
	}); err != nil {
		c.t.Fatalf("read user: %v", err)
	}
	return user
}

// whileUserLocked orders two transactions without a sleep. It locks the
// account, applies change, starts waiter, and commits only once another
// backend is waiting on this transaction. So waiter did every read it does
// before taking the lock against the state from before change.
func (c *client) whileUserLocked(userID string, change func(*dbgen.Queries) error, waiter func()) {
	c.t.Helper()
	ctx := context.Background()
	done := make(chan struct{})
	started := false

	err := c.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, uuid.MustParse(userID)); err != nil {
			return err
		}
		if err := change(q); err != nil {
			return err
		}
		var xid string
		if err := tx.QueryRow(ctx, `SELECT txid_current()::text`).Scan(&xid); err != nil {
			return err
		}

		started = true
		go func() {
			defer close(done)
			waiter()
		}()

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var waiting int
			if err := c.db.Unscoped(ctx, func(other pgx.Tx) error {
				return other.QueryRow(ctx,
					`SELECT count(*) FROM pg_locks
					 WHERE NOT granted AND locktype = 'transactionid' AND transactionid::text = $1`,
					xid).Scan(&waiting)
			}); err != nil {
				return err
			}
			if waiting > 0 {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return errors.New("nothing waited for the account lock")
	})
	if started {
		<-done
	}
	if err != nil {
		c.t.Fatalf("whileUserLocked: %v", err)
	}
}

// revoke is what a credential reset does to the rows these tests look at.
func revoke(q *dbgen.Queries, userID string) error {
	ctx := context.Background()
	id := uuid.MustParse(userID)
	if err := q.DeleteUserOIDCIdentities(ctx, id); err != nil {
		return err
	}
	return q.BumpCredentialEpoch(ctx, id)
}

// The session insert must wait for a reset that holds the account, and then
// see the epoch the reset left.
func TestSessionInsertWaitsForACredentialReset(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	before := c.userRow(userID)

	var err error
	c.whileUserLocked(userID,
		func(q *dbgen.Queries) error { return revoke(q, userID) },
		func() {
			_, err = c.srv.accounts.StartSession(context.Background(), before, netip.Addr{}, "test")
		})
	if !errors.Is(err, service.ErrSessionInvalid) {
		t.Fatalf("StartSession across a reset = %v, want ErrSessionInvalid", err)
	}
}

// A sign-in that read its linked identity just before a reset deleted it must
// not put the identity back.
func TestSSOAcrossACredentialResetDoesNotRelinkTheIdentity(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()
	access := config.Access{Registration: config.RegistrationOpen}
	claims := auth.Claims{
		Issuer: "https://idp.example", Subject: "sub-" + uuid.NewString(),
		Email: "linked-" + uuid.NewString() + "@example.com", EmailVerified: true,
	}
	user, _, err := c.srv.accounts.LinkOIDC(ctx, claims, true, access, "")
	if err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}
	userID := user.ID.String()

	c.whileUserLocked(userID,
		func(q *dbgen.Queries) error { return revoke(q, userID) },
		func() { _, _, err = c.srv.accounts.LinkOIDC(ctx, claims, true, access, "") })
	if !errors.Is(err, service.ErrSessionInvalid) {
		t.Fatalf("LinkOIDC across a reset = %v, want ErrSessionInvalid", err)
	}

	var identities int64
	if err := c.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		identities, err = dbgen.New(tx).CountOIDCIdentities(ctx, user.ID)
		return err
	}); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	if identities != 0 {
		t.Errorf("the account has %d linked identities after the reset, want 0", identities)
	}
}

// The provider vouches for one address. An account that moved off it while
// the sign-in was in flight is not the account that claim is about.
func TestSSOAcrossAnAddressChangeLinksNothing(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()
	userID := c.register()
	claimed := c.me()["email"].(string)

	var err error
	c.whileUserLocked(userID,
		func(q *dbgen.Queries) error {
			_, err := q.UpdateEmail(ctx, dbgen.UpdateEmailParams{
				ID: uuid.MustParse(userID), Email: "moved-" + claimed,
			})
			return err
		},
		func() {
			_, _, err = c.srv.accounts.LinkOIDC(ctx, auth.Claims{
				Issuer: "https://idp.example", Subject: "sub-" + uuid.NewString(),
				Email: claimed, EmailVerified: true,
			}, true, config.Access{Registration: config.RegistrationOpen}, "")
		})
	if !errors.Is(err, service.ErrSessionInvalid) {
		t.Fatalf("LinkOIDC across an address change = %v, want ErrSessionInvalid", err)
	}

	// Untouched: still signed in, and the new address still unconfirmed.
	if me := c.me(); me["email"] != "moved-"+claimed || me["email_verified"] != false {
		t.Errorf("after the refused sign-in: email = %v, email_verified = %v", me["email"], me["email_verified"])
	}
}

// A request that authenticated before a reset carries the old epoch. It must
// not leave a credential on the account the reset just cleared.
func TestCredentialWritesAfterAResetAreRefused(t *testing.T) {
	c := newTestServer(t)
	ctx := context.Background()

	victim := "victim-" + uuid.NewString() + "@example.com"
	squatterID, _ := c.squat(victim)
	before := c.userRow(squatterID)

	linked, _, err := c.srv.accounts.LinkOIDC(ctx, auth.Claims{
		Issuer: "https://idp.example", Subject: "victim-" + uuid.NewString(),
		Email: victim, EmailVerified: true,
	}, true, config.Access{Registration: config.RegistrationInvite}, "")
	if err != nil {
		t.Fatalf("LinkOIDC: %v", err)
	}

	writes := map[string]func(dbgen.User) error{
		"API token": func(u dbgen.User) error {
			_, err := c.srv.accounts.CreateAPIToken(ctx, u, "late", []string{"admin"}, time.Time{})
			return err
		},
		"TOTP begin": func(u dbgen.User) error {
			_, err := c.srv.accounts.BeginTOTP(ctx, u)
			return err
		},
		"TOTP confirm": func(u dbgen.User) error {
			_, err := c.srv.accounts.ConfirmTOTP(ctx, u, "000000")
			return err
		},
		"password change": func(u dbgen.User) error {
			return c.srv.accounts.ChangePassword(ctx, service.Session{User: u},
				"a-long-enough-password", "another-long-password")
		},
		"email change": func(u dbgen.User) error {
			_, err := c.srv.profiles.Update(ctx, u, nil, new("late-"+victim), false)
			return err
		},
	}
	for name, write := range writes {
		if err := write(before); !errors.Is(err, service.ErrSessionInvalid) {
			t.Errorf("%s with the account as read before the reset = %v, want ErrSessionInvalid", name, err)
		}
	}

	// The same writes are open to a request that authenticated afterwards.
	if err := writes["API token"](linked); err != nil {
		t.Errorf("API token for the linked user: %v", err)
	}
	if err := writes["email change"](linked); err != nil {
		t.Errorf("email change for the linked user: %v", err)
	}
}
