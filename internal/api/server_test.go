package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// The four routes that move a file must not sit under the 30 second request
// timeout, and nothing else may be without it.
func TestOnlyTransferRoutesEscapeTheRequestTimeout(t *testing.T) {
	c := newTestServer(t)

	// Every closure a middleware constructor returns shares one code pointer.
	pointer := func(mw func(http.Handler) http.Handler) uintptr { return reflect.ValueOf(mw).Pointer() }
	timeout, transfer := pointer(middleware.Timeout(time.Second)), pointer(transferDeadline)

	var transfers []string
	err := chi.Walk(c.srv.router, func(
		method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler,
	) error {
		timed := slices.ContainsFunc(mws, func(mw func(http.Handler) http.Handler) bool { return pointer(mw) == timeout })
		extended := slices.ContainsFunc(mws, func(mw func(http.Handler) http.Handler) bool { return pointer(mw) == transfer })
		switch {
		case timed && extended:
			t.Errorf("%s %s carries both the request timeout and the transfer deadline", method, route)
		case extended:
			transfers = append(transfers, method+" "+route)
		case !timed:
			t.Errorf("%s %s carries no timeout", method, route)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	slices.Sort(transfers)
	want := []string{
		"GET /api/v1/households/{householdID}/attachments/{attachmentID}",
		"GET /api/v1/households/{householdID}/export",
		"POST /api/v1/households/import",
		"POST /api/v1/households/{householdID}/attachments",
	}
	if !slices.Equal(transfers, want) {
		t.Errorf("routes with the transfer deadline:\n%s\nwant:\n%s",
			strings.Join(transfers, "\n"), strings.Join(want, "\n"))
	}
}

// The server's read timeout covers the whole request, so without the extended
// deadline a body that arrives slowly is cut off whatever the handler allows.
func TestTransferDeadlineOutlastsTheServerReadTimeout(t *testing.T) {
	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestTimeout)
			return
		}
		_, _ = w.Write(body)
	})

	slowPost := func(t *testing.T, handler http.Handler) int {
		t.Helper()
		ts := httptest.NewUnstartedServer(handler)
		ts.Config.ReadTimeout = 100 * time.Millisecond
		ts.Start()
		defer ts.Close()

		pr, pw := io.Pipe()
		go func() {
			time.Sleep(400 * time.Millisecond)
			_, _ = pw.Write([]byte("late"))
			_ = pw.Close()
		}()
		resp, err := http.Post(ts.URL, "text/plain", pr)
		if err != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}

	if status := slowPost(t, read); status == http.StatusOK {
		t.Fatal("the slow body was read without the middleware, so this test proves nothing")
	}
	if status := slowPost(t, transferDeadline(read)); status != http.StatusOK {
		t.Errorf("slow upload behind transferDeadline = %d, want 200", status)
	}
}

func TestUnknownAPIRoutesAnswerInTheErrorEnvelope(t *testing.T) {
	c := newTestServer(t)
	c.register()
	hh := c.createHousehold()

	for _, path := range []string{"/api/v1/nope", "/api/v1/households/" + hh + "/nope"} {
		resp, body := c.do(http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
		if detail, _ := body["error"].(map[string]any); detail["code"] != "not_found" {
			t.Errorf("GET %s body = %v, want the not_found envelope", path, body)
		}
	}

	resp, body := c.do(http.MethodDelete, "/api/v1/version", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("DELETE /api/v1/version = %d, want 405", resp.StatusCode)
	}
	if detail, _ := body["error"].(map[string]any); detail["code"] != "method_not_allowed" {
		t.Errorf("body = %v, want the method_not_allowed envelope", body)
	}
	if allow := resp.Header.Values("Allow"); !slices.Equal(allow, []string{http.MethodGet}) {
		t.Errorf("Allow = %v, want GET", allow)
	}

	// A path outside the API is the single-page app's to answer.
	resp, raw := c.fetch(http.MethodGet, "/some/page")
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("GET /some/page = %d %s, want the app, not the API's error", resp.StatusCode, raw)
	}
}
