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
	"time"

	"github.com/go-chi/chi/v5"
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
		key           string
		lookUp, list  error
		clientGone    bool
		status        int
		level, inLogs string
	}{
		{"token lookup", "some-token", errors.New("disk error"), nil, false, 500, "ERROR", "failed to look up the token"},
		{"token lookup, master key", "master-key", errors.New("disk error"), nil, false, 500, "ERROR", "failed to look up the token"},
		{"handler", "some-token", nil, errors.New("disk error"), false, 500, "ERROR", "failed to list tokens"},
		{"token lookup, client gone", "some-token", context.Canceled, nil, true, 499, "INFO", "client disconnected before the answer"},
		{"handler, client gone", "some-token", nil, context.Canceled, true, 499, "INFO", "client disconnected before the answer"},
		{"real failure, client gone", "some-token", nil, errors.New("disk error"), true, 500, "ERROR", "failed to list tokens"},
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
			h.SetBootstrapService(auth.NewBootstrapService(store, "master-key"))
			ctx, cancel := context.WithCancel(auth.WithAdmin(t.Context(), true))
			defer cancel()
			if tc.clientGone {
				cancel()
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/tokens", nil)
			req.Header.Set("AccessKey", tc.key)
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

// TestChanges_ClientDisconnects: the client leaves while the database makes a
// change. The change is completed and logged: without a cancelled context
// there is no doubt whether it was made. If the client has left before, nothing
// is changed.
func TestChanges_ClientDisconnects(t *testing.T) {
	t.Parallel()
	scoped := `{"name":"n","zones":[1],"actions":["add_record"],"record_types":["TXT"]}`
	for _, tc := range []struct{ name, method, path, body, msg string }{
		{"create token", http.MethodPost, "/api/tokens", scoped, "token created"},
		{"first token", http.MethodPost, "/api/tokens", `{"name":"n","is_admin":true}`, "token created"},
		{"delete token", http.MethodDelete, "/api/tokens/2", "", "token deleted"},
		{"add permission", http.MethodPost, "/api/tokens/2/permissions", `{"zone_id":1,"allowed_actions":["add_record"],"record_types":["TXT"]}`, "permission added"},
		{"delete permission", http.MethodDelete, "/api/tokens/2/permissions/3", "", "permission deleted"},
	} {
		for _, before := range []bool{false, true} {
			ctx, cancel := context.WithCancel(auth.WithAdmin(t.Context(), true))
			if tc.name == "first token" {
				ctx = auth.WithMasterKey(ctx, true)
			}
			changed := false
			change := func(ctx context.Context) error {
				cancel()
				if ctx.Err() == nil {
					changed = true
				}
				return ctx.Err()
			}
			store := &mockstore.MockStorage{
				GetTokenByIDFunc: func(context.Context, int64) (*storage.Token, error) { return &storage.Token{ID: 2}, nil },
				CreateTokenWithPermissionsFunc: func(ctx context.Context, _ string, _ bool, _ string, _ *time.Time, _ []*storage.Permission) (*storage.Token, error) {
					return &storage.Token{ID: 2}, change(ctx)
				},
				CreateFirstAdminTokenFunc: func(ctx context.Context, _, _ string) (*storage.Token, error) {
					return &storage.Token{ID: 2}, change(ctx)
				},
				DeleteTokenFunc: func(ctx context.Context, _ int64) error { return change(ctx) },
				AddPermissionForTokenFunc: func(ctx context.Context, _ int64, p *storage.Permission) (*storage.Permission, error) {
					return p, change(ctx)
				},
				RemovePermissionForTokenFunc: func(ctx context.Context, _, _ int64) error { return change(ctx) },
			}
			if before {
				cancel()
			}
			var logs bytes.Buffer
			h := NewHandler(store, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
			r := chi.NewRouter()
			r.Post("/api/tokens", h.HandleCreateUnifiedToken)
			r.Delete("/api/tokens/{id}", h.HandleDeleteUnifiedToken)
			r.Post("/api/tokens/{id}/permissions", h.HandleAddTokenPermission)
			r.Delete("/api/tokens/{id}/permissions/{pid}", h.HandleDeleteTokenPermission)
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.body)))
			if logged := strings.Contains(logs.String(), `"msg":"`+tc.msg+`"`); changed == before || logged != changed {
				t.Errorf("%s, client left before %v: changed %v, logged %v: %s", tc.name, before, changed, logged, logs.String())
			}
		}
	}
}
