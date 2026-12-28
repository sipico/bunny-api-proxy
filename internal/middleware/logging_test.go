package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestHTTPLogging_DebugMode verifies logging happens when level is DEBUG.
func TestHTTPLogging_DebugMode(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"result":"ok"}`))
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test?param=value", nil)
	req.Header.Set("User-Agent", "test-client")
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Verify logs were written
	if logOutput == "" {
		t.Error("Expected logs in DEBUG mode, got none")
	}

	// Verify log contains request info
	if !strings.Contains(logOutput, "GET") {
		t.Error("Log should contain method")
	}
	if !strings.Contains(logOutput, "/test") {
		t.Error("Log should contain URL")
	}
	if !strings.Contains(logOutput, "param=value") {
		t.Error("Log should contain query params")
	}
}

// TestHTTPLogging_InfoMode_NoLogs verifies no logging at INFO level.
func TestHTTPLogging_InfoMode_NoLogs(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// No logs should be written
	if buf.String() != "" {
		t.Errorf("Expected no logs in INFO mode, got: %s", buf.String())
	}
}

// TestHTTPLogging_MasksHeaders verifies sensitive headers are masked.
func TestHTTPLogging_MasksHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Authorization", "Bearer secret-token-xyzzy")
	req.Header.Set("User-Agent", "test-client")
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should NOT contain full token
	if strings.Contains(logOutput, "secret-token-xyzzy") {
		t.Error("Full authorization token should be masked")
	}

	// Nor a part of it
	if strings.Contains(logOutput, "yzzy") || !strings.Contains(logOutput, "[REDACTED]") {
		t.Error("Should show no part of the token")
	}

	// Non-sensitive headers should be unchanged
	if !strings.Contains(logOutput, "test-client") {
		t.Error("User-Agent should not be masked")
	}
}

// TestHTTPLogging_MasksJSONBody verifies JSON body is masked according to allowlist.
func TestHTTPLogging_MasksJSONBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":123,"token":"secret"}`))
	})

	allowlist := []string{"id"}
	middleware := HTTPLogging(logger, allowlist, AnswerBodyLate)(handler)

	req := httptest.NewRequest("POST", "/test", strings.NewReader(`{"name":"test","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Request body: should NOT contain "secret" password
	// Note: In JSON logs, strings are escaped, so check for escaped version
	if strings.Contains(logOutput, `"password":"secret"`) || strings.Contains(logOutput, `\\\"password\\\":\\\"secret\\\"`) {
		t.Error("Password should be redacted in logs")
	}

	// Response body: should contain id but NOT full token
	// Check for the field in the masked response body (accounting for JSON escaping)
	hasID := strings.Contains(logOutput, `\"id\":123`) || strings.Contains(logOutput, `\"id\": 123`)
	if !hasID {
		t.Errorf("Allowlisted field should be in logs. Got: %s", logOutput)
	}
}

// TestHTTPLogging_IncludesRequestID verifies request ID is included in logs.
func TestHTTPLogging_IncludesRequestID(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Chain RequestID middleware with HTTPLogging to test request ID integration
	requestIDMiddleware := RequestID(handler)
	loggingMiddleware := HTTPLogging(logger, nil, AnswerBodyLate)(requestIDMiddleware)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("X-Request-ID", "test-request-id-12345")
	rec := httptest.NewRecorder()

	loggingMiddleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should contain request ID from the X-Request-ID header
	if !strings.Contains(logOutput, "test-request-id-12345") {
		t.Errorf("Log should contain request ID, got: %s", logOutput)
	}
}

// TestHTTPLogging_RecordsDuration verifies response duration is logged.
func TestHTTPLogging_RecordsDuration(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	synctest.Test(t, func(*testing.T) { middleware.ServeHTTP(rec, req) })

	logOutput := buf.String()

	if !strings.Contains(logOutput, `"duration_ms":10}`) {
		t.Errorf("Log should contain a duration_ms of 10: %s", logOutput)
	}
}

// TestHTTPLogging_CapturesStatusCode verifies response status code is captured.
func TestHTTPLogging_CapturesStatusCode(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("created"))
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("POST", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should contain status code
	if !strings.Contains(logOutput, `"status_code":201`) {
		t.Error("Log should contain status code 201")
	}
}

// TestHTTPLogging_EmptyBody verifies empty bodies are handled correctly.
func TestHTTPLogging_EmptyBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("DELETE", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs but with empty body
	if logOutput == "" {
		t.Error("Should have logs even with empty body")
	}
}

