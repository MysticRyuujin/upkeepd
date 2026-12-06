// Package web serves the compiled single-page application.
package web

import (
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// The all: prefix embeds the tracked static/.keep, which lets a fresh clone
// compile before the frontend is built into static/dist.
//
//go:embed all:static
var staticFS embed.FS

const unbuiltMessage = "This binary was built without its web interface. Run make web, then build again.\n"

// Handler serves the SPA from the binary. Unknown paths fall back to
// index.html so client-side routes survive a page reload, but paths that look
// like assets return 404 instead: serving HTML for a missing script gives a
// confusing MIME error rather than a clear miss.
func Handler(mountPath string) (http.Handler, error) {
	root, err := fs.Sub(staticFS, "static/dist")
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(root, "index.html")
	if errors.Is(err, fs.ErrNotExist) {
		return unbuilt(), nil
	}
	if err != nil {
		return nil, err
	}

	files := http.FileServer(http.FS(root))
	prefix := strings.TrimSuffix(mountPath, "/")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The shell references its assets relatively, so the mount path needs
		// its trailing slash: from "/upkeep" a browser would resolve
		// "./assets/app.js" to "/assets/app.js" and load nothing.
		if prefix != "" && r.URL.Path == prefix {
			target := *r.URL
			target.Path = prefix + "/"
			http.Redirect(w, r, target.RequestURI(), http.StatusMovedPermanently)
			return
		}

		upstream := strings.TrimPrefix(r.URL.Path, prefix)
		if upstream == "/api-docs.html" {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'self'; connect-src 'self'; img-src 'self' data:; object-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
			w.Header().Set("Cache-Control", "no-store")
		}
		if upstream == "" {
			upstream = "/"
		}

		if name := strings.TrimPrefix(upstream, "/"); name != "" {
			// fs.Stat rejects a non-canonical name with ErrInvalid rather than
			// ErrNotExist, so "//" and "a//b" must be screened out first or
			// they reach the 500 below. Nothing here can name a real file.
			if !fs.ValidPath(name) {
				http.NotFound(w, r)
				return
			}
			if _, err := fs.Stat(root, name); err == nil {
				serveFile(w, r, files, prefix)
				return
			} else if !errors.Is(err, fs.ErrNotExist) {
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if ext := path.Ext(name); ext != "" && ext != ".html" {
				http.NotFound(w, r)
				return
			}
		}

		// The shell must never be cached, or a deploy leaves browsers holding
		// an index that references asset names which no longer exist.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Write(index)
	}), nil
}

func serveFile(w http.ResponseWriter, r *http.Request, files http.Handler, prefix string) {
	// Vite emits content-hashed asset names, so a long immutable lifetime is
	// safe and keeps repeat loads off the network entirely.
	if strings.Contains(r.URL.Path, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if prefix != "" {
		http.StripPrefix(prefix, files).ServeHTTP(w, r)
		return
	}
	files.ServeHTTP(w, r)
}

// unbuilt answers for a binary compiled without the frontend, so the API
// stays usable in backend development and the page says what is missing.
func unbuilt() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(unbuiltMessage))
	})
}
