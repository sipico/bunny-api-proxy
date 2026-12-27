package proxy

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

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// TestHandleBunnyError_Log: the answer to the client leaves the cause out, so
// the log must have it. Not parallel: it replaces the default logger.
func TestHandleBunnyError_Log(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, tc := range []struct {
		err    error
		status int
		msg    string
	}{
		{fmt.Errorf("cause: %w", context.DeadlineExceeded), http.StatusGatewayTimeout, "bunny.net did not answer in time"},
		{fmt.Errorf("cause: %w", auth.ErrRecheck), http.StatusInternalServerError, "could not check the token again before a change"},
		{fmt.Errorf("cause: %w", &bunny.APIError{StatusCode: http.StatusOK, ErrorKey: "wrong_zone"}), http.StatusBadGateway, "unexpected status from bunny.net"},
		{errors.New("cause: something new"), http.StatusInternalServerError, "bunny.net API error"},
	} {
		var logs bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		w := httptest.NewRecorder()
		handleBunnyError(w, httptest.NewRequest(http.MethodPut, "/dnszone/1/records", nil), tc.err)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "cause") {
			t.Errorf("%v: answer %d %s, want %d without the cause", tc.err, w.Code, w.Body, tc.status)
		}
		if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"level":"ERROR","msg":"`+tc.msg+`"`) || !strings.Contains(got, `"error":"cause: `) {
			t.Errorf("%v: log %s, want one line %q with the cause", tc.err, got, tc.msg)
		}
	}
}
