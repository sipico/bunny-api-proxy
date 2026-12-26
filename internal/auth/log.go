package auth

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// Reason says why a request was refused.
type Reason string

// The reasons in the log.
const (
	ReasonMissing Reason = "missing" // no key
	ReasonInvalid Reason = "invalid" // unknown key, or the locked bunny.net key
	ReasonExpired Reason = "expired"
	ReasonDenied  Reason = "permission_denied" // valid token, but not for this
)

// LogRefusal logs a request that is refused because of its key or the
// permissions of its token. Every such refusal goes through here, in the DNS
// API and in the admin API. attrs are added to the line.
func LogRefusal(ctx context.Context, logger *slog.Logger, r *http.Request, reason Reason, msg string, attrs ...any) {
	logging.FromContext(ctx, logger).With(
		"reason", string(reason),
		"method", r.Method,
		"path", r.URL.Path,
		"remote_addr", r.RemoteAddr,
	).Warn(msg, attrs...)
}

// logDenial logs that a token has no permission for req.
func logDenial(r *http.Request, req *Request, attrs ...any) {
	attrs = append(attrs, "action", string(req.Action))
	if req.ZoneID != 0 {
		attrs = append(attrs, "zone_id", req.ZoneID)
	}
	if req.RecordType != "" {
		attrs = append(attrs, "record_type", req.RecordType)
	}
	if req.RecordName != nil {
		attrs = append(attrs, "name", *req.RecordName)
	}
	LogRefusal(r.Context(), slog.Default(), r, ReasonDenied, "permission denied", attrs...)
}
