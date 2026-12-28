package admin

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

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockstore"
)

// TestStorageErrors: a failure of the database is logged and gives 500, also
// while the token is looked up (not 401: the token may be fine, and the log
// must not call it invalid). If the time was over before the database answered,
// it is 503, and the client may try again. If the client has disconnected, it is
// no failure.
func TestStorageErrors(t *testing.T) {
	t.Parallel()
	noTime := fmt.Errorf("failed to query: %w", context.DeadlineExceeded)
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
		{"token lookup, no time left", "some-token", noTime, nil, false, 503, "ERROR", "failed to look up the token"},
		{"handler, no time left", "some-token", nil, noTime, false, 503, "ERROR", "failed to list tokens"},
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
			if retry := w.Header().Get("Retry-After"); (retry != "") != (tc.status == 503) {
				t.Errorf("status %d has Retry-After %q", w.Code, retry)
			}
			if timeout := strings.Contains(w.Body.String(), `"error":"timeout"`); timeout != (tc.status == 503) {
				t.Errorf("status %d has the body %s", w.Code, w.Body)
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

// TestChanges_NoTimeLeft: a request that has run out of time before its change
// gets an answer that says so, and nothing is changed: the methods of the
// store that make these changes panic here.
func TestChanges_NoTimeLeft(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, method, path, body string }{
		{"create token", http.MethodPost, "/api/tokens", `{"name":"n","zones":[1],"actions":["add_record"],"record_types":["TXT"]}`},
		{"delete token", http.MethodDelete, "/api/tokens/2", ""},
		{"add permission", http.MethodPost, "/api/tokens/2/permissions", `{"zone_id":1,"allowed_actions":["add_record"],"record_types":["TXT"]}`},
		{"delete permission", http.MethodDelete, "/api/tokens/2/permissions/3", ""},
	} {
		changed := errors.New("the store was asked to change something")
		store := &mockstore.MockStorage{
			GetTokenByHashFunc: func(context.Context, string) (*storage.Token, error) {
				return &storage.Token{ID: 1, Name: "admin", IsAdmin: true}, nil
			},
			HasAnyAdminTokenFunc: func(context.Context) (bool, error) { return true, nil },
			GetTokenByIDFunc:     func(context.Context, int64) (*storage.Token, error) { return &storage.Token{ID: 2}, nil },
			CreateTokenWithPermissionsFunc: func(context.Context, string, bool, string, *time.Time, []*storage.Permission) (*storage.Token, error) {
				panic(changed)
			},
			DeleteTokenFunc: func(context.Context, int64) error { panic(changed) },
			AddPermissionForTokenFunc: func(context.Context, int64, *storage.Permission) (*storage.Permission, error) {
				panic(changed)
			},
			RemovePermissionForTokenFunc: func(context.Context, int64, int64) error { panic(changed) },
		}
		var logs bytes.Buffer
		h := NewHandler(store, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
		h.SetBootstrapService(auth.NewBootstrapService(store, "master-key"))
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("AccessKey", "some-token")
		w := httptest.NewRecorder()
		h.NewRouter().ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "Nothing was changed.") {
			t.Errorf("%s: %d %s, want 503 with Retry-After, and that nothing was changed", tc.name, w.Code, w.Body.String())
		}
		if !strings.Contains(logs.String(), `"level":"ERROR","msg":"no time left for the change"`) {
			t.Errorf("%s: log %s", tc.name, logs.String())
		}
	}
}

// TestCreateToken_StateUnknown: the authentication worked, but then the proxy
// cannot find out whether it has been set up. No token is created.
func TestCreateToken_StateUnknown(t *testing.T) {
	t.Parallel()
	asked := 0
	store := &mockstore.MockStorage{
		GetTokenByHashFunc: func(context.Context, string) (*storage.Token, error) {
			return &storage.Token{ID: 1, Name: "admin", IsAdmin: true}, nil
		},
		HasAnyAdminTokenFunc: func(context.Context) (bool, error) {
			if asked++; asked > 1 { // the first time is the authentication
				return false, errors.New("disk error")
			}
			return true, nil
		},
		CreateTokenWithPermissionsFunc: func(context.Context, string, bool, string, *time.Time, []*storage.Permission) (*storage.Token, error) {
			t.Error("a token was created")
			return nil, errors.New("not expected")
		},
	}
	var logs bytes.Buffer
	h := NewHandler(store, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	h.SetBootstrapService(auth.NewBootstrapService(store, "master-key"))
	req := httptest.NewRequest(http.MethodPost, "/api/tokens", strings.NewReader(`{"name":"n","is_admin":true}`))
	req.Header.Set("AccessKey", "some-token")
	w := httptest.NewRecorder()
	h.NewRouter().ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "Failed to check bootstrap state") {
		t.Errorf("answer %d %s, want 500", w.Code, w.Body.String())
	}
	if !strings.Contains(logs.String(), `"level":"ERROR","msg":"failed to get bootstrap state"`) {
		t.Errorf("log %s", logs.String())
	}
}
