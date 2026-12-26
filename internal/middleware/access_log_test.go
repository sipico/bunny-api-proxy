package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The lines in the full middleware chain are tested by TestRequestLog in
// cmd/bunny-api-proxy.

// TestAccessLog_WithoutStatus: a handler that writes nothing gives 200. If the
// connection is closed instead of an answer, the line says so.
func TestAccessLog_WithoutStatus(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		status  float64
		aborted any
	}{
		"nothing written": {func(http.ResponseWriter, *http.Request) {}, 200, nil},
		"aborted":         {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 0, true},
		"aborted later": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			panic(http.ErrAbortHandler)
		}, 202, true},
	} {
		var logs bytes.Buffer
		func() {
			defer func() {
				if value := recover(); (value != nil) != (tc.aborted != nil) {
					t.Errorf("%s: recovered %v", name, value)
				}
			}()
			AccessLog(slog.New(slog.NewJSONHandler(&logs, nil)))(tc.handler).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x?q=secret", nil))
		}()
		line := logEntries(t, logs.String())["Request completed"]
		if line["status"] != tc.status || line["aborted"] != tc.aborted || line["path"] != "/x" {
			t.Errorf("%s: %v, want status %v, aborted %v, path /x", name, line, tc.status, tc.aborted)
		}
	}
}
