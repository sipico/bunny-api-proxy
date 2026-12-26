package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// MaxBodySize returns middleware that limits the size of request bodies: a
// handler that reads more than maxBytes gets an error. It has to answer 413
// with the text of BodyTooLarge. The middleware does not answer itself, so
// that a caller without a valid key still gets 401.
func MaxBodySize(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}

// BodyTooLarge reports whether err comes from a request body over the limit
// of MaxBodySize, and returns the text for the client.
func BodyTooLarge(err error) (text string, tooLarge bool) {
	var maxBytes *http.MaxBytesError
	if !errors.As(err, &maxBytes) {
		return "", false
	}
	return fmt.Sprintf("the request body is larger than %d bytes", maxBytes.Limit), true
}

// DecodeJSON decodes the JSON value at the start of the request body into v.
// It reads the whole body first: a json.Decoder on the body itself stops after
// the value, and does not notice that the rest is over the limit.
func DecodeJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return json.NewDecoder(bytes.NewReader(body)).Decode(v)
}
