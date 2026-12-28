package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := Deadline(30 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			if err := r.Context().Err(); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
				t.Errorf("context ended after %v with %v, want 30s and a deadline error", time.Since(start), err)
			}
			w.WriteHeader(http.StatusTeapot)
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("status %d, want the handler's own answer", w.Code)
		}
	})
}

// TestDeadline_ClientGone: a client that disconnects still cancels the
// request, which is not a deadline error.
func TestDeadline_ClientGone(t *testing.T) {
	t.Parallel()
	ctx, disconnect := context.WithCancel(context.Background())
	h := Deadline(time.Hour)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		disconnect()
		<-r.Context().Done()
		if err := r.Context().Err(); !errors.Is(err, context.Canceled) {
			t.Errorf("context error %v, want canceled", err)
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
}

// TestOutOfTime: only the end of the request's time gives 503. A client that
// disconnected, and any other error, are not for this answer.
func TestOutOfTime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		late bool
	}{
		{context.DeadlineExceeded, true},
		{fmt.Errorf("failed to query: %w", context.DeadlineExceeded), true},
		{context.Canceled, false},
		{errors.New("disk error"), false},
	} {
		w := httptest.NewRecorder()
		text, late := OutOfTime(w, tc.err)
		retry := w.Header().Get("Retry-After")
		if late != tc.late || (text != "") != tc.late || (retry == "10") != tc.late || (retry != "") != tc.late {
			t.Errorf("%v: %v, text %q, Retry-After %q", tc.err, late, text, retry)
		}
	}
}
