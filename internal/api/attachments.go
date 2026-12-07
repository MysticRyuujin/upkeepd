package api

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

func attachmentView(a dbgen.Attachment) map[string]any {
	// A stored file and a link are the same kind of thing to a reader, so they
	// share a shape. is_link says which one it is; the file columns are null
	// on a link and the client shows an outbound link instead of a preview.
	return map[string]any{
		"id":           a.ID,
		"asset_id":     a.AssetID,
		"task_id":      a.TaskID,
		"filename":     a.Filename,
		"content_type": a.ContentType,
		"byte_size":    a.ByteSize,
		"checksum":     a.Checksum,
		"link_url":     a.LinkUrl,
		"is_link":      a.LinkUrl != nil,
		"title":        a.Title,
		"note":         a.Note,
		"created_at":   a.CreatedAt.Time,
	}
}

func attachmentViews(rows []dbgen.Attachment) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		out = append(out, attachmentView(a))
	}
	return out
}

// handleUploadAttachment accepts one file as multipart/form-data.
//
// Multipart rather than a JSON body with base64: a photo from a phone is
// several megabytes, and base64 inflates it by a third while forcing both
// ends to hold the whole thing in memory.
func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	householdID, sess, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	// The whole request is capped before parsing. ParseMultipartForm bounds
	// only how much is held in memory: everything past that is spooled to a
	// temporary file, so without this an upload far larger than the per-file
	// limit fills the disk before the service ever sees a size.
	//
	// The envelope needs a little room above the file limit for the boundaries,
	// the field names, and the other form values.
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Attachments.MaxBytes+(1<<20))

	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if isBodyTooLarge(err) {
			writeError(w, r, s.log, fmt.Errorf("%w: the limit is %s",
				service.ErrAttachmentTooLarge, s.cfg.Attachments.HumanMaxBytes()))
			return
		}
		writeError(w, r, s.log, badRequest("expected a multipart/form-data upload with a file field"))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, r, s.log, badRequest("no file was attached"))
		return
	}
	defer func() { _ = file.Close() }()

	in := service.UploadInput{
		Filename:    header.Filename,
		ContentType: contentTypeOf(header.Header.Get("Content-Type"), header.Filename),
		Title:       r.FormValue("title"),
		Note:        r.FormValue("note"),
		UploadedBy:  sess.User.ID,
		Body:        file,
	}

	// Which owner is named decides where the file hangs. Exactly one is
	// required, which the service enforces.
	if raw := r.FormValue("asset_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, r, s.log, badRequest("asset_id is not a valid id"))
			return
		}
		in.AssetID = &id
	}
	if raw := r.FormValue("task_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeError(w, r, s.log, badRequest("task_id is not a valid id"))
			return
		}
		in.TaskID = &id
	}

	row, err := s.attachments.Upload(r.Context(), householdID, in)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, attachmentView(row))
}

// contentTypeOf trusts the browser's declared type when it looks like one, and
// otherwise guesses from the extension. Either way the service checks it
// against the allowlist, so a wrong guess is refused rather than stored.
func contentTypeOf(declared, filename string) string {
	declared = strings.TrimSpace(strings.ToLower(declared))
	if i := strings.IndexByte(declared, ';'); i >= 0 {
		declared = strings.TrimSpace(declared[:i])
	}
	if declared != "" && declared != "application/octet-stream" {
		return declared
	}
	guessed := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename)))
	if i := strings.IndexByte(guessed, ';'); i >= 0 {
		guessed = strings.TrimSpace(guessed[:i])
	}
	return strings.ToLower(guessed)
}

