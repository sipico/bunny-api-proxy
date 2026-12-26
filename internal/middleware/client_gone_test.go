package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestClientGone: only a cancelled call of a client that has disconnected
// counts, not a failure at the same time or the deadline of the request.
func TestClientGone(t *testing.T) {
	t.Parallel()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	late, cancelLate := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelLate()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"client gone", gone, fmt.Errorf("query: %w", context.Canceled), true},
		{"other failure", gone, errors.New("disk error"), false},
		{"client still there", t.Context(), context.Canceled, false},
		{"deadline", late, context.DeadlineExceeded, false},
	} {
		var logs bytes.Buffer
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(tc.ctx, http.MethodGet, "/x", nil)
		got := ClientGone(w, r, slog.New(slog.NewJSONHandler(&logs, nil)), tc.err)
		if got != tc.want || (w.Code == StatusClientClosedRequest) != tc.want || strings.Contains(logs.String(), `"level":"INFO"`) != tc.want {
			t.Errorf("%s: %v with status %d and log %q, want %v", tc.name, got, w.Code, logs.String(), tc.want)
		}
	}
}
