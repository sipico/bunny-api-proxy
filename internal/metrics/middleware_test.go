package metrics

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
)

// TestMetricsMiddleware verifies that the middleware records request metrics
func TestMetricsMiddleware(t *testing.T) {
	t.Parallel()

	// Create a test handler that returns 200
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	// Wrap it with metrics middleware
	handler := Middleware(testHandler)

	// Create a request
	req := httptest.NewRequest("GET", "/dnszone", nil)
	w := httptest.NewRecorder()

	// Serve the request
	handler.ServeHTTP(w, req)

	// Check response
	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestMetricsMiddlewareRecords404 verifies middleware records 404 errors
func TestMetricsMiddlewareRecords404(t *testing.T) {
	t.Parallel()

	// Create a test handler that returns 404
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/nonexistent", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", w.Code)
	}
}

// TestMetricsMiddlewareRecords500 verifies middleware records 500 errors
func TestMetricsMiddlewareRecords500(t *testing.T) {
	t.Parallel()

	// Create a test handler that returns 500
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("POST", "/dnszone", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status 500, got %d", w.Code)
	}
}

// TestMetricsMiddlewarePreservesResponseBody verifies middleware doesn't interfere with response
func TestMetricsMiddlewarePreservesResponseBody(t *testing.T) {
	t.Parallel()

	expectedBody := "test response"

	// Create a test handler with response body
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(expectedBody))
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/dnszone", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Body.String() != expectedBody {
		t.Errorf("expected body %q, got %q", expectedBody, w.Body.String())
	}
}

// TestMetricsMiddlewareRecordsMethod verifies middleware records HTTP method
func TestMetricsMiddlewareRecordsMethod(t *testing.T) {
	t.Parallel()

	tests := []struct {
		method string
		path   string
	}{
		{"GET", "/dnszone"},
		{"POST", "/dnszone"},
		{"DELETE", "/dnszone/123"},
		{"PUT", "/dnszone/456"},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			handler := Middleware(testHandler)

			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("expected status 200, got %d", w.Code)
			}
		})
	}
}

// TestMetricsMiddlewareHandlesVariousStatusCodes verifies different status codes are recorded
func TestMetricsMiddlewareHandlesVariousStatusCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		statusCode int
	}{
		{"200 OK", http.StatusOK},
		{"201 Created", http.StatusCreated},
		{"400 Bad Request", http.StatusBadRequest},
		{"401 Unauthorized", http.StatusUnauthorized},
		{"403 Forbidden", http.StatusForbidden},
		{"404 Not Found", http.StatusNotFound},
		{"500 Internal Server Error", http.StatusInternalServerError},
		{"503 Service Unavailable", http.StatusServiceUnavailable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.statusCode)
			})

			handler := Middleware(testHandler)

			req := httptest.NewRequest("GET", "/test", nil)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != tt.statusCode {
				t.Errorf("expected status %d, got %d", tt.statusCode, w.Code)
			}
		})
	}
}

// TestStatusRecorderWrite tests the Write method of statusRecorder
func TestStatusRecorderWrite(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Write without calling WriteHeader - should default to 200
		w.Write([]byte("test"))
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// Should default to 200
	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	if w.Body.String() != "test" {
		t.Errorf("expected body 'test', got %q", w.Body.String())
	}
}

// TestStatusRecorderMultipleWriteHeaders verifies WriteHeader is only called once
func TestStatusRecorderMultipleWriteHeaders(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Second WriteHeader call should be ignored
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("ok"))
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// Should be 200 (first call), not 500 (second call)
	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestMetricsMiddlewareRootPath tests handling of root path
