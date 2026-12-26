package admin

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockstore"
)

// TestActorGone: if the storage refuses a change because the token of the
// request was deleted, the answer is the one for any unknown token.
func TestActorGone(t *testing.T) {
	h := NewHandler(&mockstore.MockStorage{
		GetTokenByHashFunc: func(context.Context, string) (*storage.Token, error) {
			return &storage.Token{ID: 1, IsAdmin: true}, nil
		},
		DeleteTokenFunc: func(context.Context, int64) error { return storage.ErrActorGone },
	}, new(slog.LevelVar), slog.New(slog.DiscardHandler))
	r := httptest.NewRequest(http.MethodDelete, "/api/tokens/2", nil)
	r.Header.Set("AccessKey", "deleted")
	w := httptest.NewRecorder()
	h.NewRouter().ServeHTTP(w, r)
	if want := `{"error":"` + ErrCodeInvalidCredentials + `","message":"Invalid token"}` + "\n"; w.Code != http.StatusUnauthorized || w.Body.String() != want {
		t.Errorf("%d %s, want 401 %s", w.Code, w.Body, want)
	}
}
