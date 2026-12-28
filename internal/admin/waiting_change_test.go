package admin

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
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

// slowRequest is a request that has not ended, but is slow to say so. The storage
// asks it when its change is ready to be stored. So the change keeps the
// database until free is closed; it closes busy when it has it.
type slowRequest struct {
	context.Context
	busy, free chan struct{}
	once       *sync.Once
}

func (r slowRequest) Err() error {
	r.once.Do(func() { close(r.busy) })
	<-r.free
	return nil
}

// keepBusy starts a change that keeps the database of store busy, and returns
// when it does. The change is finished when free is called.
func keepBusy(t *testing.T, store *storage.SQLiteStorage) (free func()) {
	request := slowRequest{context.Background(), make(chan struct{}), make(chan struct{}), new(sync.Once)}
	result := make(chan error, 1)
	go func() {
		_, err := store.CreateToken(storage.ForRequest(context.Background(), request), "other", false, "other")
		result <- err
	}()
	<-request.busy
	return sync.OnceFunc(func() {
		close(request.free)
		if err := <-result; err != nil {
			t.Errorf("the other change: %v", err)
		}
	})
}

// endingRequest is the context of a request that ends with err when done is
// closed.
type endingRequest struct {
	context.Context
	done chan struct{}
	err  error
}

func (r endingRequest) Done() <-chan struct{} { return r.done }
func (r endingRequest) Err() error {
	select {
	case <-r.done:
		return r.err
	default:
		return nil
	}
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
			err    error // of the request, nil if it does not end
		}{
			{"no time left", http.StatusServiceUnavailable, context.DeadlineExceeded},
			{"client leaves", middleware.StatusClientClosedRequest, context.Canceled},
			{"in time", 0, nil},
		} {
			t.Run(tc.name+", "+end.name, func(t *testing.T) {
				t.Parallel()
				store, err := storage.New(filepath.Join(t.TempDir(), "proxy.db"))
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

				request := endingRequest{auth.WithMasterKey(auth.WithAdmin(t.Context(), true), tc.first), make(chan struct{}), end.err}
				waiting := make(chan func(), 1)
				busy := &busyStore{store, func() {
					waiting <- keepBusy(t, store)
					if end.err != nil {
						time.AfterFunc(50*time.Millisecond, func() { close(request.done) })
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

				w := httptest.NewRecorder()
				answered := make(chan struct{})
				go func() {
					defer close(answered)
					r.ServeHTTP(w, httptest.NewRequestWithContext(request, tc.method, tc.path, strings.NewReader(tc.body)))
				}()
				var free func()
				select {
				case free = <-waiting:
				case <-answered:
					t.Fatalf("status %d before the change", w.Code)
				}
				select {
				case <-answered: // while the database is still busy
				case <-time.After(map[bool]time.Duration{true: 100 * time.Millisecond, false: 10 * time.Second}[end.err == nil]):
					if end.err != nil {
						t.Error("no answer while the database is busy")
					}
				}
				free()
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

// lookupStore calls lookup when a token is looked up by its hash or ID.
type lookupStore struct {
	*storage.SQLiteStorage
	lookup func(ctx context.Context, by string)
}

func (s *lookupStore) GetTokenByHash(ctx context.Context, hash string) (*storage.Token, error) {
	s.lookup(ctx, "hash")
	return s.SQLiteStorage.GetTokenByHash(ctx, hash)
}

func (s *lookupStore) GetTokenByID(ctx context.Context, id int64) (*storage.Token, error) {
	s.lookup(ctx, "ID")
	return s.SQLiteStorage.GetTokenByID(ctx, id)
}

// TestChanges_ClientLeavesDuringLookup: a client disconnects while the proxy
// looks up its key, or the token to change. The proxy must notice that and not
// make the change. Before, it did not notice it as long as it had not read the
// body.
func TestChanges_ClientLeavesDuringLookup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, by, method, path, body string }{
		{"create token, key", "hash", http.MethodPost, "/api/tokens", `{"name":"n","is_admin":true}`},
		{"add permission, key", "hash", http.MethodPost, "/api/tokens/2/permissions", `{"zone_id":2,"allowed_actions":["add_record"],"record_types":["TXT"]}`},
		{"add permission, token", "ID", http.MethodPost, "/api/tokens/2/permissions", `{"zone_id":2,"allowed_actions":["add_record"],"record_types":["TXT"]}`},
		{"delete token, key", "hash", http.MethodDelete, "/api/tokens/2", ""},
		{"delete token with an empty body, key", "hash", http.MethodDelete, "/api/tokens/2", "chunked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, err := storage.New(filepath.Join(t.TempDir(), "proxy.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			for i, name := range []string{"admin", "scoped"} {
				if _, err := store.CreateToken(t.Context(), name, i == 0, auth.HashToken(name)); err != nil {
					t.Fatal(err)
				}
			}
			before := content(t, store)

			lookups := make(chan struct{})
			left := make(chan struct{})
			lookup := &lookupStore{store, func(ctx context.Context, by string) {
				if by != tc.by {
					return
				}
				close(lookups)
				<-left
				if tc.by == "ID" || tc.body == "" { // the body has been read
					select {
					case <-ctx.Done():
					case <-time.After(5 * time.Second):
						t.Error("the proxy did not notice that the client left")
					}
				}
			}}
			h := NewHandler(lookup, nil, slog.New(slog.DiscardHandler))
			if tc.by == "hash" { // the client leaves before the pause, which then ends when the server notices it
				h.noticePause = 5 * time.Second // also on a slow machine
			}
			h.SetBootstrapService(auth.NewBootstrapService(store, "master-key"))
			server := httptest.NewServer(http.StripPrefix("/admin", h.NewRouter()))

			client, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(tc.body), tc.body)
			if tc.body == "chunked" {
				body = "Transfer-Encoding: chunked\r\n\r\n0\r\n\r\n"
			}
			if _, err := fmt.Fprintf(client, "%s /admin%s HTTP/1.1\r\nHost: proxy\r\nAccessKey: admin\r\n%s", tc.method, tc.path, body); err != nil {
				t.Fatal(err)
			}
			<-lookups
			_ = client.Close()
			close(left)
			server.Close() // waits for the request

			if after := content(t, store); !slices.Equal(after, before) {
				t.Errorf("changed for a client that had left: %v, before %v", after, before)
			}
		})
	}
}

// TestReadBodyFirst verifies that the handler still gets the whole body, also a
// large one, and the error of one that is too large.
func TestReadBodyFirst(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	for _, size := range []int{0, 10, limit, limit + 1} {
		body := strings.Repeat("x", size)
		var got []byte
		var err error
		handler := middleware.MaxBodySize(limit)(new(Handler).readBodyFirst(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got, err = io.ReadAll(r.Body)
		})))
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		if _, tooLarge := middleware.BodyTooLarge(err); tooLarge != (size > limit) || (!tooLarge && (err != nil || string(got) != body)) {
			t.Errorf("size %d: got %d bytes, error %v", size, len(got), err)
		}
	}
}

// TestReadBodyFirst_Late: a request whose body does not arrive in time is
// answered at once.
func TestReadBodyFirst_Late(t *testing.T) {
	t.Parallel()
	h := &Handler{logger: slog.New(slog.DiscardHandler)}
	handler := h.readBodyFirst(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the handler")
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/", iotest.ErrReader(os.ErrDeadlineExceeded)))
	if want := `{"error":"invalid_request","message":"failed to read request body"}`; w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != want {
		t.Errorf("status %d, body %s; want 400, %s", w.Code, w.Body, want)
	}
}
