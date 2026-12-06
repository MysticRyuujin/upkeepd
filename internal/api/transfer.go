package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// maxImportBytes bounds an uploaded export. Generous for a household of
// chores, small enough that a hostile upload cannot exhaust memory.
const maxImportBytes = 32 << 20

// handleExportHousehold writes the whole household as a JSON document.
//
// Owner-only: an export is every note, every address, and every serial number
// in one file, which is a different thing from being able to read them one
// screen at a time.
func (s *Server) handleExportHousehold(w http.ResponseWriter, r *http.Request) {
	householdID, _, err := s.householdAsMember(r, dbgen.MemberRoleOwner)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	doc, err := s.transfer.Export(r.Context(), householdID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	filename := fmt.Sprintf("upkeepd-%s-%s.json",
		slugify(doc.Household.Name), time.Now().UTC().Format("20060102"))

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		// The status is already written, so this can only be logged.
		s.log.ErrorContext(r.Context(), "export encode failed", "error", err)
	}
}

// handleImportHousehold reads an export into a brand new household.
//
// Never a merge into an existing one: merging needs a collision rule for every
// record type, and a wrong one silently corrupts data somebody trusted enough
// to keep a backup of.
func (s *Server) handleImportHousehold(w http.ResponseWriter, r *http.Request) {
	sess, _ := CurrentSession(r.Context())

	// An import is a household creation with a file attached, so the same
	// policy applies. Gating only the empty-household route would leave this
	// as a way around it.
	if err := s.mayCreateHousehold(r); err != nil {
		writeError(w, r, s.log, err)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxImportBytes+1))
	if err != nil {
		writeError(w, r, s.log, badRequest("could not read the uploaded file"))
		return
	}
	if len(body) > maxImportBytes {
		writeError(w, r, s.log, badRequest("that file is larger than 32 MB"))
		return
	}
	if len(body) == 0 {
		writeError(w, r, s.log, badRequest("no file was uploaded"))
		return
	}

	var doc service.Export
	if err := json.Unmarshal(body, &doc); err != nil {
		writeError(w, r, s.log, badRequest("that file is not a valid Upkeepd export"))
		return
	}

	result, err := s.transfer.Import(r.Context(), sess.User.ID, doc)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

// slugify makes a filename fragment out of a household name.
func slugify(name string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "household"
	}
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	return out
}