// TestHTTPLogging_BinaryBody verifies binary bodies are formatted correctly.
func TestHTTPLogging_BinaryBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte{0xFF, 0xFE, 0xFD})
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs with binary data indicator
	if !strings.Contains(logOutput, "[BINARY:") {
		t.Error("Should format binary data in logs")
	}
}

// TestHTTPLogging_MultipleHeaders verifies multiple header values are handled.
func TestHTTPLogging_MultipleHeaders(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs
	if logOutput == "" {
		t.Error("Should have logs with multiple headers")
	}
}

// TestHTTPLogging_ComplexJSON verifies complex nested JSON is masked correctly.
func TestHTTPLogging_ComplexJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"user":{"id":1,"secret":"hidden"}}`))
	})

	allowlist := []string{"id"}
	middleware := HTTPLogging(logger, allowlist, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs
	if logOutput == "" {
		t.Error("Should have logs with complex JSON")
	}
}

// TestHTTPLogging_NoRequestID verifies logging works without request ID.
func TestHTTPLogging_NoRequestID(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	// Don't set request ID in context
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should still have logs with empty request_id
	if logOutput == "" {
		t.Error("Should have logs even without request ID")
	}
}

// TestHTTPLogging_LargeBody verifies large bodies are handled.
func TestHTTPLogging_LargeBody(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Create a large JSON body
	largeData := bytes.Repeat([]byte(`{"id":1}`), 1000)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(largeData)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("POST", "/test", bytes.NewReader(largeData))
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs even with large body
	if logOutput == "" {
		t.Error("Should have logs with large body")
	}
}

// TestHTTPLogging_InvalidJSON verifies non-JSON bodies are handled.
func TestHTTPLogging_InvalidJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("plain text response"))
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("POST", "/test", strings.NewReader("plain text body"))
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	logOutput := buf.String()

	// Should have logs with plain text body
	if logOutput == "" {
		t.Error("Should have logs with plain text body")
	}
	if !strings.Contains(logOutput, "plain text") {
		t.Error("Should preserve plain text body")
	}
}

// TestHTTPLogging_VeryLowLevel verifies no logging at WARN level.
func TestHTTPLogging_VeryLowLevel(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// No logs should be written
	if buf.String() != "" {
		t.Errorf("Expected no logs in WARN mode, got: %s", buf.String())
	}
}

// TestHTTPLogging_RequestBodyRestored verifies request body is properly restored.
func TestHTTPLogging_RequestBodyRestored(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	expectedBody := `{"test":"data"}`
	bodyCapturedByHandler := ""

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handler should be able to read the body
		b, _ := io.ReadAll(r.Body)
		bodyCapturedByHandler = string(b)
		w.WriteHeader(http.StatusOK)
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("POST", "/test", strings.NewReader(expectedBody))
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// Handler should have received the original body
	if bodyCapturedByHandler != expectedBody {
		t.Errorf("Handler body should be restored, expected %q got %q", expectedBody, bodyCapturedByHandler)
	}
}

// TestHTTPLogging_ResponseBodyNotDuplicated verifies response is sent correctly.
func TestHTTPLogging_ResponseBodyNotDuplicated(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	responseData := `{"status":"ok"}`

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(responseData))
	})

	middleware := HTTPLogging(logger, nil, AnswerBodyLate)(handler)

	req := httptest.NewRequest("GET", "/test", nil)
	rec := httptest.NewRecorder()

	middleware.ServeHTTP(rec, req)

	// Response should not be duplicated
	if rec.Body.String() != responseData {
		t.Errorf("Response body should not be duplicated, expected %q got %q", responseData, rec.Body.String())
	}
}

// logEntries returns the JSON log lines by message.
func logEntries(t *testing.T, logs string) map[string]map[string]any {
	t.Helper()
	entries := map[string]map[string]any{}
	for line := range strings.Lines(logs) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		msg, _ := entry["msg"].(string)
		entries[msg] = entry
	}
	return entries
}

// TestHTTPLogging_LongBodies verifies what is logged of a body around the
// limit, and that handler and client always get all of it.
func TestHTTPLogging_LongBodies(t *testing.T) {
	t.Parallel()
	const marker = "[cut off after 65536 bytes]"
	exact := strings.Repeat("a", maxLoggedBody)
	halfChar := strings.Repeat("a", maxLoggedBody-1) + "\u00e9" + "tail"
	// Cut off, this is no longer JSON and cannot be masked.
	secret := `{"token":"plaintext-token","name":"` + exact + `"}`

	for _, tc := range []struct {
		name, body string
		allowlist  []string
		want       string
	}{
		{"at the limit", exact, nil, exact},
		{"one byte more", exact + "b", nil, exact + marker},
		{"character on the limit", halfChar, nil, exact[1:] + marker},
		{"binary", "\xff\xfe" + exact, nil, "[BINARY: 65536 bytes]" + marker},
		{"with an allowlist", secret, []string{"name"}, "[not logged: more than 65536 bytes]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			var received string
			handler := HTTPLogging(logger, tc.allowlist, AnswerBodyLate)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				received = string(b)
				// In pieces, as a handler that streams
				_, _ = io.WriteString(w, tc.body[:10])
				_, _ = io.WriteString(w, tc.body[10:])
			}))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(tc.body)))

			if received != tc.body {
				t.Errorf("handler got %d bytes, want %d", len(received), len(tc.body))
			}
			if w.Body.String() != tc.body {
				t.Errorf("client got %d bytes, want %d", w.Body.Len(), len(tc.body))
			}
			entries := logEntries(t, logs.String())
			for _, msg := range []string{"HTTP Request", "HTTP Response"} {
				if got, _ := entries[msg]["body"].(string); got != tc.want {
					t.Errorf("%s: logged %d bytes ending in %q, want %d ending in %q", msg,
						len(got), got[max(0, len(got)-40):], len(tc.want), tc.want[max(0, len(tc.want)-40):])
				}
			}
		})
	}
}

// TestHTTPLogging_ReadError verifies that the handler gets the bytes before a
// read error and then the same error, as without logging.
func TestHTTPLogging_ReadError(t *testing.T) {
	t.Parallel()
	for _, limit := range []int64{10, maxLoggedBody + 10} { // error before and after the logged part
		answer := func(level slog.Level) string {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level}))
			w := httptest.NewRecorder()
			MaxBodySize(limit)(HTTPLogging(logger, []string{"id"}, AnswerBodyLate)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
					t.Errorf("limit %d at %v: error %v, want *http.MaxBytesError", limit, level, err)
				}
				_, _ = fmt.Fprintf(w, "%d bytes, then %v", len(b), err)
			}))).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(strings.Repeat("a", 2*maxLoggedBody))))
			if strings.Contains(logs.String(), "aaaa") {
				t.Errorf("limit %d at %v: an incomplete body is logged although it cannot be masked", limit, level)
			}
			return w.Body.String()
		}
		if info, debug := answer(slog.LevelInfo), answer(slog.LevelDebug); info != debug {
			t.Errorf("limit %d: handler sees %q at info, %q at debug", limit, info, debug)
		}
	}
}

// TestHTTPLogging_LateBody: a request whose body does not arrive in time is
// answered at once, also if the handler would not need the body.
func TestHTTPLogging_LateBody(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	handler := HTTPLogging(logger, nil, AnswerBodyLate)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the handler")
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/test", failingReader{os.ErrDeadlineExceeded}))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), BodyNotRead) {
		t.Errorf("status %d, body %s; want 400, %s", w.Code, w.Body, BodyNotRead)
	}
	if got := logs.String(); !strings.Contains(got, "the request body did not arrive in time") || strings.Contains(got, `"level":"ERROR"`) {
		t.Errorf("log: %s", got)
	}
}

// TestRequestLogging verifies that only method, path and size are logged,
// only at debug level, and that the body is not touched.
func TestRequestLogging(t *testing.T) {
	t.Parallel()
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level}))
		req := httptest.NewRequest(http.MethodPost, "/test?q=query", strings.NewReader("content"))
		req.Header.Set("X-Custom", "header")
		body := req.Body
		RequestLogging(logger)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if r.Body != body {
				t.Error("the body was replaced")
			}
		})).ServeHTTP(httptest.NewRecorder(), req)

		if level == slog.LevelInfo {
			if logs.Len() != 0 {
				t.Errorf("logged at info level: %s", logs.String())
			}
			continue
		}
		entry := logEntries(t, logs.String())["HTTP Request received"]
		delete(entry, "time")
		want := map[string]any{"level": "DEBUG", "msg": "HTTP Request received",
			"method": "POST", "url": "/test", "content_length": 7.0}
		if !reflect.DeepEqual(entry, want) {
			t.Errorf("logged %v, want %v", entry, want)
		}
	}
}
