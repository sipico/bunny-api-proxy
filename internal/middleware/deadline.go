package middleware

import (
	"context"
	"net/http"
	"time"
)

// Deadline returns middleware that ends the request's context after d. All
// work for one request shares this deadline: every call to bunny.net, every
// page and every wait before a retry. It writes no answer itself; the handler
// does, so the server's WriteTimeout must be longer than d.
func Deadline(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