func TestMetricsMiddlewareRootPath(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestMetricsMiddlewareWriteAfterWriteHeader tests that Write after WriteHeader works
func TestMetricsMiddlewareWriteAfterWriteHeader(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		n, err := w.Write([]byte("created"))
		if err != nil {
			t.Errorf("unexpected write error: %v", err)
		}
		if n != 7 {
			t.Errorf("expected 7 bytes written, got %d", n)
		}
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("POST", "/create", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d", w.Code)
	}

	if w.Body.String() != "created" {
		t.Errorf("expected body 'created', got %q", w.Body.String())
	}
}

// TestMetricsMiddlewareComplexPath tests handling of paths with multiple segments
func TestMetricsMiddlewareComplexPath(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("response"))
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/admin/api/tokens/123/permissions/456", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestMetricsMiddlewareZeroStatusCode tests handling when status code is 0
func TestMetricsMiddlewareZeroStatusCode(t *testing.T) {
	t.Parallel()

	// Handler that doesn't write a status code (defaults to 200)
	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Don't write anything - status code stays 0, should default to 200
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// httptest.ResponseRecorder defaults to 200 when no status is written
	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestStatusRecorderWriteAfterWriteHeader tests multiple Write calls
func TestStatusRecorderWriteAfterWriteHeader(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("hello"))
		w.Write([]byte(" "))
		w.Write([]byte("world"))
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	if w.Body.String() != "hello world" {
		t.Errorf("expected body 'hello world', got %q", w.Body.String())
	}
}

// TestMetricsMiddlewareDifferentMethods tests various HTTP methods
func TestMetricsMiddlewareDifferentMethods(t *testing.T) {
	t.Parallel()

	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}

	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			handler := Middleware(testHandler)

			req := httptest.NewRequest(method, "/api/test", nil)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("expected status 200 for %s, got %d", method, w.Code)
			}
		})
	}
}

// TestMetricsMiddlewareEmptyWrite tests Write with empty data
func TestMetricsMiddlewareEmptyWrite(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte{}) // Empty write
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

// TestMetricsMiddlewareLargePayload tests with large response payload
func TestMetricsMiddlewareLargePayload(t *testing.T) {
	t.Parallel()

	testHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Write a large payload in multiple chunks
		for range 100 {
			w.Write([]byte("data chunk "))
		}
	})

	handler := Middleware(testHandler)

	req := httptest.NewRequest("GET", "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	if w.Body.Len() == 0 {
		t.Error("expected non-empty response body")
	}
}

// routed returns a router with the middleware and one route: the path label is
// the route, so without a router every request counts as unmatched.
func routed(path string, handler http.HandlerFunc) http.Handler {
	r := chi.NewRouter()
	r.Use(Middleware)
	r.Get(path, handler)
	return r
}

// TestMetricsMiddlewareNormalStatus: a request that does not panic is counted
// once, with the status that was sent.
func TestMetricsMiddlewareNormalStatus(t *testing.T) {
	// Not parallel: Init() modifies global state
	reg := prometheus.NewRegistry()
	if err := Init(reg, "1.2.3"); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	for _, tc := range []struct {
		path string
		send int // 0: the handler does not call WriteHeader
		want string
	}{
		{"/normal-no-header", 0, "200"},
		{"/normal-404", http.StatusNotFound, "404"},
		{"/normal-499", 499, "499"}, // a client that disconnects; HTTP has no text for it
	} {
		handler := routed(tc.path, func(w http.ResponseWriter, _ *http.Request) {
			if tc.send != 0 {
				w.WriteHeader(tc.send)
			}
		})
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", tc.path, nil))
		checkCountedOnce(t, reg, tc.path, tc.want)
	}
}

// checkCountedOnce expects one GET of path, counted under status only.
func checkCountedOnce(t *testing.T, reg *prometheus.Registry, path, status string) {
	t.Helper()
	text, err := getMetricsText(reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"requests_total", "request_duration_seconds_count"} {
		series := name + `{method="GET",path="` + path + `",status=`
		if strings.Count(text, series) != 1 || !strings.Contains(text, series+`"`+status+`"} 1`+"\n") {
			t.Errorf("%s: %s is not 1 for (only) status %q", path, name, status)
		}
	}
}

