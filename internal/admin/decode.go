package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// decodeStrict decodes the JSON object in the request body into v, like
// middleware.DecodeJSON, but refuses a field that v does not have and a field
// that is there twice. It is for requests that give access: without it, a
// misspelled record_names would make a token without a limit. If it returns
// false, it has answered the request.
func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	var body json.RawMessage
	if err := middleware.DecodeJSON(r, &body); err != nil {
		writeBodyError(w, err, "Invalid JSON in request body")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if field, unknown := strings.CutPrefix(err.Error(), "json: unknown field "); unknown {
			WriteErrorWithHint(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				"Unknown field "+field, "Nothing was changed. Check the spelling.")
			return false
		}
		writeBodyError(w, err, "Invalid JSON in request body")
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
		name, _ := dec.Token()
		field, _ := name.(string)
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
