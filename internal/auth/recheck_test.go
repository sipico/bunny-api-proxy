package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/storage"
)

type closeBody struct {
	io.Reader
	closed bool
}

func (b *closeBody) Close() error { b.closed = true; return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestChangeGuard_WithoutToken: a change that no token asked for is refused.
// Reads need no token: the proxy checks its bunny.net key with them.
func TestChangeGuard_WithoutToken(t *testing.T) {
	sent := 0
	guard := &ChangeGuard{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, "NEW"} {
		body := &closeBody{Reader: strings.NewReader("{}")}
		req, err := http.NewRequestWithContext(t.Context(), method, "http://bunny.example/", body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guard.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrRecheck) || sent != 0 || !body.closed {
			t.Errorf("%s: error %v, sent %d, body closed %v; want ErrRecheck, 0 and true", method, err, sent, body.closed)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://bunny.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guard.RoundTrip(req)
	if err != nil || sent != 1 {
		t.Fatalf("GET: error %v, sent %d; want it sent", err, sent)
	}
	_ = resp.Body.Close()
}

// brokenPermissions finds the token, but cannot read its permissions.
type brokenPermissions struct{}

func (brokenPermissions) GetTokenByHash(context.Context, string) (*storage.Token, error) {
	return &storage.Token{ID: 1}, nil
}

func (brokenPermissions) GetPermissionsForToken(context.Context, int64) ([]*storage.Permission, error) {
	return nil, errors.New("database error")
}

// TestStillAllowed_PermissionsNotReadable: that is a failure of the proxy, not
// a token without permission.
func TestStillAllowed_PermissionsNotReadable(t *testing.T) {
	ctx := context.WithValue(t.Context(), recheckKey, &recheck{tokens: brokenPermissions{}, token: &storage.Token{ID: 1}})
	if err := stillAllowed(ctx); !errors.Is(err, ErrRecheck) {
		t.Errorf("%v, want ErrRecheck", err)
	}
}
