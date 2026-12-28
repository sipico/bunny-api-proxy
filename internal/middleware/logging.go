// Package middleware provides HTTP middleware components for the proxy.
package middleware

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// maxLoggedBody is how much of a request or response body is kept in memory
// for the log, and logged at most.
const maxLoggedBody = 64 << 10

// RequestLogging creates a middleware that logs that a request arrived: only
// method, path and size, nothing of the headers or the body. It is meant for
// use before authentication, where anyone can send anything; HTTPLogging
// logs the rest after it. Only active when logger level is DEBUG.
func RequestLogging(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logging.FromContext(r.Context(), logger).Debug("HTTP Request received",
				"method", r.Method,
				"url", r.URL.Path,
				"content_length", r.ContentLength, // -1 when unknown
			)
			next.ServeHTTP(w, r)
		})
	}
}

// HTTPLogging creates a middleware that logs HTTP requests and responses.
// Only active when logger level is DEBUG.
//
// Use it after authentication: it logs headers and bodies. Of each body, at
// most maxLoggedBody is kept and logged; the handler gets all of it.
//
// Parameters:
//   - logger: slog.Logger instance for writing logs
//   - allowlist: Fields to preserve in JSON bodies (nil = log everything except
//     the environment variables of Script records)
//   - answerLate: answers a request whose body does not arrive in time, in the
//     format of the API. It does not reach the handler: that may not need the
//     body, and would only see that Go's server has ended the request.
//
// Logs include:
// - Request: method, URL, headers (masked), body (masked), query params
// - Response: status code, headers (masked), body (masked), duration
// - Request ID from context (if present)
func HTTPLogging(logger *slog.Logger, allowlist []string, answerLate func(http.ResponseWriter)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip logging if logger level is not DEBUG
			if logger.Enabled(r.Context(), slog.LevelDebug) {
				if err := logRequest(logger, r, allowlist); BodyLate(err) {
					LogBodyError(r, logger, err)
					answerLate(w)
					return
				}
			} else {
				// Level is not DEBUG, just pass through
				next.ServeHTTP(w, r)
				return
			}

			// Record response
			rec := &responseRecorder{
				ResponseWriter: w,
				statusCode:     http.StatusOK,
				body:           new(bytes.Buffer),
			}

			start := time.Now()
			next.ServeHTTP(rec, r)
			duration := time.Since(start)

			// Log response
			if logger.Enabled(r.Context(), slog.LevelDebug) {
				logResponse(logger, r, rec, duration, allowlist)
			}
		})
	}
}

// logRequest logs the incoming HTTP request. If its body cannot be read, it
// returns the error, which the handler gets too.
func logRequest(logger *slog.Logger, r *http.Request, allowlist []string) error {
	// Read the start of the request body, one byte more than is logged to see
	// whether there is more
	var reqBody []byte
	if r.Body != nil {
		var err error
		reqBody, err = io.ReadAll(io.LimitReader(r.Body, maxLoggedBody+1))
		// The handler reads the same bytes, then the rest or the same error
		var rest io.Reader = r.Body
		if err != nil {
			rest = failingReader{err}
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(reqBody), rest), r.Body}
		if err != nil {
			// An incomplete body cannot be masked, so it is not logged
			logging.FromContext(r.Context(), logger).Debug("Failed to read request body", "error", err)
			return err
		}
	}

	// Mask request headers
	reqHeaders := maskHeaders(r.Header)

	// Mask request body
	maskedBody := maskBody(reqBody, allowlist)

	// Extract query parameters
	queryParams := logging.MaskQuery(r.URL.RawQuery)

	// Log request
	logging.FromContext(r.Context(), logger).Debug("HTTP Request",
		"method", r.Method,
		"url", r.URL.Path,
		"query_params", queryParams,
		"headers", reqHeaders,
		"body", maskedBody,
	)
	return nil
}

// logResponse logs the HTTP response
func logResponse(logger *slog.Logger, r *http.Request, rec *responseRecorder, duration time.Duration, allowlist []string) {
	// Mask response headers
	respHeaders := maskHeaders(rec.Header())

	// Mask response body
	maskedBody := maskBody(rec.body.Bytes(), allowlist)

	// Log response
	logging.FromContext(r.Context(), logger).Debug("HTTP Response",
		"method", r.Method,
		"url", r.URL.Path,
		"status_code", rec.statusCode,
		"headers", respHeaders,
		"body", maskedBody,
		"duration_ms", duration.Milliseconds(),
	)
}

// maskHeaders masks sensitive header values
func maskHeaders(headers http.Header) map[string]string {
	result := make(map[string]string)
	for k, v := range headers {
		if len(v) > 0 {
			maskedValue := logging.MaskHeader(k, v[0])
			result[k] = maskedValue
		}
	}
	return result
}

// maskBody masks sensitive data in request/response body. Of a body longer
// than maxLoggedBody, only the start is logged, marked as cut off.
func maskBody(body []byte, allowlist []string) string {
	if len(body) == 0 {
		return ""
	}

	if len(body) > maxLoggedBody {
		if allowlist != nil {
			// Masking needs complete JSON; the start alone could show a
			// field that has to be masked.
			return fmt.Sprintf("[not logged: more than %d bytes]", maxLoggedBody)
		}
		return maskBody(cutOff(body, maxLoggedBody), nil) + fmt.Sprintf("[cut off after %d bytes]", maxLoggedBody)
	}

	// Check if body is valid UTF-8
	if !utf8.Valid(body) {
		return logging.FormatBinaryData(body)
	}

	// Mask JSON body with allowlist
	maskedBody := logging.MaskJSONBody(body, allowlist)

	return string(logging.MaskEnvironmentVariables(maskedBody))
}

// cutOff returns the first n bytes of body, without a last UTF-8 character
// that would be cut in half (the body would look like binary data).
func cutOff(body []byte, n int) []byte {
	start := body[:n]
	for i := n - 1; i >= 0 && i > n-utf8.UTFMax; i-- {
		if utf8.RuneStart(start[i]) {
			if !utf8.FullRune(start[i:]) {
				return start[:i]
			}
			break
		}
	}
	return start
}

// responseRecorder captures response details for logging.
type responseRecorder struct {
	http.ResponseWriter
	statusCode int
	body       *bytes.Buffer
}

// WriteHeader captures the status code and writes it to the response.
func (r *responseRecorder) WriteHeader(code int) {
	r.statusCode = code
	r.ResponseWriter.WriteHeader(code)
}

// Write captures the start of the response body, one byte more than is logged,
// and writes all of it to the response.
func (r *responseRecorder) Write(b []byte) (int, error) {
	room := maxLoggedBody + 1 - r.body.Len()
	r.body.Write(b[:min(len(b), room)]) // Capture for logging
	return r.ResponseWriter.Write(b)
}

// failingReader always returns the same error.
type failingReader struct{ err error }

// Read implements io.Reader.
func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
