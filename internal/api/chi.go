package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// chiURLParam reads a path parameter. Wrapped so handlers do not import the
// router directly, which keeps it replaceable.
func chiURLParam(r *http.Request, name string) string {
	return chi.URLParam(r, name)
}
