package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/logging"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// writeError writes a JSON error response.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	//nolint:errcheck
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// writeBodyError answers a request whose body is too large, not usable, or came
// too late.
func writeBodyError(w http.ResponseWriter, r *http.Request, err error) {
	if text, tooLarge := middleware.BodyTooLarge(err); tooLarge {
		writeError(w, http.StatusRequestEntityTooLarge, text)
		return
	}
	if text, late := middleware.OutOfTime(w, err); late {
		writeError(w, http.StatusServiceUnavailable, text)
		return
	}
	if middleware.ClientGone(w, r, slog.Default(), err) {
		return
	}
	if middleware.BodyLate(err) {
		middleware.LogBodyError(r, slog.Default(), err)
		writeError(w, http.StatusBadRequest, middleware.BodyNotRead)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid request body")
}

// handleBunnyError maps bunny.net client errors to appropriate HTTP responses.
// It logs errors to help with debugging upstream issues.
func handleBunnyError(w http.ResponseWriter, r *http.Request, err error) {
	writeBunnyError(w, r, err, mayHaveBeenApplied)
}

// writeBunnyError is handleBunnyError with the text about the result of the
// request, for the errors that do not say it: mayHaveBeenApplied or
// nothingChanged.
func writeBunnyError(w http.ResponseWriter, r *http.Request, err error, result string) {
	logger := logging.FromContext(r.Context(), slog.Default())
	var unusable *bunny.UnusableStatusError
	var tooLarge *bunny.TooLargeError
	var rateLimit *bunny.RateLimitError
	var unexpected *bunny.UnexpectedStatusError
	var unreadable *bunny.UnreadableAnswerError
	var refused *auth.RefusedError
	switch {
	case middleware.ClientGone(w, r, slog.Default(), err):
	case errors.As(err, &refused):
		auth.LogRefusal(r.Context(), slog.Default(), r, refused.Reason, refused.Log, refused.Attrs...)
		writeError(w, refused.Status, refused.Message)
	case errors.Is(err, auth.ErrRecheck):
		logger.Error("could not check the token again before a change", "error", err)
		if r.Method != http.MethodDelete { // only a delete is repeated, and may have been sent before
			result = nothingChanged
		}
		if isUpstreamTimeout(err) {
			writeError(w, http.StatusGatewayTimeout, "the request took too long. "+result)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal error. "+result)
	case errors.Is(err, middleware.ErrLargeAnswers):
		// Only for lists and zones, which are never read after a change
		logger.Warn(err.Error(), "method", r.Method, "route", chi.RouteContext(r.Context()).RoutePattern())
		w.Header().Set("Retry-After", "10")
		writeError(w, http.StatusServiceUnavailable,
			"Too many requests for large zones at the same time. Nothing was changed. Try again later.")
	case errors.Is(err, bunny.ErrNotFound):
		writeError(w, http.StatusNotFound, "resource not found")
	case errors.Is(err, bunny.ErrUnauthorized):
		// Master key issue - proxy's bunny.net credentials are invalid
		logger.Error("upstream authentication failed", "error", err)
		writeError(w, http.StatusBadGateway, "upstream authentication failed")
	case errors.Is(err, bunny.ErrForbidden):
		handleRefusedKey(w, r, err)
	case errors.As(err, &rateLimit):
		// Not carried out, so without mayHaveBeenApplied. bunny.net's text is
		// left out: it may be about the account of the proxy's key.
		logger.Warn("bunny.net limits the number of requests", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "retry_after", rateLimit.RetryAfter)
		if rateLimit.RetryAfter != "" {
			w.Header().Set("Retry-After", rateLimit.RetryAfter)
		}
		writeError(w, http.StatusTooManyRequests,
			"bunny.net limits the number of requests. Wait before you try again.")
	case isUpstreamTimeout(err):
		// The request may have reached bunny.net and been applied: measured
		// against the real API, PUTs whose client timed out had created
		// their record. Writes are not retried (see bunny.RetryTransport).
		logger.Error("bunny.net did not answer in time", "error", err)
		writeError(w, http.StatusGatewayTimeout,
			"bunny.net did not answer in time. "+result)
	case isUpstreamServerError(err):
		// bunny.net's own text can repeat the request. Only the debug log of
		// bunny.LoggingTransport has it.
		logger.Error("bunny.net server error", "status", upstreamStatus(err), "error", err)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an error (HTTP %d). %s", upstreamStatus(err), result))
	case isUpstreamUnreachable(err):
		logger.Error("bunny.net unreachable", "error", err)
		writeError(w, http.StatusBadGateway,
			"could not reach bunny.net or the connection broke. "+result)
	case errors.As(err, &unusable):
		msg := "unexpected status from bunny.net"
		if unusable.StatusCode >= 300 {
			msg = "bunny.net answered with a redirect, which the proxy does not follow"
		}
		logger.Error(msg, "status", unusable.StatusCode)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", unusable.StatusCode, result))
	case errors.As(err, &tooLarge):
		logger.Error("answer from bunny.net is too large",
			"status", tooLarge.StatusCode, "limit_bytes", bunny.MaxResponseSize)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("the answer from bunny.net is larger than %d MiB. %s", bunny.MaxResponseSize>>20, result))
	case errors.As(err, &unreadable):
		logger.Error("the answer from bunny.net is not readable", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "status", unreadable.StatusCode, "error", unreadable.Err)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("the answer from bunny.net (HTTP %d) is not readable. %s", unreadable.StatusCode, result))
	case errors.As(err, &unexpected) && isRefusal(unexpected.StatusCode):
		logger.Warn("bunny.net refused the request without a message", "method", r.Method,
			"route", chi.RouteContext(r.Context()).RoutePattern(), "status", unexpected.StatusCode, "error_key", unexpected.ErrorKey)
		writeError(w, unexpected.StatusCode, fmt.Sprintf("bunny.net refused the request (HTTP %d).", unexpected.StatusCode))
	case errors.As(err, &unexpected):
		logger.Error("unexpected status from bunny.net", "status", unexpected.StatusCode, "error_key", unexpected.ErrorKey)
		writeError(w, http.StatusBadGateway,
			fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", unexpected.StatusCode, result))
	default:
		// Check if it's a structured APIError with a specific status code
		if apiErr, ok := errors.AsType[*bunny.APIError](err); ok {
			if apiErr.StatusCode < 400 { // 5xx and higher are handled above
				// Not an error status. Passed on, it would look like a
				// success, or panic in WriteHeader (below 100).
				logger.Error("unexpected status from bunny.net", "status", apiErr.StatusCode, "error", err)
				writeError(w, http.StatusBadGateway,
					fmt.Sprintf("bunny.net returned an unexpected answer (HTTP %d). %s", apiErr.StatusCode, result))
				return
			}
			// Forward the APIError status code (e.g., 400 for validation errors)
			writeError(w, apiErr.StatusCode, apiErr.Message)
			return
		}
		// Generic errors - log for debugging
		logger.Error("bunny.net API error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

// mayHaveBeenApplied is added when the proxy does not know the result: bunny.net
// may have applied a change although it did not confirm it.
const mayHaveBeenApplied = "If this request changes data, it may have been applied: check before retrying."

// nothingChanged is added instead when the change was not sent to bunny.net,
// see zoneBeforeChange.
const nothingChanged = "Nothing was changed."

// isRefusal reports a 4xx status that is about the client's own request, so
// that the client can use it. Any other one (such as 407, 408 or 499) is about
// the connection between the proxy and bunny.net.
func isRefusal(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// isUpstreamTimeout reports a timeout while waiting for bunny.net,
// including the deadline of the request itself.
func isUpstreamTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isUpstreamServerError reports a 5xx answer from bunny.net, with or without
// a structured body.
func isUpstreamServerError(err error) bool {
	return upstreamStatus(err) >= 500
}

// upstreamStatus returns bunny.net's status code for a 5xx error, or 0.
func upstreamStatus(err error) int {
	if serverErr, ok := errors.AsType[*bunny.ServerError](err); ok {
		return serverErr.StatusCode
	}
	var apiErr *bunny.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 500 {
		return apiErr.StatusCode
	}
	return 0
}

// isUpstreamUnreachable reports a transport failure talking to bunny.net
// (connection refused, DNS, connection reset), or a connection that broke in
// the middle of the answer.
func isUpstreamUnreachable(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}
