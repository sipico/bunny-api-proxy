package bunny

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// LoggingTransport wraps an http.RoundTripper and logs all HTTP interactions.
// It redacts sensitive headers like AccessKey and Authorization, and the
// environment variables of Script records.
type LoggingTransport struct {
	Transport http.RoundTripper
	Logger    *slog.Logger
	Prefix    string // e.g., "MOCK" or "REAL"
}

// RoundTrip implements http.RoundTripper interface
func (t *LoggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()

	logger := logging.FromContext(req.Context(), t.Logger)
	isDebug := logger.Enabled(req.Context(), slog.LevelDebug)

	// Only buffer request body if DEBUG logging is enabled
	var reqBodyBytes []byte
	if isDebug && req.Body != nil {
		var err error
		reqBodyBytes, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		// Restore body for transport
		req.Body = io.NopCloser(bytes.NewReader(reqBodyBytes))
	}

	// DEBUG: Log full request details
	if isDebug {
		reqHeaders := make(map[string]string)
		for k, v := range req.Header {
			reqHeaders[k] = logging.MaskHeader(k, strings.Join(v, ", "))
		}

		logger.Debug("Bunny API request",
			"prefix", t.Prefix,
			"method", req.Method,
			"url", req.URL.Redacted(),
			"headers", reqHeaders,
			"body", string(logging.MaskEnvironmentVariables(reqBodyBytes)),
		)
	}

	// Execute the request
	resp, err := t.transport().RoundTrip(req)
	duration := time.Since(start)

	if err != nil {
		level, msg := slog.LevelError, "Bunny API call failed"
		if errors.Is(err, context.Canceled) {
			// The client left, or the answer is not needed anymore: not a
			// failure of bunny.net.
			level, msg = slog.LevelInfo, "Bunny API call cancelled"
		}
		logger.Log(req.Context(), level, msg,
			"prefix", t.Prefix,
			"method", req.Method,
			"path", req.URL.Path,
			"duration_ms", duration.Milliseconds(),
			"error", err,
		)
		return nil, err
	}

	// The target of a redirect is not used, and may hold anything: keep it out
	// of the log below and out of http.Client's errors. The body often repeats
	// it, and is not read at any log level.
	unusable := isUnusable(resp.StatusCode)
	if unusable {
		resp.Header.Del("Location")
	}

	// Only buffer response body if DEBUG logging is enabled
	respBody := "(not read: unexpected status)"
	if isDebug && !unusable {
		read, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseSize+1))
		respBody = string(logging.MaskEnvironmentVariables(read))
		var rest io.Reader = resp.Body
		if readErr != nil {
			respBody += fmt.Sprintf(" (broke off: %v)", readErr)
			rest = failedReader{readErr}
		}
		if len(read) > MaxResponseSize {
			respBody = fmt.Sprintf("(not logged: larger than %d bytes)", MaxResponseSize)
		}
		// The caller gets the body as bunny.net sent it, also one that is too
		// large or breaks off: what to do with it must not depend on the log
		// level.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(read), rest), resp.Body}
	}

	// INFO: Log operational summary
	logger.Info("Bunny API call",
		"prefix", t.Prefix,
		"method", req.Method,
		"path", req.URL.Path,
		"status", resp.StatusCode,
		"duration_ms", duration.Milliseconds(),
	)

	// DEBUG: Log full response details
	if isDebug {
		respHeaders := resp.Header.Clone()
		for name, values := range respHeaders {
			if masked := logging.MaskHeader(name, values[0]); masked != values[0] {
				respHeaders[name] = []string{masked}
			}
		}
		logger.Debug("Bunny API response",
			"prefix", t.Prefix,
			"status_code", resp.StatusCode,
			"status", resp.Status,
			"headers", respHeaders,
			"body", respBody,
		)
	}

	return resp, nil
}

// failedReader gives the error with which reading a body ended.
type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

