package api

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

// TestOpenAPIMatchesTheRoutes keeps api/openapi.yaml honest.
//
// The spec is the contract add-ons and scripts are written against, and a
// document that has quietly drifted from the router is worse than none: it
// describes an API that does not exist while looking authoritative.
func TestOpenAPIMatchesTheRoutes(t *testing.T) {
	c := newTestServer(t)

	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read the spec: %v", err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse the spec: %v", err)
	}

	methods := map[string]bool{
		http.MethodGet: true, http.MethodPost: true, http.MethodPut: true,
		http.MethodPatch: true, http.MethodDelete: true,
	}

	documented := map[string]bool{}
	for path, operations := range spec.Paths {
		for method := range operations {
			if upper := strings.ToUpper(method); methods[upper] {
				documented[upper+" /api/v1"+strings.TrimSuffix(path, "/")] = true
			}
		}
	}

	// Chi renders a catch-all as a trailing /*, which is the SPA handler
	// rather than an API operation.
	wildcard := regexp.MustCompile(`/\*$`)

	served := map[string]bool{}
	if err := chi.Walk(c.srv.router,
		func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if !methods[method] {
				return nil
			}
			route = wildcard.ReplaceAllString(route, "")
			if !strings.HasPrefix(route, "/api/v1") {
				return nil
			}
			served[method+" "+strings.TrimSuffix(route, "/")] = true
			return nil
		}); err != nil {
		t.Fatalf("walk the routes: %v", err)
	}

	var undocumented, phantom []string
	for route := range served {
		if !documented[route] {
			undocumented = append(undocumented, route)
		}
	}
	for route := range documented {
		if !served[route] {
			phantom = append(phantom, route)
		}
	}
	sort.Strings(undocumented)
	sort.Strings(phantom)

	for _, route := range undocumented {
		t.Errorf("served but not in openapi.yaml: %s", route)
	}
	for _, route := range phantom {
		t.Errorf("in openapi.yaml but not served: %s", route)
	}
}
