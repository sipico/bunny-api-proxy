package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// countSent returns a context for a call to bunny.net that counts how often
// its request is sent. It counts from the moment that there is a connection:
// over HTTP/2, bunny.net can have a request without a body before Go reports
// that its headers were written.
func countSent(ctx context.Context) (context.Context, *atomic.Int32) {
	var sent atomic.Int32
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Add(1) }}), &sent
}

// recordChangeFailed answers a request whose change of a record ended with
// err. If bunny.net may have made the change all the same, it logs who tried
// what. recordID is 0 for a new record, whose ID is not known.
func (h *Handler) recordChangeFailed(w http.ResponseWriter, r *http.Request, err error, sent *atomic.Int32, action auth.Action, zoneID, recordID int64, recordType string, attrs ...any) {
	// Sent more than once: an earlier attempt failed with an unknown result,
	// whatever the answer to the last one.
	if n := sent.Load(); n > 1 || n == 1 && !isRefused(err) {
		h.logRecordChange(r, slog.LevelWarn, "change not confirmed", zoneID, recordID, recordType,
			append(attrs, "action", string(action))...)
	}
	handleBunnyError(w, r, err)
}

// isRefused reports that bunny.net refused a request, so that it changed
// nothing: every 4xx answer, except those of a gateway that got no answer.
func isRefused(err error) bool {
	var rateLimit *bunny.RateLimitError
	if errors.Is(err, bunny.ErrNotFound) || errors.Is(err, bunny.ErrUnauthorized) || errors.As(err, &rateLimit) {
		return true
	}
	status := 0
	if apiErr, ok := errors.AsType[*bunny.APIError](err); ok {
		status = apiErr.StatusCode
	} else if unexpected, ok := errors.AsType[*bunny.UnexpectedStatusError](err); ok {
		status = unexpected.StatusCode
	}
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != middleware.StatusClientClosedRequest
}
