package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

func TestDocumentationRoutes(t *testing.T) {
	for _, prefix := range []string{"", "/upkeep"} {
		t.Run(prefix, func(t *testing.T) {
			r := chi.NewRouter()
			mount := func(r chi.Router) {
				if err := documentationRoutes(r, prefix); err != nil {
					t.Fatal(err)
				}
			}
			if prefix == "" {
				mount(r)
			} else {
				r.Route(prefix, mount)
			}
			for _, path := range []string{"/openapi.json", "/openapi.yaml", "/llms.txt", "/llms-full.txt", "/api-guide.md", "/known-issues.md"} {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest("GET", prefix+path, nil))
				if w.Code != 200 || w.Body.Len() == 0 {
					t.Fatalf("%s = %d", path, w.Code)
				}
				if path == "/openapi.json" || path == "/openapi.yaml" {
					var doc map[string]any
					decode := json.Unmarshal
					if path == "/openapi.yaml" {
						decode = yaml.Unmarshal
					}
					if err := decode(w.Body.Bytes(), &doc); err != nil {
						t.Fatal(err)
					}
					server := doc["servers"].([]any)[0].(map[string]any)["url"]
					if server != prefix+"/api/v1" {
						t.Fatalf("server = %v", server)
					}
				}
				if path == "/llms-full.txt" && !strings.Contains(w.Body.String(), "upkeepd mcp") {
					t.Fatal("missing MCP instructions")
				}
				head := httptest.NewRecorder()
				r.ServeHTTP(head, httptest.NewRequest("HEAD", prefix+path, nil))
				if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Type") != w.Header().Get("Content-Type") {
					t.Fatalf("HEAD %s = %d, body length %d", path, head.Code, head.Body.Len())
				}
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", prefix+"/docs", nil))
			if w.Code != http.StatusFound || w.Header().Get("Location") != prefix+"/api-docs.html" {
				t.Fatalf("docs redirect = %d %s", w.Code, w.Header().Get("Location"))
			}
		})
	}
}
