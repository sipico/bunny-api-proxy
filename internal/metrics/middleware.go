package metrics

import (
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

// Label values for requests that match no route or use another method than
// the ones in methodLabel.
const (
	unmatchedPath = "unmatched"
	otherMethod   = "other"
)

// routeParam matches a parameter in a chi route pattern, e.g. "{zoneID}".
// It's compiled once at package init time for efficiency
var routeParam = regexp.MustCompile(`\{[^/]*\}`)

// statusRecorder wraps http.ResponseWriter to capture the status code
type statusRecorder struct {
	http.ResponseWriter
	statusCode int
	written    bool
}

// WriteHeader captures the status code and writes it to the underlying ResponseWriter
func (r *statusRecorder) WriteHeader(code int) {
	if !r.written {
		r.statusCode = code
		r.written = true
		r.ResponseWriter.WriteHeader(code)
	}
}

// Write ensures WriteHeader is called before writing body
func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.written {
		r.statusCode = http.StatusOK
		r.written = true
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap is for http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Middleware returns an HTTP middleware that records Prometheus metrics for each request.
// It tracks:
// - Request count by method, route, and status code
// - Request duration (latency)
// - Panics, as status code 500; they are passed on to the caller
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wrap the response writer to capture the status code
		recorder := &statusRecorder{
			ResponseWriter: w,
			statusCode:     http.StatusOK, // default if not explicitly set
		}

		// Record start time for duration measurement
		startTime := time.Now()

		// Stays true when the handler panics. The panic is not recovered here:
		// middleware.Recoverer, further out, logs it and answers.
		panicked := true
		defer func() {
			// Calculate request duration in seconds
			duration := time.Since(startTime).Seconds()

			// A panic counts as 500, whatever status was sent before it
			statusCode := recorder.statusCode
			if panicked {
				statusCode = http.StatusInternalServerError
			}

			// Labels come from a fixed set, never from the request itself:
			// a series is kept in memory until the process ends.
			method, path := methodLabel(r.Method), pathLabel(r)

			// Record metrics
			statusStr := strconv.Itoa(statusCode) // three digits, or net/http panicked

			RecordRequest(method, path, statusStr)
			RecordRequestDuration(method, path, statusStr, duration)
		}()

		// Call the next handler
		next.ServeHTTP(recorder, r)
		panicked = false
	})
}

// methodLabel returns the method if it is one of the standard HTTP methods,
// otherMethod for anything else: clients can invent methods.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return otherMethod
}

// pathLabel returns the route the request belongs to, e.g. /dnszone/:id, or
// unmatchedPath when the router has no route for its method and path.
//
// The router is asked again instead of reading RoutePattern() after the
// request: when the auth middleware refuses a request, routing stopped at the
// mount point, and the pattern is only "/*" or "/admin/api/*".
func pathLabel(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil || rctx.Routes == nil {
		return unmatchedPath
	}
	// The same path chi routes on
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	if path == "" {
		path = "/"
	}
	pattern := rctx.Routes.Find(chi.NewRouteContext(), r.Method, path)
	if pattern == "" {
		return unmatchedPath
	}
	return normalizePattern(pattern)
}

// normalizePattern replaces the parameters of a route pattern by ":id", the
// form the path label has always had.
// Examples:
//
//	/dnszone/{zoneID} -> /dnszone/:id
//	/dnszone/{zoneID}/records/{recordID} -> /dnszone/:id/records/:id
func normalizePattern(pattern string) string {
	return routeParam.ReplaceAllString(pattern, ":id")
}
