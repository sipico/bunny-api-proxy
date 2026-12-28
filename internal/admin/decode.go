package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// readBodyFirst reads the whole body before the handler starts, and gives the
// server a moment to notice that the client has disconnected: Go looks for that
// only after the body has been read. Without this, a change could be made for a
// client that left while its key or the token to change was looked up. It comes
// after the authentication: nothing is read of a body from a stranger.
func (h *Handler) readBodyFirst(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if middleware.BodyLate(err) {
			middleware.LogBodyError(r, h.logger, err)
			answerBodyLate(w)
			return
		}
		// Another error is not lost: MaxBytesReader returns it again to the handler.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		if r.ContentLength != 0 { // -1: not known before, and the body can be empty
			select {
			case <-r.Context().Done():
			case <-time.After(h.noticePause):
			}
		}
		next.ServeHTTP(w, r)
	})
}

// answerBodyLate answers a request whose body did not arrive in time.
func answerBodyLate(w http.ResponseWriter) {
	WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, middleware.BodyNotRead)
}

// decodeStrict decodes the JSON object in the request body into v, like
// middleware.DecodeJSON, but refuses a field that v does not have, a field that
// is there twice, and anything after the object. It is for requests that give
// access: without it, a misspelled record_names would make a token without a
// limit. If it returns false, it has answered the request.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(r.Body)
	if err == nil && !json.Valid(body) { // the decoder ignores what comes after the first value
		err = errors.New("not one JSON value")
	}
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		err = dec.Decode(v)
	}
	if err != nil {
		if field, unknown := strings.CutPrefix(err.Error(), "json: unknown field "); unknown {
			WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"Unknown field "+field, "Nothing was changed. Check the spelling.")
		} else {
			writeBodyError(w, err, "Invalid JSON in request body")
		}
		return false
	}
	if field := duplicateField(body); field != "" {
		WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			fmt.Sprintf("Field %q is there more than once", field), "Nothing was changed. Send each field once.")
		return false
	}
	return true
}

// duplicateField returns the first name that a JSON object has twice, or "".
// It ignores upper and lower case, as encoding/json does. body must be valid.
func duplicateField(body []byte) string {
	dec := json.NewDecoder(bytes.NewReader(body))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return ""
	}
	var seen []string
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return ""
		}
		field := fmt.Sprint(name)
		if slices.ContainsFunc(seen, func(s string) bool { return strings.EqualFold(s, field) }) {
			return field
		}
		seen = append(seen, field)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return ""
		}
	}
	return ""
}
