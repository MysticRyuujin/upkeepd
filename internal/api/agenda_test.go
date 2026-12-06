package api

import (
	"net/http"
	"testing"
)

// TestGlobalAgendaSpansHouseholds pins the model correction: a household is a
// sharing boundary, not a place. Switching household to see a different
// building was the confusion; locations are assets and the agenda covers all
// of them at once.
func TestGlobalAgendaSpansHouseholds(t *testing.T) {
	c := newTestServer(t)
	c.register()

	first := c.createHousehold()
	second := c.createHousehold()

	house := c.createAsset(first, map[string]any{"name": "The house"})
	boiler := c.createAsset(first, map[string]any{"name": "Boiler", "parent_id": house})
	truck := c.createAsset(second, map[string]any{"name": "The truck"})

	seed := func(household, title string, assetID *string) {
		body := map[string]any{
			"title":    title,
			"schedule": map[string]any{"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=WEEKLY"},
		}
		if assetID != nil {
			body["asset_id"] = *assetID
		}
		if resp, out := c.do(http.MethodPost, "/api/v1/households/"+household+"/tasks", body); resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %q: %d %v", title, resp.StatusCode, out)
		}
	}
	seed(first, "Bleed the boiler", &boiler)
	seed(second, "Oil change", &truck)
	seed(first, "Renew the passport", nil)
	if resp, out := c.do(http.MethodPost, "/api/v1/households/"+first+"/tasks", map[string]any{
		"title": "Organize the garage", "schedule": map[string]any{"kind": "unscheduled", "all_day": true},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create unscheduled task: %d %v", resp.StatusCode, out)
	}

	resp, body := c.do(http.MethodGet, "/api/v1/agenda?days=60", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("global agenda = %d %v", resp.StatusCode, body)
	}

	entries := body["entries"].([]any)
	found := map[string]map[string]any{}
	for _, raw := range entries {
		entry := raw.(map[string]any)
		title := entry["task"].(map[string]any)["title"].(string)
		found[title] = entry
	}

	for _, want := range []string{"Bleed the boiler", "Oil change", "Renew the passport"} {
		if _, ok := found[want]; !ok {
			t.Errorf("%q is missing from the global agenda", want)
		}
	}

	// A chore's location is the top-level ancestor of its asset, not the asset
	// itself, so the boiler reports the house it is in.
	if loc, _ := found["Bleed the boiler"]["location"].(map[string]any); loc == nil || loc["name"] != "The house" {
		t.Errorf("boiler location = %v, want The house", found["Bleed the boiler"]["location"])
	}
	// A top-level asset is its own location.
	if loc, _ := found["Oil change"]["location"].(map[string]any); loc == nil || loc["name"] != "The truck" {
		t.Errorf("oil change location = %v, want The truck", found["Oil change"]["location"])
	}
	// Belonging to no place is a real answer, not a gap.
	if _, ok := found["Renew the passport"]["location"]; ok {
		t.Errorf("a chore with no asset reported a location: %v", found["Renew the passport"]["location"])
	}

	// The filter values come back with the agenda, so a client never has to
	// walk the asset tree itself.
	locations := body["locations"].([]any)
	names := map[string]bool{}
	for _, raw := range locations {
		names[raw.(map[string]any)["name"].(string)] = true
	}
	if !names["The house"] || !names["The truck"] {
		t.Errorf("locations = %v, want the top-level assets of both households", names)
	}
	if names["Boiler"] {
		t.Error("a nested asset was offered as a location")
	}

	unscheduled := body["unscheduled"].([]any)
	if len(unscheduled) != 1 {
		t.Fatalf("unscheduled = %v, want one task", unscheduled)
	}
	if title := unscheduled[0].(map[string]any)["task"].(map[string]any)["title"]; title != "Organize the garage" {
		t.Errorf("unscheduled title = %v, want Organize the garage", title)
	}
}

func TestGlobalAgendaShowsOnlyYourOwnHouseholds(t *testing.T) {
	owner := newTestServer(t)
	owner.register()
	hh := owner.createHousehold()
	if resp, _ := owner.do(http.MethodPost, "/api/v1/households/"+hh+"/tasks", map[string]any{
		"title":    "Private chore",
		"schedule": map[string]any{"kind": "fixed", "local_time": "09:00", "rrule": "FREQ=WEEKLY"},
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed task failed")
	}

	stranger := newTestServer(t)
	stranger.register()
	stranger.createHousehold()

	_, body := stranger.do(http.MethodGet, "/api/v1/agenda?days=60", nil)
	for _, raw := range body["entries"].([]any) {
		title := raw.(map[string]any)["task"].(map[string]any)["title"]
		if title == "Private chore" {
			t.Fatal("the global agenda leaked another household's chore")
		}
	}
}

// TestMeterRegressionNeedsConfirmation covers the typo guard: a mistyped
// odometer is far more likely than a replaced one, and recording the drop
// silently rewrites the baseline every meter-driven forecast is built on.
func TestMeterRegressionNeedsConfirmation(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()
	truck := c.createAsset(hh, map[string]any{"name": "The truck"})

	_, meter := c.do(http.MethodPost, "/api/v1/households/"+hh+"/meters", map[string]any{
		"asset_id": truck, "name": "Odometer", "unit": "mi",
	})
	readings := "/api/v1/households/" + hh + "/meters/" + meter["id"].(string) + "/readings"

	if resp, _ := c.do(http.MethodPost, readings, map[string]any{"value": 48250}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first reading = %d", resp.StatusCode)
	}

	// 4825 is 48250 with a missing digit, which is the mistake this catches.
	resp, body := c.do(http.MethodPost, readings, map[string]any{"value": 4825})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("backwards reading = %d, want 409", resp.StatusCode)
	}
	if code := body["error"].(map[string]any)["code"]; code != "meter_went_backwards" {
		t.Errorf("code = %v, want meter_went_backwards", code)
	}
	// The message has to name the previous figure, or the user cannot tell
	// whether they mistyped.
	if msg, _ := body["error"].(map[string]any)["message"].(string); msg == "" {
		t.Error("the refusal did not say what the last reading was")
	}

	// Confirmed, it is recorded as a replaced counter.
	if resp, body := c.do(http.MethodPost, readings, map[string]any{
		"value": 4825, "confirm_reset": true,
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("confirmed reset = %d %v, want 201", resp.StatusCode, body)
	}

	// A higher reading was never in question.
	if resp, _ := c.do(http.MethodPost, readings, map[string]any{"value": 5000}); resp.StatusCode != http.StatusCreated {
		t.Errorf("a higher reading = %d, want 201", resp.StatusCode)
	}
}
