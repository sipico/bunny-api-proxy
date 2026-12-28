package middleware

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// retryAfter is when a client may try again after an OutOfTime answer. By then,
// many of the requests that are waiting now are done.
const retryAfter = 10 * time.Second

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

// OutOfTime reports whether err, an error of the storage, means that the time of
// the request was over before the database had answered. With very many requests
// at the same time that is no failure: they wait for each other. It then sets
// Retry-After. The caller answers 503 with the text, and logs the error, because
// a database that hangs looks the same.
//
// Only use it if the request has changed nothing: the text says so.
func OutOfTime(w http.ResponseWriter, err error) (text string, late bool) {
	if !errors.Is(err, context.DeadlineExceeded) {
		return "", false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
	return "The request took too long. Nothing was changed. Try again later.", true
}