func (s *Server) handleDownloadAttachment(w http.ResponseWriter, r *http.Request) {
	attachmentID, err := uuid.Parse(chiURLParam(r, "attachmentID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	row, body, err := s.attachments.Open(r.Context(), householdID, attachmentID)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	defer func() { _ = body.Close() }()

	// Open refuses a link, so every column the download path reads is set.
	w.Header().Set("Content-Type", *row.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(*row.ByteSize, 10))
	// Revalidated on every use, so a member who has been removed, or a file
	// that has been deleted, stops being served from the browser cache. The
	// bytes never change under one id, so the ETag keeps that check cheap.
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", `"`+*row.Checksum+`"`)
	// Nothing here is trusted markup, and an uploaded SVG or HTML rendered
	// inline would run script on this origin.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")

	disposition := "inline"
	if r.URL.Query().Get("download") == "1" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("%s; filename*=UTF-8''%s", disposition, urlEscapeFilename(*row.Filename)))

	http.ServeContent(w, r, *row.Filename, row.CreatedAt.Time, body)
}

// urlEscapeFilename percent-encodes for the RFC 5987 filename* parameter,
// which is what carries a non-ASCII name safely.
func urlEscapeFilename(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// handleAddAttachmentLink records a document that lives somewhere else, such
// as a shared Drive folder or a manufacturer's manual. It stores no bytes, so
// it uses no quota.
func (s *Server) handleAddAttachmentLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AssetID *uuid.UUID `json:"asset_id"`
		TaskID  *uuid.UUID `json:"task_id"`
		URL     string     `json:"url"`
		Title   string     `json:"title"`
		Note    string     `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, sess, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	row, err := s.attachments.AddLink(r.Context(), householdID, service.LinkInput{
		AssetID: body.AssetID, TaskID: body.TaskID, URL: body.URL,
		Title: body.Title, Note: body.Note, UploadedBy: sess.User.ID,
	})
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, attachmentView(row))
}

// handleUpdateAttachment changes an attachment's name, note, or link URL.
func (s *Server) handleUpdateAttachment(w http.ResponseWriter, r *http.Request) {
	attachmentID, err := uuid.Parse(chiURLParam(r, "attachmentID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	var body struct {
		Title optional[string] `json:"title"`
		Note  optional[string] `json:"note"`
		URL   *string          `json:"url"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}

	row, err := s.attachments.UpdateDetails(
		r.Context(), householdID, attachmentID, clearable(body.Title), clearable(body.Note), body.URL)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, attachmentView(row))
}

// clearable maps an optional field to the service's form: nil keeps the
// stored value, and an empty string clears it, which is what null asks for.
func clearable(field optional[string]) *string {
	if !field.Set {
		return nil
	}
	if field.Value == nil {
		return new(string)
	}
	return field.Value
}

func (s *Server) handleDeleteAttachment(w http.ResponseWriter, r *http.Request) {
	attachmentID, err := uuid.Parse(chiURLParam(r, "attachmentID"))
	if err != nil {
		writeError(w, r, s.log, service.ErrNotFound)
		return
	}
	householdID, _, err := s.householdFromPath(r, dbgen.MemberRoleMember)
	if err != nil {
		writeError(w, r, s.log, err)
		return
	}
	if err := s.attachments.Delete(r.Context(), householdID, attachmentID); err != nil {
		writeError(w, r, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListAttachments(w http.ResponseWriter, r *http.Request) {
	s.scoped(w, r, dbgen.MemberRoleMember, func(q *dbgen.Queries, id uuid.UUID, _ service.Session) (any, int, error) {
		rows, err := q.ListHouseholdAttachments(r.Context(), id)
		if err != nil {
			return nil, 0, err
		}
		return attachmentViews(rows), http.StatusOK, nil
	})
}

// handleAttachmentLimits tells the client what it may upload, so the file
// picker can filter and the form can refuse an oversized file before spending
// a minute sending it.
func (s *Server) handleAttachmentLimits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"max_bytes":      s.cfg.Attachments.MaxBytes,
		"quota_bytes":    s.cfg.Attachments.MaxHouseholdBytes,
		"accepted_types": s.cfg.Attachments.AcceptedTypes(),
	})
}

// isBodyTooLarge reports whether a read failed because MaxBytesReader cut it
// off, which is a refusal the caller can act on rather than a malformed body.
func isBodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}
