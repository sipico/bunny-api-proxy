package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"

	"github.com/sipico/bunny-api-proxy/internal/logging"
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

// BodyNotRead is the answer, with status 400, to a request whose body could not be
// read.
const BodyNotRead = "failed to read request body"

// BodyLate reports whether err means that the body of a request did not arrive in
// time. Go's server then also cancels the context of the request, as for a client
// that has disconnected (see ClientGone), but the client is still there.
func BodyLate(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// LogBodyError logs why the body of r could not be read. The client does not get
// the reason: it has the addresses of both ends of the connection, which are
// internal ones behind a reverse proxy.
func LogBodyError(r *http.Request, logger *slog.Logger, err error) {
	msg := "could not read the request body"
	if BodyLate(err) {
		msg = "the request body did not arrive in time"
	}
	logging.FromContext(r.Context(), logger).Info(msg, "method", r.Method, "path", r.URL.Path, "error", err)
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
