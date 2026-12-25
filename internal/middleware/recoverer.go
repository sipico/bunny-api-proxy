package middleware

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
)

// Recoverer returns middleware that logs a panic in a handler as one error
// entry with its stack, and answers 500. It replaces chi's Recoverer, which
// prints coloured text to stderr instead of using the proxy's JSON log.
//
// If the response has already started, the 500 can no longer be sent. The
// connection is then closed, so that the client does not take half an answer
// for a complete one. http.ErrAbortHandler asks for just that and is not a
// crash: it passes through without a log entry.
func Recoverer(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := chimiddleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				value := recover()
				if value == nil {
					return
				}
				if value == http.ErrAbortHandler { //nolint:errorlint // net/http compares it the same way
					panic(value)
				}

				// No headers, query or body: they can hold secrets. The request
				// ID comes from the response header, because RequestID runs
				// further in and its context is not visible here.
				logger.Error("Panic while handling a request",
					"request_id", w.Header().Get("X-Request-ID"),
					"method", r.Method,
					"url", r.URL.Path,
					"panic", panicText(value),
					"stack", string(debug.Stack()),
				)

				if ww.Status() != 0 { // the response has started
					panic(http.ErrAbortHandler)
				}
				w.Header().Del("Content-Length") // may be set for another body
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"internal server error"}`+"\n") //nolint:errcheck // nothing to do if the client is gone
			}()
			next.ServeHTTP(ww, r)
		})
	}
}

// panicText describes a panic value. Of values that are neither text nor an
// error only the type is given: printing a struct could print a secret in it.
func panicText(value any) string {
	switch v := value.(type) {
	case error:
		return fmt.Sprint(v) // unlike v.Error(), safe if Error itself panics (nil pointer)
	case string:
		return v
	default:
		return fmt.Sprintf("value of type %T", v)
	}
}
