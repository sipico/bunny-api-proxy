package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// Standard error codes for API responses.
const (
	// ErrCodeInvalidRequest indicates a malformed request body.
	ErrCodeInvalidRequest = "invalid_request"

	// ErrCodeRequestTooLarge indicates a request body over the size limit.
	ErrCodeRequestTooLarge = "request_too_large"

	// ErrCodeInvalidCredentials indicates a missing, invalid or expired key.
	ErrCodeInvalidCredentials = "invalid_credentials"

	// ErrCodeAdminRequired indicates an admin token is required.
	ErrCodeAdminRequired = "admin_required"

	// ErrCodeNotFound indicates a resource was not found.
	ErrCodeNotFound = "not_found"

	// ErrCodeCannotDeleteLastAdmin indicates last admin protection.
	ErrCodeCannotDeleteLastAdmin = "cannot_delete_last_admin"

	// ErrCodeDuplicatePermission indicates a second permission for a zone.
	ErrCodeDuplicatePermission = "duplicate_permission"

	// ErrCodeNoAdminTokenExists indicates first token must be admin.
	ErrCodeNoAdminTokenExists = "no_admin_token_exists"

	// ErrCodeInternalError indicates a server error.
	ErrCodeInternalError = "internal_error"

	// ErrCodeTimeout indicates that the time for the request was over.
	ErrCodeTimeout = "timeout"
)

// APIError is the standard error response format for JSON APIs.
type APIError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

// WriteError writes a JSON error response with the given status code, error code, and message.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteErrorWithHint(w, status, code, message, "")
}

// writeBodyError answers a request whose body is too large (413) or not
// usable (400 with the given message).
func writeBodyError(w http.ResponseWriter, err error, message string) {
	if text, tooLarge := middleware.BodyTooLarge(err); tooLarge {
		WriteError(w, http.StatusRequestEntityTooLarge, ErrCodeRequestTooLarge, text)
		return
	}
	WriteError(w, http.StatusBadRequest, ErrCodeInvalidRequest, message)
}

// WriteErrorWithHint writes a JSON error response with an optional hint for resolving the error.
func WriteErrorWithHint(w http.ResponseWriter, status int, code, message, hint string) {
	writeJSON(w, status, APIError{Error: code, Message: message, Hint: hint})
}

// writeJSON writes a JSON answer. If that fails, the client is gone: the
// status has been sent already, so there is nothing left to do.
func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data) //nolint:errcheck // see above
}

// internalError logs a failure, with attrs, and answers 500 with message. If
// the token of the request was deleted while it ran, that is not a failure: the
// answer is the one for any unknown token. If there was no time left, the answer
// is 503, see middleware.OutOfTime: nothing was changed, see changeContext.
func (h *Handler) internalError(w http.ResponseWriter, r *http.Request, err error, logMsg, message string, attrs ...any) {
	if middleware.ClientGone(w, r, h.logger, err) {
		return
	}
	if errors.Is(err, storage.ErrActorGone) {
		auth.LogRefusal(r.Context(), h.logger, r, auth.ReasonInvalid, "token deleted while its request was running")
		WriteError(w, http.StatusUnauthorized, ErrCodeInvalidCredentials, "Invalid token")
		return
	}
	h.log(r.Context()).Error(logMsg, append([]any{"error", err}, attrs...)...)
	if text, late := middleware.OutOfTime(w, err); late {
		WriteError(w, http.StatusServiceUnavailable, ErrCodeTimeout, text)
		return
	}
	WriteError(w, http.StatusInternalServerError, ErrCodeInternalError, message)
}

// changeContext returns the context for a change in the database. If the client
// disconnects or the time of the request is over before the change is stored,
// also while it waits for the database, nothing is changed: nobody would get the
// answer, such as the value of a new token. The storage checks that just before
// it stores the change (see storage.ForRequest). The storing itself does not end
// with the request: if it were cancelled, the change may have been made or not,
// and the log could not say which.
// If the request has already ended, changeContext answers it and returns false:
// nothing is changed.
//
// With the context, the storage makes the change only if the token of the
// request still exists. The bunny.net key, which has no token, can only create
// the first admin token, and CreateFirstAdminToken has its own check.
func (h *Handler) changeContext(w http.ResponseWriter, r *http.Request) (ctx context.Context, ok bool) {
	if err := r.Context().Err(); err != nil {
		h.internalError(w, r, err, "no time left for the change", "Internal error") // 503, or 499 if the client has left
		return nil, false
	}
	ctx = storage.ForRequest(context.WithoutCancel(r.Context()), r.Context())
	if token := auth.TokenFromContext(ctx); token != nil {
		ctx = storage.ByAdmin(ctx, token.ID)
	}
	return ctx, true
}
