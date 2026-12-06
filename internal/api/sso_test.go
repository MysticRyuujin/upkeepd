package api

import (
	"net/url"
	"strings"
	"testing"

	"github.com/MysticRyuujin/upkeepd/internal/config"
)

// A root-mounted instance is the ordinary case, and it is the one that broke:
// BaseURL carries no path, JoinPath supplies the trailing slash itself, and the
// old URL()+"/" landed the browser on "//" after a successful sign-in.
func TestSSOLandingURLHasNoDoubleSlash(t *testing.T) {
	for _, tc := range []struct {
		base    string
		landing string
	}{
		{"https://upkeep.example.com", "https://upkeep.example.com/"},
		{"https://upkeep.example.com/", "https://upkeep.example.com/"},
		{"https://home.example.com/upkeep", "https://home.example.com/upkeep/"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			u, err := url.Parse(tc.base)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			u.Path = strings.TrimSuffix(u.Path, "/")
			cfg := &config.Config{BaseURL: u}

			if got := cfg.URL("/"); got != tc.landing {
				t.Errorf("landing URL = %q, want %q", got, tc.landing)
			}
			if strings.Contains(strings.TrimPrefix(cfg.URL("/"), "https://"), "//") {
				t.Errorf("landing URL %q contains a double slash", cfg.URL("/"))
			}
		})
	}
}
