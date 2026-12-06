package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func requireBuild(t *testing.T) {
	t.Helper()
	if _, err := staticFS.ReadFile("static/dist/index.html"); err != nil {
		t.Skip("frontend build is not present")
	}
}

func TestHandlerServesRelativeAssetsUnderMountPath(t *testing.T) {
	requireBuild(t)
	h, err := Handler("/upkeep")
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/upkeep/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	if strings.Contains(body, `src="/assets/`) || strings.Contains(body, `href="/assets/`) {
		t.Fatal("app shell contains a root-relative asset URL")
	}
	if !strings.Contains(body, `src="./assets/`) || !strings.Contains(body, `href="./assets/`) {
		t.Fatal("app shell does not contain relative asset URLs")
	}
}

func TestBuiltClientUsesMountedAPIPath(t *testing.T) {
	assets, err := fs.Glob(staticFS, "static/dist/assets/app-*.js")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(assets) == 0 {
		t.Skip("frontend build is not present")
	}
	if len(assets) != 1 {
		t.Fatalf("got %d JavaScript bundles, want 1", len(assets))
	}
	body, err := staticFS.ReadFile(assets[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(body), "../api/v1") {
		t.Fatal("client API URL is not relative to the mounted asset path")
	}
}

func TestDocumentationPageHeaders(t *testing.T) {
	if _, err := staticFS.ReadFile("static/dist/api-docs.html"); err != nil {
		t.Skip("documentation build is not present")
	}
	for _, prefix := range []string{"", "/upkeep"} {
		h, err := Handler(prefix)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", prefix+"/api-docs.html", nil))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "swagger-ui") {
			t.Fatalf("documentation page = %d", w.Code)
		}
		policy := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(policy, "script-src 'self';") || !strings.Contains(policy, "style-src 'self' 'unsafe-inline';") {
			t.Fatalf("unexpected documentation policy: %s", policy)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("documentation page must not retain an old build")
		}
	}
}

// TestNonCanonicalPathsAreNotServerErrors guards a path that reached a 500:
// fs.Stat rejects a name like "/" or "a//b" with ErrInvalid rather than
// ErrNotExist, which fell through to the internal-error branch.
func TestNonCanonicalPathsAreNotServerErrors(t *testing.T) {
	requireBuild(t)
	h, err := Handler("")
	if err != nil {
		t.Fatalf("Handler: %v", err)
	}

	for _, target := range []string{"//", "///", "/assets//index.js", "/./", "/../etc/passwd"} {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://upkeepd.test"+target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code >= 500 {
				t.Errorf("GET %s = %d, want anything but a server error", target, rec.Code)
			}
		})
	}
}

func TestUnbuiltHandlerExplainsTheMissingFrontend(t *testing.T) {
	for _, target := range []string{"/", "/tasks", "/assets/app.js"} {
		rec := httptest.NewRecorder()
		unbuilt().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want 503", target, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "make web") {
			t.Errorf("GET %s does not say how to build the frontend", target)
		}
	}
}
