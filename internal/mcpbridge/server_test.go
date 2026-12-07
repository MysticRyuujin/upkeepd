package mcpbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testToken = "upk_testing-token-not-a-real-credential"
const testHousehold = "e98873fa-3142-42ce-b2ac-8b88fd602732"

func connect(t *testing.T, apiURL string, readOnly bool) (*mcp.ClientSession, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	server, err := New(apiURL, testToken, "test", readOnly, false)
	if err != nil {
		t.Fatal(err)
	}
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, ctx
}

func TestToolsUseTokenAndInstancePrefix(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/upkeep/api/v1/households/"+testHousehold+"/tasks" || r.Method != "POST" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("Cookie") != "" {
			t.Error("incorrect credentials")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["title"] != "Inspect garage" || r.ContentLength <= 0 {
			t.Errorf("unexpected body or length: %v, %d", body, r.ContentLength)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		w.Write([]byte(`{"id":"created-task"}`))
	}))
	defer api.Close()
	cs, ctx := connect(t, api.URL+"/upkeep", false)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "create_task", Arguments: map[string]any{
		"household_id": testHousehold, "body": map[string]any{"title": "Inspect garage", "schedule": map[string]any{"kind": "unscheduled"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || calls.Load() != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "created-task") {
		t.Fatalf("result = %+v, calls=%d", res, calls.Load())
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "create_task", Arguments: map[string]any{"household_id": testHousehold, "body": map[string]any{"title": "No schedule"}}})
	if err == nil && !res.IsError {
		t.Fatal("accepted missing schedule")
	}
	if calls.Load() != 1 {
		t.Fatal("invalid input reached API")
	}
}

func TestReadOnlyToolsAndResources(t *testing.T) {
	cs, ctx := connect(t, "https://upkeepd.example.com/prefix", true)
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range listed.Tools {
		names[tool.Name] = true
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("mutation tool %s in read-only mode", tool.Name)
		}
		encoded, _ := json.Marshal(tool)
		if strings.Contains(string(encoded), testToken) || strings.Contains(string(encoded), `"$ref"`) {
			t.Errorf("tool %s has a token or unresolved schema reference", tool.Name)
		}
	}
	if !names["get_context"] || !names["preview_schedule"] || names["create_task"] {
		t.Fatalf("tools = %v", names)
	}
	resource, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "upkeepd://guide"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resource.Contents[0].Text, "occurrence ID") {
		t.Fatal("guide lacks domain context")
	}
	spec, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "upkeepd://openapi"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(spec.Contents[0].Text, "/prefix/api/v1") {
		t.Fatal("OpenAPI lost mount prefix")
	}
}

func TestBridgeDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true) }))
	defer target.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	cs, ctx := connect(t, api.URL, false)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_context", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || leaked.Load() {
		t.Fatal("redirect followed or reported success")
	}
}

func TestBridgeReturnsErrorsWithoutToken(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "unauthenticated", "message": testToken}})
	}))
	defer api.Close()
	cs, ctx := connect(t, api.URL, false)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_context", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(res)
	if !res.IsError || strings.Contains(string(encoded), testToken) || !strings.Contains(string(encoded), "401") {
		t.Fatalf("result = %s", encoded)
	}
}

func TestConfigurationRejectsCredentialURLs(t *testing.T) {
	for _, raw := range []string{"", "file:///tmp/data", "https://user:secret@example.com", "https://example.com?token=secret", "https://example.com/#secret"} {
		if _, err := New(raw, testToken, "test", false, false); err == nil {
			t.Errorf("accepted invalid URL %q", raw)
		}
	}
	if _, err := New("https://example.com", "not-a-token", "test", false, false); err == nil {
		t.Fatal("accepted invalid token")
	}
}

func TestPlainHTTPNeedsLoopbackOrOptIn(t *testing.T) {
	if _, err := New("http://upkeepd.example.com", testToken, "test", false, false); err == nil {
		t.Error("accepted plain HTTP to a remote host")
	}
	if _, err := New("http://upkeepd.example.com", testToken, "test", false, true); err != nil {
		t.Errorf("plain HTTP with UPKEEPD_ALLOW_HTTP: %v", err)
	}
	for _, raw := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := New(raw, testToken, "test", false, false); err != nil {
			t.Errorf("plain HTTP to %s: %v", raw, err)
		}
	}
}

func TestLoopbackDialRefusesOtherAddresses(t *testing.T) {
	// The address is refused before a connection is attempted, so this needs
	// no network.
	conn, err := dialLoopback(context.Background(), "tcp", "1.1.1.1:80")
	if err == nil {
		conn.Close()
		t.Fatal("dialed a public address for a loopback URL")
	}
	if !strings.Contains(err.Error(), "no loopback address") {
		t.Fatalf("refused for another reason: %v", err)
	}
}
