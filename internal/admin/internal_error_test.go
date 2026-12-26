package admin

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockstore"
)

// TestStorageErrors: a failure of the database is logged and gives 500, also
// while the token is looked up (not 401: the token may be fine, and the log
// must not call it invalid). If the client has disconnected, it is no failure.
func TestStorageErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		lookUp, list  error
		clientGone    bool
		status        int
		level, inLogs string
	}{
		{"token lookup", errors.New("disk error"), nil, false, 500, "ERROR", "failed to look up the token"},
		{"handler", nil, errors.New("disk error"), false, 500, "ERROR", "failed to list tokens"},
		{"token lookup, client gone", context.Canceled, nil, true, 499, "INFO", "client disconnected before the answer"},
		{"handler, client gone", nil, context.Canceled, true, 499, "INFO", "client disconnected before the answer"},
		{"real failure, client gone", nil, errors.New("disk error"), true, 500, "ERROR", "failed to list tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &mockstore.MockStorage{
				GetTokenByHashFunc: func(context.Context, string) (*storage.Token, error) {
					return &storage.Token{ID: 1, Name: "admin", IsAdmin: true}, tc.lookUp
				},
				ListTokensFunc: func(context.Context) ([]*storage.Token, error) { return nil, tc.list },
			}
			var logs bytes.Buffer
			h := NewHandler(store, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
			ctx, cancel := context.WithCancel(auth.WithAdmin(t.Context(), true))
			defer cancel()
			if tc.clientGone {
				cancel()
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/tokens", nil)
			req.Header.Set("AccessKey", "some-token")
			w := httptest.NewRecorder()
			h.NewRouter().ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Errorf("status %d, want %d", w.Code, tc.status)
			}
			if got := logs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"level":"`+tc.level+`","msg":"`+tc.inLogs+`"`) {
				t.Errorf("log %s, want one line %s %q", got, tc.level, tc.inLogs)
			}
		})
	}
}
