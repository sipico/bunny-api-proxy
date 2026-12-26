package admin

import (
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

// TestHandleSetLogLevel_TokenCheckFails: if the proxy cannot check that the
// token still exists, the level stays as it is.
func TestHandleSetLogLevel_TokenCheckFails(t *testing.T) {
	level := new(slog.LevelVar)
	h := NewHandler(&mockstore.MockStorage{GetTokenByIDFunc: func(context.Context, int64) (*storage.Token, error) {
		return nil, errors.New("database error")
	}}, level, slog.New(slog.DiscardHandler))
	r := httptest.NewRequest(http.MethodPost, "/api/loglevel", strings.NewReader(`{"level":"debug"}`))
	w := httptest.NewRecorder()
	h.HandleSetLogLevel(w, r.WithContext(auth.WithToken(r.Context(), &storage.Token{ID: 1, IsAdmin: true})))
	if w.Code != http.StatusInternalServerError || level.Level() != slog.LevelInfo {
		t.Errorf("status %d, level %v; want 500 and INFO", w.Code, level.Level())
	}
}
