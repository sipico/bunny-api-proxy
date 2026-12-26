package middleware

import (
	"log/slog"
	"net/http"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// AccessLog returns middleware that logs one line per request when it is
// done, for every request, also those without a token. It leaves out headers,
// query and body: they can hold secrets. Use it after RequestID.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := chimiddleware.NewWrapResponseWriter(w, r.ProtoMajor)
			start := time.Now()
			aborted := true // stays true when a panic closes the connection, see Recoverer
			defer func() {
				status := ww.Status()
				if status == 0 && !aborted {
					status = http.StatusOK // what net/http sends if the handler writes nothing
				}
				attrs := []any{
					"method", r.Method,
					"path", r.URL.Path,
					"status", status,
					"duration_ms", time.Since(start).Milliseconds(),
					"size", ww.BytesWritten(),
					"remote_addr", r.RemoteAddr,
				}
				if aborted {
					attrs = append(attrs, "aborted", true)
				}
				logging.FromContext(r.Context(), logger).Info("Request completed", attrs...)
			}()
			next.ServeHTTP(ww, r)
			aborted = false
		})
	}
}
