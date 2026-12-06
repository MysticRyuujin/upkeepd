package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	apidocs "github.com/MysticRyuujin/upkeepd/api"
	documentation "github.com/MysticRyuujin/upkeepd/docs"
)

func documentationRoutes(r chi.Router, mount string) error {
	spec, err := apidocs.JSON(mount)
	if err != nil {
		return err
	}
	doc, err := apidocs.Document(mount)
	if err != nil {
		return err
	}
	specYAML, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	serve := func(contentType string, data []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", "no-cache")
			if r.Method != http.MethodHead {
				_, _ = w.Write(data)
			}
		}
	}
	r.Get("/openapi.json", serve("application/json", spec))
	r.Head("/openapi.json", serve("application/json", spec))
	r.Get("/openapi.yaml", serve("application/yaml", specYAML))
	r.Head("/openapi.yaml", serve("application/yaml", specYAML))
	for route, file := range map[string]string{
		"/llms.txt": "llms.txt", "/llms-full.txt": "LLM_GUIDE.md", "/api-guide.md": "API.md", "/known-issues.md": "KNOWN_ISSUES.md",
	} {
		data, err := documentation.Files.ReadFile(file)
		if err != nil {
			return err
		}
		data = []byte(strings.NewReplacer(
			"(LLM_GUIDE.md)", "("+mount+"/llms-full.txt)",
			"(KNOWN_ISSUES.md)", "("+mount+"/known-issues.md)",
			"(../api/openapi.yaml)", "("+mount+"/openapi.json)",
		).Replace(string(data)))
		r.Get(route, serve("text/plain; charset=utf-8", data))
		r.Head(route, serve("text/plain; charset=utf-8", data))
	}
	r.Get("/docs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, mount+"/api-docs.html", http.StatusFound)
	})
	return nil
}
