package api

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestWriteErrorMapsRefusedWrites(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	for name, want := range map[string]struct {
		method string
		sql    string
		status int
		code   string
	}{
		"missing reference":      {http.MethodPost, "23503", http.StatusNotFound, "not_found"},
		"delete of a row in use": {http.MethodDelete, "23503", http.StatusConflict, "in_use"},
		"restricted delete":      {http.MethodDelete, "23001", http.StatusConflict, "in_use"},
		"check":                  {http.MethodPost, "23514", http.StatusBadRequest, "invalid_input"},
		"numeric range":          {http.MethodPost, "22003", http.StatusBadRequest, "invalid_input"},
		// Any other refusal is still a server error.
		"serialization": {http.MethodPost, "40001", http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			err := fmt.Errorf("update task: %w", &pgconn.PgError{
				Code:           want.sql,
				Message:        `violates constraint "tasks_secret_name_check"`,
				ConstraintName: "tasks_secret_name_check",
				TableName:      "tasks",
			})

			rec := httptest.NewRecorder()
			writeError(rec, httptest.NewRequest(want.method, "/api/v1/x", nil), log, err)

			if rec.Code != want.status {
				t.Errorf("status = %d, want %d", rec.Code, want.status)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"code":"`+want.code+`"`) {
				t.Errorf("body = %s, want code %s", body, want.code)
			}
			if strings.Contains(body, "tasks") {
				t.Errorf("body names the table or the constraint: %s", body)
			}
		})
	}
}

// A service that names the cause keeps its own status and message.
func TestWriteErrorPrefersTheServiceMapping(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := fmt.Errorf("%w: %w", badRequest("the asset type does not belong to this household"),
		&pgconn.PgError{Code: "23503"})

	rec := httptest.NewRecorder()
	writeError(rec, httptest.NewRequest(http.MethodPost, "/api/v1/x", nil), log, err)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"bad_request"`) {
		t.Errorf("response = %d %s, want the 400 the service chose", rec.Code, rec.Body.String())
	}
}

func TestWriteErrorMapsEachSentinel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, want := range errorMappings {
		for _, sentinel := range want.sentinels {
			t.Run(sentinel.Error(), func(t *testing.T) {
				rec := httptest.NewRecorder()
				writeError(rec, httptest.NewRequest(http.MethodPost, "/api/v1/x", nil), log,
					fmt.Errorf("do the thing: %w", sentinel))

				if rec.Code != want.status {
					t.Errorf("status = %d, want %d", rec.Code, want.status)
				}
				var got errorEnvelope
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if got.Error.Code != want.code {
					t.Errorf("code = %q, want %q", got.Error.Code, want.code)
				}
				if got.Error.Field != want.field {
					t.Errorf("field = %q, want %q", got.Error.Field, want.field)
				}
				if want.text == nil && got.Error.Message != want.message {
					t.Errorf("message = %q, want %q", got.Error.Message, want.message)
				}
				if (want.retryAfter != nil) != (rec.Header().Get("Retry-After") != "") {
					t.Errorf("Retry-After = %q", rec.Header().Get("Retry-After"))
				}
			})
		}
	}
}
