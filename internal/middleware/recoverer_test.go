package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The behaviour in the full middleware chain is tested by
// TestPanic_ProductionChain in cmd/bunny-api-proxy.

// TestRecoverer_PanicValues: text and errors are logged, of other values only
// the type, because their content could be secret.
func TestRecoverer_PanicValues(t *testing.T) {
	t.Parallel()
	type request struct{ Key string }
	var nilError *json.SyntaxError // its Error method panics
	for _, tc := range []struct {
		value any
		want  string
	}{
		{"text", `"panic":"text"`},
		{errors.New("an error"), `"panic":"an error"`},
		{nilError, `"panic":"`},
		{request{Key: "secret-key"}, `"panic":"value of type middleware.request"`},
	} {
		var logs bytes.Buffer
		handler := Recoverer(slog.New(slog.NewJSONHandler(&logs, nil)))(http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "1000")
				panic(tc.value)
			}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
		if !strings.Contains(logs.String(), tc.want) || strings.Contains(logs.String(), "secret-key") {
			t.Errorf("log = %s, want %s", logs.String(), tc.want)
		}
		if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Length") != "" {
			t.Errorf("answer = %d %v, want 500 without the handler's Content-Length", w.Code, w.Header())
		}
	}
}