// transport returns the underlying transport or DefaultTransport if nil
func (t *LoggingTransport) transport() http.RoundTripper {
	if t.Transport != nil {
		return t.Transport
	}
	return http.DefaultTransport
}

// RetryTransport wraps an http.RoundTripper and retries GET, HEAD, OPTIONS and
// DELETE on 5xx responses, with exponential backoff (1s, 2s, 4s) and at most 3
// retries (4 attempts). When the request's deadline leaves no time for the
// next wait, the 5xx response is returned instead.
//
// A 429 is not retried: that would hold the request and add load.
//
// Errors without a response, timeouts included, are not retried: one deadline
// covers all attempts together, so after a timeout no time is left.
//
// Writes (POST, PUT, PATCH) are never retried: neither a 5xx nor a timeout
// shows that bunny.net did not apply them. Measured against the real API:
// two identical PUT /dnszone/{id}/records created two records, and PUTs whose
// client timed out after 50-500 ms had all created their record. The error
// goes back to the caller, which can check before trying again.
type RetryTransport struct {
	Transport http.RoundTripper
	Logger    *slog.Logger
	// Wait waits before the next attempt, or until the context ends, and then
	// returns its error. nil does only that.
	Wait func(context.Context, time.Duration) error
}

func (t *RetryTransport) wait(ctx context.Context, d time.Duration) error {
	if t.Wait != nil {
		return t.Wait(ctx, d)
	}
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RoundTrip implements http.RoundTripper interface with retry logic.
func (t *RetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	const maxAttempts = 4
	ctx := req.Context()
	logger := logging.FromContext(ctx, t.Logger)
	backoff := 1 * time.Second

	for attempt := 1; ; attempt++ {
		resp, err := t.Transport.RoundTrip(req)
		if err != nil {
			// A request that was refused before it was sent is not a failure of
			// bunny.net, see auth.RefusedError.
			var refused interface{ NotSent() bool }
			notSent := errors.As(err, &refused) && refused.NotSent()
			if attempt > 1 && !notSent && !errors.Is(err, context.Canceled) {
				logger.Error("HTTP request failed after retries",
					"method", req.Method,
					"url", urlForLog(req),
					"attempts", attempt,
					"error", err,
				)
			}
			return nil, err
		}
		if !is5xxError(resp.StatusCode) || !isRetryableMethod(req.Method) {
			return resp, nil
		}

		deadline, hasDeadline := ctx.Deadline()
		if attempt == maxAttempts || (hasDeadline && time.Until(deadline) <= backoff) {
			// The caller reads and closes the body of this last response.
			logger.Error("HTTP request failed, no more retries",
				"method", req.Method,
				"url", urlForLog(req),
				"attempts", attempt,
				"status", resp.StatusCode,
			)
			return resp, nil
		}

		// Another attempt follows: this response is not used.
		//nolint:errcheck
		resp.Body.Close()

		logger.Warn("HTTP request failed, retrying",
			"method", req.Method,
			"url", urlForLog(req),
			"attempt", attempt,
			"status", resp.StatusCode,
			"backoff_ms", backoff.Milliseconds(),
		)

		// Wait with exponential backoff, respecting context cancellation
		if err := t.wait(ctx, backoff); err != nil {
			logger.Warn("HTTP request cancelled during retry backoff",
				"method", req.Method,
				"url", urlForLog(req),
			)
			return nil, err
		}

		// Exponential backoff: 1s, 2s, 4s
		backoff *= 2
	}
}

// isRetryableMethod reports whether a request may be sent again after a
// 5xx. GET, HEAD and OPTIONS only read; DELETE of the same ID has
// the same end result (a repeat may answer 404). PUT is not included,
// although HTTP defines it as idempotent: bunny.net uses PUT to add records,
// and every PUT creates a new one. POST and PATCH are not idempotent.
func isRetryableMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodDelete:
		return true
	default:
		return false
	}
}

// is5xxError returns true if the status code is a server error (5xx).
func is5xxError(statusCode int) bool {
	return statusCode >= 500 && statusCode < 600
}
