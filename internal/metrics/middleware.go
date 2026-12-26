package metrics

import (
	"net/http"
	"regexp"
	"time"
)

// numericSegment is a compiled regex that matches numeric path segments
// It's compiled once at package init time for efficiency
var numericSegment = regexp.MustCompile(`/(\d+)`)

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

// Middleware returns an HTTP middleware that records Prometheus metrics for each request.
// It tracks:
// - Request count by method, path, and status code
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

			// Normalize the path to avoid cardinality explosion
			// e.g., /dnszone/123 becomes /dnszone/:id
			normalizedPath := normalizePath(r.URL.Path)

			// Record metrics
			statusStr := http.StatusText(statusCode)
			if statusStr == "" {
				statusStr = "UNKNOWN"
			}

			RecordRequest(r.Method, normalizedPath, statusStr)
			RecordRequestDuration(r.Method, normalizedPath, statusStr, duration)
		}()

		// Call the next handler
		next.ServeHTTP(recorder, r)
		panicked = false
	})
}

// normalizePath takes a request path and returns a normalized version for use as a metric label.
// This prevents cardinality explosion from unique IDs in paths.
// Examples:
//
//	/dnszone/123 -> /dnszone/:id
//	/dnszone/456/records/789 -> /dnszone/:id/records/:id
func normalizePath(path string) string {
	return numericSegment.ReplaceAllString(path, "/:id")
}
