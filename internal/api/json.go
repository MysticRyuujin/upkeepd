package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// maxBodyBytes bounds a request body. Nothing the API accepts is large, and an
// unbounded decode lets one request exhaust memory.
const maxBodyBytes = 1 << 20

// decodeJSON reads a JSON body strictly: unknown fields are an error rather
// than silently ignored, so a client typo surfaces instead of quietly doing
// nothing.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mediaType, _, _ := strings.Cut(ct, ";"); strings.TrimSpace(mediaType) != "application/json" {
			return badRequest("expected application/json, got %s", mediaType)
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.Is(err, io.EOF):
			return errNoBody
		case errors.As(err, &maxErr):
			return badRequest("request body is larger than %d bytes", maxBodyBytes)
		case errors.As(err, &syntaxErr):
			return badRequest("malformed JSON at byte %d", syntaxErr.Offset)
		case errors.As(err, &typeErr):
			return badRequest("field %q has the wrong type", typeErr.Field)
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			return badRequest("unknown field %s", strings.TrimPrefix(err.Error(), "json: unknown field "))
		default:
			return badRequest("could not read the request body")
		}
	}

	// A second JSON value in one body is either a bug or an attempt to smuggle
	// something past a proxy that only reads the first.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return badRequest("request body must contain a single JSON object")
	}
	return nil
}

func requiredText(value, field string, maxLength int) (string, error) {
	value = strings.TrimSpace(value)
	length := len([]rune(value))
	if length == 0 {
		return "", badRequest("%s is required", field)
	}
	if length > maxLength {
		return "", badRequest("%s must not exceed %d characters", field, maxLength)
	}
	return value, nil
}

// optional distinguishes an omitted JSON key from an explicit null.
//
// A plain pointer cannot: both unmarshal to nil, so "clear the notes" and
// "leave them alone" are the same request and a field can never be emptied.
// Nor can a pointer to a pointer, which is the obvious next try: encoding/json
// resolves a null by setting the outermost pointer it can, so the inner one is
// never allocated and the outer stays nil exactly as if the key were absent.
// A type with its own UnmarshalJSON is the one shape the decoder hands a null
// to, which is what makes the distinction expressible at all.
type optional[T any] struct {
	// Set is true when the key was present, whatever its value.
	Set   bool
	Value *T
}

func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// decodeOptionalJSON reads a body that the endpoint does not require.
//
// Testing ContentLength instead would skip a chunked request, which carries
// -1 rather than a length, and silently drop every field the caller sent.
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, v any) error {
	err := decodeJSON(w, r, v)
	if errors.Is(err, errNoBody) {
		return nil
	}
	return err
}
