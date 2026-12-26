package middleware

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// slowDatabase answers with err after a delay.
type slowDatabase struct {
	delay time.Duration
	err   error
}

func (d slowDatabase) Ping(ctx context.Context) error {
	select {
	case <-time.After(d.delay):
		return d.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestDatabaseCheck: one check after another, by clients that wait for a
// different time, and what each one adds to the log. The tests of /ready in
// cmd/bunny-api-proxy also have simultaneous checks.
func TestDatabaseCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		var check DatabaseCheck
		broken := errors.New("disk error")
		for i, step := range []struct {
			db         slowDatabase
			clientWait time.Duration
			ok         bool
			want       string
		}{
			{slowDatabase{0, nil}, time.Minute, true, ""},
			{slowDatabase{time.Hour, nil}, 499 * time.Millisecond, false, ""},
			{slowDatabase{time.Hour, nil}, 500 * time.Millisecond, false, `"ERROR","msg":"database unavailable","error":"no answer after 500ms: context canceled"`},
			{slowDatabase{0, broken}, time.Minute, false, ""},
			{slowDatabase{time.Hour, nil}, time.Millisecond, false, ""},
			{slowDatabase{time.Second, nil}, time.Minute, true, `"INFO","msg":"database available again"`},
			{slowDatabase{time.Hour, nil}, time.Minute, false, `"error":"no answer after 5s: context deadline exceeded"`},
			{slowDatabase{0, nil}, time.Minute, true, `"INFO","msg":"database available again"`},
			{slowDatabase{0, broken}, time.Minute, false, `"error":"disk error"`},
		} {
			logs.Reset()
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(step.clientWait, cancel)
			err := check.Ping(httptest.NewRequestWithContext(ctx, http.MethodGet, "/ready", nil), logger, step.db)
			cancel()
			if (err == nil) != step.ok {
				t.Errorf("check %d: error %v, want ok: %v", i, err, step.ok)
			}
			if got := logs.String(); (got == "") != (step.want == "") || strings.Count(got, "\n") > 1 || !strings.Contains(got, step.want) {
				t.Errorf("check %d: log %q, want %q", i, got, step.want)
			}
		}
	})
}
