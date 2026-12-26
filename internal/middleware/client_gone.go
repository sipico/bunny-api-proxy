package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// StatusClientClosedRequest is what nginx logs for a client that disconnects
// before the answer. HTTP has no status for it.
const StatusClientClosedRequest = 499

// ClientGone reports whether err only means that the client of r has
// disconnected. Anyone can do that, so it is not logged as a failure. It then
// ends the request: nobody gets the answer, its status is for the log and the
// metrics.
func ClientGone(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) bool {
	if !errors.Is(err, context.Canceled) || !errors.Is(r.Context().Err(), context.Canceled) {
		return false
	}
	logging.FromContext(r.Context(), logger).Info("client disconnected before the answer",
		"method", r.Method, "path", r.URL.Path)
	w.WriteHeader(StatusClientClosedRequest)
	return true
}
