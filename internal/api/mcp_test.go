package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/MysticRyuujin/upkeepd/internal/mcpbridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPManagesAssetsAndTasksWithUserToken(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	hh := c.createHousehold()
	_, created := c.do(http.MethodPost, "/api/v1/tokens", map[string]any{"name": "MCP", "scopes": []string{"read", "write"}})
	server, err := mcpbridge.New(c.server.URL, created["token"].(string), "test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "integration-test", Version: "test"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(name string, input map[string]any) any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError {
			t.Fatalf("%s: %s", name, text)
		}
		_, body, _ := strings.Cut(text, "\n")
		var decoded any
		if body != "" {
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatal(err)
			}
		}
		return decoded
	}
	me := call("get_context", map[string]any{}).(map[string]any)
	if me["user"].(map[string]any)["id"] != userID {
		t.Fatal("wrong token identity")
	}
	types := call("list_asset_types", map[string]any{"household_id": hh}).([]any)
	var typeID string
	for _, row := range types {
		typ := row.(map[string]any)
		if typ["name"] == "General" {
			typeID = typ["id"].(string)
		}
	}
	if typeID == "" {
		t.Fatal("General type missing")
	}
	asset := call("create_asset", map[string]any{"household_id": hh, "body": map[string]any{"name": "Garage door", "asset_type_id": typeID, "attributes": map[string]any{}}}).(map[string]any)
	task := call("create_task", map[string]any{"household_id": hh, "body": map[string]any{"title": "Inspect hinges", "asset_id": asset["id"], "schedule": map[string]any{"kind": "unscheduled", "all_day": true}}}).(map[string]any)
	call("update_task", map[string]any{"household_id": hh, "task_id": task["id"], "body": map[string]any{"notes": "North entrance"}})
	schedule := map[string]any{"kind": "one_time", "all_day": true, "due_on": "2026-10-01", "timezone": "UTC"}
	preview := call("preview_schedule", map[string]any{"household_id": hh, "body": schedule}).(map[string]any)
	if len(preview["dates"].([]any)) != 1 {
		t.Fatalf("preview = %v", preview)
	}
	call("replace_task_schedule", map[string]any{"household_id": hh, "task_id": task["id"], "body": schedule})
	detail := call("get_task", map[string]any{"household_id": hh, "task_id": task["id"]}).(map[string]any)
	if detail["task"].(map[string]any)["notes"] != "North entrance" {
		t.Fatal("update did not persist")
	}
	occ := detail["occurrences"].([]any)[0].(map[string]any)
	call("complete_occurrence", map[string]any{"household_id": hh, "occurrence_id": occ["id"], "body": map[string]any{"note": "Checked"}})
	detail = call("get_task", map[string]any{"household_id": hh, "task_id": task["id"]}).(map[string]any)
	if detail["occurrences"].([]any)[0].(map[string]any)["state"] != "completed" {
		t.Fatal("completion did not persist")
	}
}