// TestMetricsMiddlewarePanic: a panic is counted as a 500, whatever status was
// sent before it, and reaches the caller unchanged. The middleware itself
// writes no answer: that is the job of middleware.Recoverer.
func TestMetricsMiddlewarePanic(t *testing.T) {
	// Not parallel: Init() modifies global state
	reg := prometheus.NewRegistry()
	if err := Init(reg, "1.2.3"); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}

	for _, tc := range []struct {
		path  string
		send  int // status sent before the panic, 0 for none
		value any
	}{
		{"/panic-before-header", 0, "intentional"},
		{"/panic-after-header", http.StatusOK, "intentional"},
		{"/panic-abort", 0, http.ErrAbortHandler},
	} {
		w := httptest.NewRecorder()
		w.Code = 0
		handler := routed(tc.path, func(w http.ResponseWriter, _ *http.Request) {
			if tc.send != 0 {
				w.WriteHeader(tc.send)
			}
			panic(tc.value)
		})
		func() {
			defer func() {
				if got := recover(); got != tc.value {
					t.Errorf("%s: recovered %v, want %v", tc.path, got, tc.value)
				}
			}()
			handler.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		}()
		if w.Code != tc.send {
			t.Errorf("%s: status %d written, want %d", tc.path, w.Code, tc.send)
		}
		checkCountedOnce(t, reg, tc.path, "500")
	}
}

// TestMetricsMiddlewareInvalidStatus: net/http panics for a status that has
// not three digits. It is counted as a 500, so there are at most 900 values.
func TestMetricsMiddlewareInvalidStatus(t *testing.T) {
	// Not parallel: Init() modifies global state
	reg := prometheus.NewRegistry()
	if err := Init(reg, "1.2.3"); err != nil {
		t.Fatalf("Init() failed: %v", err)
	}
	for _, status := range []int{-1, 0, 99, 1000} {
		path := fmt.Sprintf("/invalid-status-%d", status)
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("status %d: no panic", status)
				}
			}()
			routed(path, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
		}()
		checkCountedOnce(t, reg, path, "500")
	}
}

// TestNormalizePattern tests the path label of the route patterns
func TestNormalizePattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input    string
		expected string
	}{
		{"/dnszone", "/dnszone"},
		{"/dnszone/{zoneID}", "/dnszone/:id"},
		{"/dnszone/{zoneID}/records", "/dnszone/:id/records"},
		{"/dnszone/{zoneID}/records/{recordID}", "/dnszone/:id/records/:id"},
		{"/health", "/health"},
		{"/admin/api/tokens", "/admin/api/tokens"},
		{"/admin/api/tokens/{id}", "/admin/api/tokens/:id"},
		{"/admin/api/tokens/{id}/permissions/{pid}", "/admin/api/tokens/:id/permissions/:id"},
		{"/metrics", "/metrics"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := normalizePattern(tt.input)
			if result != tt.expected {
				t.Errorf("normalizePattern(%q) = %q, expected %q", tt.input, result, tt.expected)
			}
		})
	}
}

// TestMetricsMiddlewareInvalidUTF8Path verifies that a path that is not valid
// UTF-8 is counted like any other: Prometheus refuses it as a label value.
func TestMetricsMiddlewareInvalidUTF8Path(t *testing.T) {
	t.Parallel()

	handler := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	req := httptest.NewRequest("GET", "/%ff", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req) // must not panic

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status 401, got %d", w.Code)
	}
}

// TestPathLabel verifies the label through nested routers, also when a
// middleware refuses the request before routing is finished.
func TestPathLabel(t *testing.T) {
	t.Parallel()

	var got string
	refuse := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	}
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			got = methodLabel(r.Method) + " " + pathLabel(r)
		})
	})
	r.Get("/", ok)
	r.Route("/open", func(r chi.Router) { r.Get("/{id}/items/{item}", ok) })
	r.Route("/closed", func(r chi.Router) { r.Use(refuse); r.Get("/{id}", ok) })

	for _, tt := range []struct{ method, path, want string }{
		{"GET", "/", "GET /"},
		{"GET", "", "GET /"},
		{"GET", "/open/1/items/2", "GET /open/:id/items/:id"},
		{"GET", "/open/a%2Fb/items/2", "GET /open/:id/items/:id"}, // routed on the escaped path
		{"GET", "/closed/1", "GET /closed/:id"},
		{"GET", "/closed/1/more", "GET unmatched"},
		{"POST", "/open/1/items/2", "POST unmatched"},
		{"INVENTED", "/", "other unmatched"},
	} {
		req := httptest.NewRequest(tt.method, "http://proxy.example"+tt.path, nil)
		r.ServeHTTP(httptest.NewRecorder(), req)
		if got != tt.want {
			t.Errorf("%s %q: label %q, want %q", tt.method, tt.path, got, tt.want)
		}
	}
}
