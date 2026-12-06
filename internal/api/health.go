package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

const healthCheckTimeout = 3 * time.Second

type healthResponse struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks,omitempty"`
}

// handleLive answers liveness. It touches no dependency on purpose: a
// database outage must not make the orchestrator kill and restart a process
// that is working correctly and waiting for the database to return.
func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

// handleReady answers readiness, and is where dependency failures belong.
//
// The isolation check is not optional. Postgres exempts superusers and table
// owners from row-level security, so an instance configured with the wrong
// role would serve every household's data to every user while looking
// perfectly healthy. Refusing traffic is the only safe response.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthCheckTimeout)
	defer cancel()

	checks := map[string]string{}
	status := http.StatusOK

	// The endpoint is unauthenticated, and the error text names hosts, roles,
	// and tables. The detail goes to the log.
	fail := func(name string, err error) {
		s.log.ErrorContext(r.Context(), "readiness check failed", "check", name, "error", err)
		checks[name] = "failed"
		status = http.StatusServiceUnavailable
	}

	if err := s.db.Ping(ctx); err != nil {
		fail("database", err)
		// The remaining checks all need the database, so stop here rather
		// than emitting three variations of the same failure.
		writeJSON(w, status, healthResponse{Status: "unavailable", Checks: checks})
		return
	}
	checks["database"] = "ok"

	if err := s.checkSchema(ctx); err != nil {
		fail("schema", err)
	} else {
		checks["schema"] = "ok"
	}

	if err := s.db.CheckIsolation(ctx); err != nil {
		fail("isolation", err)
	} else {
		checks["isolation"] = "ok"
	}

	body := healthResponse{Status: "ok", Checks: checks}
	if status != http.StatusOK {
		body.Status = "unavailable"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
