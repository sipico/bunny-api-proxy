package admin

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// busyStore is a real database that becomes busy just before a change: wait is
// called first.
type busyStore struct {
	*storage.SQLiteStorage
	wait func()
}

func (s *busyStore) CreateTokenWithPermissions(ctx context.Context, name string, isAdmin bool, keyHash string, expiresAt *time.Time, perms []*storage.Permission) (*storage.Token, error) {
	s.wait()
	return s.SQLiteStorage.CreateTokenWithPermissions(ctx, name, isAdmin, keyHash, expiresAt, perms)
}

func (s *busyStore) CreateFirstAdminToken(ctx context.Context, name, keyHash string) (*storage.Token, error) {
	s.wait()
	return s.SQLiteStorage.CreateFirstAdminToken(ctx, name, keyHash)
}

func (s *busyStore) DeleteToken(ctx context.Context, id int64) error {
	s.wait()
	return s.SQLiteStorage.DeleteToken(ctx, id)
}

func (s *busyStore) AddPermissionForToken(ctx context.Context, tokenID int64, perm *storage.Permission) (*storage.Permission, error) {
	s.wait()
	return s.SQLiteStorage.AddPermissionForToken(ctx, tokenID, perm)
}

func (s *busyStore) RemovePermissionForToken(ctx context.Context, tokenID, permID int64) error {
	s.wait()
	return s.SQLiteStorage.RemovePermissionForToken(ctx, tokenID, permID)
}

// content returns all tokens and permissions, except the token "other".
func content(t *testing.T, store *storage.SQLiteStorage) []string {
	t.Helper()
	tokens, err := store.ListTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, token := range tokens {
		if token.Name == "other" {
			continue
		}
		perms, err := store.GetPermissionsForToken(t.Context(), token.ID)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, fmt.Sprint(token.ID, token.Name))
		for _, perm := range perms {
			all = append(all, fmt.Sprint(token.ID, "permission", perm.ID, perm.ZoneID))
		}
	}
	slices.Sort(all)
	return all
}

// TestChanges_EndWhileWaiting: another change uses the database when a change
// wants to start. If the time of its request is over, or its client leaves, the
// change is not made later: nobody would know, and nobody would get the value
// of a new token. Before, it waited without a limit and was then made.
func TestChanges_EndWhileWaiting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, path, body string
		first                    bool // there is no admin token yet
	}{
		{name: "create token", method: http.MethodPost, path: "/api/tokens", body: `{"name":"n","zones":[1],"actions":["add_record"],"record_types":["TXT"]}`},
		{name: "create admin token", method: http.MethodPost, path: "/api/tokens", body: `{"name":"n","is_admin":true}`},
		{name: "create first token", method: http.MethodPost, path: "/api/tokens", body: `{"name":"n","is_admin":true}`, first: true},
		{name: "delete token", method: http.MethodDelete, path: "/api/tokens/1"},
		{name: "add permission", method: http.MethodPost, path: "/api/tokens/1/permissions", body: `{"zone_id":2,"allowed_actions":["add_record"],"record_types":["TXT"]}`},
		{name: "delete permission", method: http.MethodDelete, path: "/api/tokens/1/permissions/1"},
	} {
		for _, end := range []struct {
			name   string
			status int
			after  func(context.Context) (context.Context, context.CancelFunc)
		}{
			{"no time left", http.StatusServiceUnavailable, func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 500*time.Millisecond)
			}},
			{"client leaves", middleware.StatusClientClosedRequest, func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(500*time.Millisecond, cancel)
				return ctx, cancel
			}},
			{"in time", 0, func(ctx context.Context) (context.Context, context.CancelFunc) { return ctx, func() {} }},
		} {
			t.Run(tc.name+", "+end.name, func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "proxy.db")
				store, err := storage.New(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = store.Close() }()
				if _, err := store.CreateTokenWithPermissions(t.Context(), "scoped", false, "hash", nil,
					[]*storage.Permission{{ZoneID: 1, AllowedActions: []string{"add_record"}, RecordTypes: []string{"TXT"}}}); err != nil {
					t.Fatal(err)
				}
				if !tc.first {
					if _, err := store.CreateToken(t.Context(), "admin", true, "admin"); err != nil {
						t.Fatal(err)
					}
				}
				before := content(t, store)

				// Another process writes, so the change "other" cannot go on, and
				// everything else waits for it.
				process, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = process.Close() }()
				process.SetMaxOpenConns(1)
				other := make(chan error, 1)
				busy := &busyStore{store, func() {
					if _, err := process.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
						t.Error(err)
					}
					go func() {
						_, err := store.CreateToken(t.Context(), "other", false, "other")
						other <- err
					}()
					for { // until "other" has the connection
						ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
						err := store.Ping(ctx)
						cancel()
						if err != nil {
							return
						}
					}
				}}

				var logs bytes.Buffer
				h := NewHandler(busy, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
				h.SetBootstrapService(auth.NewBootstrapService(store, "master-key"))
				r := chi.NewRouter()
				r.Post("/api/tokens", h.HandleCreateUnifiedToken)
				r.Delete("/api/tokens/{id}", h.HandleDeleteUnifiedToken)
				r.Post("/api/tokens/{id}/permissions", h.HandleAddTokenPermission)
				r.Delete("/api/tokens/{id}/permissions/{pid}", h.HandleDeleteTokenPermission)

				ctx, cancel := end.after(auth.WithMasterKey(auth.WithAdmin(t.Context(), true), tc.first))
				defer cancel()
				w := httptest.NewRecorder()
				answered := make(chan struct{})
				go func() {
					defer close(answered)
					r.ServeHTTP(w, httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.body)))
				}()
				if end.status != 0 {
					select {
					case <-answered: // while the database is still busy
					case <-time.After(3 * time.Second):
						t.Error("no answer while the database is busy")
					}
				} else {
					time.Sleep(time.Second) // longer than the others wait
				}
				if _, err := process.ExecContext(t.Context(), "ROLLBACK"); err != nil {
					t.Fatal(err)
				}
				if err := <-other; err != nil {
					t.Errorf("the other change: %v", err)
				}
				<-answered

				changed := !slices.Equal(content(t, store), before)
				if end.status == 0 {
					if w.Code >= 300 || !changed {
						t.Errorf("status %d, changed %v, want a change", w.Code, changed)
					}
					return
				}
				if w.Code != end.status || changed {
					t.Errorf("status %d, changed %v, want %d and no change", w.Code, changed, end.status)
				}
				if end.status == http.StatusServiceUnavailable && (w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "Nothing was changed.")) {
					t.Errorf("Retry-After %q, body %s", w.Header().Get("Retry-After"), w.Body)
				}
				if done := strings.Contains(logs.String(), "token created") || strings.Contains(logs.String(), "deleted") || strings.Contains(logs.String(), "added"); done {
					t.Errorf("the log says that something was changed: %s", logs.String())
				}
			})
		}
	}
}
