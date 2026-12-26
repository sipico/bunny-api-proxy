package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"uuid"
)

func TestRequestID_GeneratesUUID(t *testing.T) {
	t.Parallel()
	// Test that middleware generates a valid UUID when no header present
	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		// Verify ID is a valid UUID
		_, err := uuid.Parse(id)
		if err != nil {
			t.Errorf("Generated ID is not a valid UUID: %s", id)
		}

		// Verify ID is non-empty
		if id == "" {
			t.Error("Request ID should not be empty")
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// Verify response header contains the ID
	responseID := rec.Header().Get("X-Request-ID")
	if responseID == "" {
		t.Error("X-Request-ID header should be set in response")
	}

	// Verify it's a valid UUID
	_, err := uuid.Parse(responseID)
	if err != nil {
		t.Errorf("Response X-Request-ID is not a valid UUID: %s", responseID)
	}
}

// Users see and search for these IDs, so their format must not change: a
// version 4 UUID in lower case with dashes. uuid.Parse accepts other forms too.
func TestRequestID_GeneratedFormat(t *testing.T) {
	t.Parallel()
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	handler := RequestID(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for range 100 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/test", nil))
		if id := rec.Header().Get("X-Request-ID"); !uuidV4.MatchString(id) {
			t.Fatalf("request ID %q, want a version 4 UUID in lower case with dashes", id)
		}
	}
}

func TestRequestID_PreservesExistingID(t *testing.T) {
	t.Parallel()
	// Test that middleware uses existing X-Request-ID if present
	existingID := "test-request-id-12345"

	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		if id != existingID {
			t.Errorf("Expected ID %q, got %q", existingID, id)
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", existingID)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// Verify response header matches
	if rec.Header().Get("X-Request-ID") != existingID {
		t.Errorf("Response should preserve existing ID")
	}
}

func TestRequestID_UniquePerRequest(t *testing.T) {
	t.Parallel()
	// Test that each request gets a unique ID
	ids := make(map[string]bool)

	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())
		ids[id] = true
		w.WriteHeader(http.StatusOK)
	}))

	// Make multiple requests
	for range 10 {
		req := httptest.NewRequest("GET", "/test", nil)
		rec := httptest.NewRecorder()
		middleware.ServeHTTP(rec, req)
	}

	// All IDs should be unique
	if len(ids) != 10 {
		t.Errorf("Expected 10 unique IDs, got %d", len(ids))
	}
}

func TestGetRequestID_NoID(t *testing.T) {
	t.Parallel()
	// Test GetRequestID with context that has no ID
	ctx := context.Background()
	id := GetRequestID(ctx)

	if id != "" {
		t.Errorf("Expected empty string, got %q", id)
	}
}

func TestGetRequestID_WithID(t *testing.T) {
	t.Parallel()
	// Test GetRequestID with context that has an ID
	expectedID := "test-id-123"
	ctx := context.WithValue(context.Background(), requestIDKey, expectedID)

	id := GetRequestID(ctx)

	if id != expectedID {
		t.Errorf("Expected %q, got %q", expectedID, id)
	}
}

func TestRequestID_EmptyHeader(t *testing.T) {
	t.Parallel()
	// Test that empty X-Request-ID header triggers UUID generation
	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		// Should generate UUID, not use empty string
		if id == "" {
			t.Error("Should generate UUID when header is empty")
		}

		_, err := uuid.Parse(id)
		if err != nil {
			t.Errorf("Should generate valid UUID, got: %s", id)
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", "") // Empty header
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)
}

func TestRequestID_RejectsOversizedID(t *testing.T) {
	t.Parallel()
	// Test that oversized X-Request-ID (>128 chars) is rejected and UUID generated
	oversizedID := string(make([]byte, 1000))
	for range 1000 {
		oversizedID += "a"
	}

	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		// Should generate new UUID, not use oversized ID
		if id == oversizedID {
			t.Error("Should reject oversized ID and generate new UUID")
		}

		// Should be a valid UUID
		_, err := uuid.Parse(id)
		if err != nil {
			t.Errorf("Should generate valid UUID for oversized input, got: %s", id)
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", oversizedID)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)
}

func TestRequestID_RejectsNewlines(t *testing.T) {
	t.Parallel()
	// Test that X-Request-ID with newlines is rejected
	idWithNewline := "request-id-1234\nmalicious"

	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		// Should generate new UUID, not use ID with newlines
		if id == idWithNewline {
			t.Error("Should reject ID with newlines and generate new UUID")
		}

		// Should be a valid UUID
		_, err := uuid.Parse(id)
		if err != nil {
			t.Errorf("Should generate valid UUID for input with newlines, got: %s", id)
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", idWithNewline)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)
}

func TestRequestID_RejectsControlCharacters(t *testing.T) {
	t.Parallel()
	// Test that X-Request-ID with control characters is rejected
	idWithControl := "request-id\x00-with-null"

	middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := GetRequestID(r.Context())

		// Should generate new UUID, not use ID with control chars
		if id == idWithControl {
			t.Error("Should reject ID with control characters and generate new UUID")
		}

		// Should be a valid UUID
		_, err := uuid.Parse(id)
		if err != nil {
			t.Errorf("Should generate valid UUID for input with control chars, got: %s", id)
		}

		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", idWithControl)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)
}

func TestRequestID_AcceptsValidCustomFormats(t *testing.T) {
	t.Parallel()
	// Test that valid custom ID formats are accepted
	tests := []string{
		"request-id-12345",
		"request_id_12345",
		"request.id.12345",
		"req-id_123.456",
		"UPPERCASE-REQUEST-ID",
		"MixedCase_Request.ID-123",
	}

	for _, validID := range tests {
		t.Run(validID, func(t *testing.T) {
			middleware := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := GetRequestID(r.Context())

				// Valid IDs should be preserved
				if id != validID {
					t.Errorf("Expected ID %q, got %q", validID, id)
				}

				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest("GET", "/test", nil)
			req.Header.Set("X-Request-ID", validID)
			rec := httptest.NewRecorder()

			middleware.ServeHTTP(rec, req)
		})
	}
}
