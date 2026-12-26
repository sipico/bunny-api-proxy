package admin

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// newFileStore is a database file with one admin token.
func newFileStore(t *testing.T) *storage.SQLiteStorage {
	t.Helper()
	store, err := storage.New(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.CreateToken(t.Context(), "admin", true, auth.HashToken("admin")); err != nil {
		t.Fatal(err)
	}
	return store
}

// cancelAt is a context that is cancelled when its state is asked for the nth
// time. database/sql asks several times for every statement.
type cancelAt struct {
	context.Context
	cancel context.CancelFunc
	left   atomic.Int64
}

func newCancelAt(parent context.Context, n int64) *cancelAt {
	c := &cancelAt{}
	c.Context, c.cancel = context.WithCancel(parent)
	c.left.Store(n)
	return c
}

func (c *cancelAt) count() {
	if c.left.Add(-1) == 0 {
		c.cancel()
	}
}

func (c *cancelAt) Done() <-chan struct{} { c.count(); return c.Context.Done() }
func (c *cancelAt) Err() error            { c.count(); return c.Context.Err() }

// TestCreateToken_ClientDisconnects breaks off the creation of a token at
// every step. It is stored with all its permissions or not at all.
func TestCreateToken_ClientDisconnects(t *testing.T) {
	t.Parallel()
	const zones = 5
	store := newFileStore(t)
	h := NewHandler(store, nil, slog.New(slog.DiscardHandler))
	h.SetBootstrapService(auth.NewBootstrapService(store, "master"))

	broken := 0
	for step := int64(1); ; step++ {
		if step > 5000 {
			t.Fatal("the request never succeeds")
		}
		ctx := newCancelAt(auth.WithAdmin(t.Context(), true), step)
		w := httptest.NewRecorder()
		h.HandleCreateUnifiedToken(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/tokens", strings.NewReader(
			fmt.Sprintf(`{"name":"new","zones":[1,2,3,4,%d],"actions":["add_record"],"record_types":["TXT"]}`, zones))))
		disconnected := ctx.Context.Err() != nil
		ctx.cancel()

		tokens, err := store.ListTokens(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if want := w.Code == http.StatusCreated; (len(tokens) == 2) != want || len(tokens) > 2 {
			t.Errorf("step %d: answer %d with %d new tokens", step, w.Code, len(tokens)-1)
		}
		for _, token := range tokens {
			if token.IsAdmin {
				continue
			}
			perms, err := store.GetPermissionsForToken(t.Context(), token.ID)
			if err != nil || len(perms) != zones {
				t.Errorf("step %d: %d permissions (%v), want %d or no token", step, len(perms), err, zones)
			}
			if err := store.DeleteToken(t.Context(), token.ID); err != nil {
				t.Fatal(err)
			}
		}
		if !disconnected {
			if w.Code != http.StatusCreated {
				t.Errorf("without a disconnect: %d %s", w.Code, w.Body)
			}
			break
		}
		if w.Code != http.StatusCreated {
			broken++
		}
	}
	// At least once for the token and for each permission.
	if broken <= zones {
		t.Errorf("only %d requests were broken off: this test does not test enough", broken)
	}
}

// TestCreateToken_MasterKeyAfterBootstrap: another request made the first
// admin token after this one was let through with the bunny.net key.
func TestCreateToken_MasterKeyAfterBootstrap(t *testing.T) {
	t.Parallel()
	store := newFileStore(t)
	h := NewHandler(store, nil, slog.New(slog.DiscardHandler))
	h.SetBootstrapService(auth.NewBootstrapService(store, "master"))
	ctx := auth.WithAdmin(auth.WithMasterKey(t.Context(), true), true)
	for _, body := range []string{
		`{"name":"new","is_admin":true}`,
		`{"name":"new","zones":[1],"actions":["add_record"],"record_types":["TXT"]}`,
	} {
		w := httptest.NewRecorder()
		h.HandleCreateUnifiedToken(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/tokens", strings.NewReader(body)))
		if w.Code != http.StatusUnauthorized || w.Body.String() != `{"error":"invalid_credentials","message":"Invalid token"}`+"\n" {
			t.Errorf("%s: %d %s, want the 401 for any invalid key", body, w.Code, w.Body)
		}
	}
	if tokens, err := store.ListTokens(t.Context()); err != nil || len(tokens) != 1 {
		t.Errorf("%d tokens (%v), want the one from before", len(tokens), err)
	}
}

// TestCreateToken_FirstAdminLost: the same, but the other request is only
// noticed by the insert.
func TestCreateToken_FirstAdminLost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want int
	}{{storage.ErrAdminExists, http.StatusUnauthorized}, {errDatabase, http.StatusInternalServerError}} {
		mock := newMockUnifiedStorage()
		mock.CreateFirstAdminTokenFunc = func(context.Context, string, string) (*storage.Token, error) { return nil, tc.err }
		h := NewHandler(mock, nil, slog.New(slog.DiscardHandler))
		h.SetBootstrapService(auth.NewBootstrapService(mock, "master")) // no admin token yet
		w := httptest.NewRecorder()
		h.HandleCreateUnifiedToken(w, httptest.NewRequestWithContext(auth.WithMasterKey(t.Context(), true),
			http.MethodPost, "/api/tokens", strings.NewReader(`{"name":"new","is_admin":true}`)))
		if w.Code != tc.want {
			t.Errorf("%v: %d %s, want %d", tc.err, w.Code, w.Body, tc.want)
		}
	}
}
