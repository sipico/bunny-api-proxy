package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// changingStore has one token, which a test can change during a request.
type changingStore struct {
	token *storage.Token
	perms []*storage.Permission
	err   error
}

func (s *changingStore) GetTokenByHash(context.Context, string) (*storage.Token, error) {
	if s.err == nil && s.token == nil {
		return nil, storage.ErrNotFound
	}
	return s.token, s.err
}

func (s *changingStore) GetPermissionsForToken(context.Context, int64) ([]*storage.Permission, error) {
	return s.perms, nil
}

func (s *changingStore) HasAnyAdminToken(context.Context) (bool, error) { return true, nil }

// TestChangeGuard_TokenChanges: the whole chain of the DNS API, with a token
// that changes between the check at the start and the change at bunny.net.
func TestChangeGuard_TokenChanges(t *testing.T) {
	perm := func(id, zone int64) *storage.Permission {
		return &storage.Permission{ID: id, ZoneID: zone, AllowedActions: []string{"delete_record"}, RecordTypes: []string{"TXT"}}
	}
	past := time.Now().Add(-time.Minute)
	broken := errors.New("database error")
	for _, tc := range []struct {
		name   string
		admin  bool
		change func(s *changingStore)
		reason Reason // empty: not refused
		status int
		err    error
	}{
		{name: "nothing changes", change: func(*changingStore) {}},
		{name: "nothing changes, admin", admin: true, change: func(*changingStore) {}},
		{name: "other zone removed", change: func(s *changingStore) { s.perms = s.perms[:1] }},
		{name: "deleted", change: func(s *changingStore) { s.token = nil }, reason: ReasonInvalid, status: http.StatusUnauthorized},
		{name: "deleted, admin", admin: true, change: func(s *changingStore) { s.token = nil }, reason: ReasonInvalid, status: http.StatusUnauthorized},
		{name: "expired", change: func(s *changingStore) { s.token = &storage.Token{ID: 1, ExpiresAt: &past} }, reason: ReasonExpired, status: http.StatusUnauthorized},
		{name: "permission removed", change: func(s *changingStore) { s.perms = s.perms[1:] }, reason: ReasonDenied, status: http.StatusForbidden},
		{name: "permission replaced", change: func(s *changingStore) { s.perms = []*storage.Permission{perm(3, 1)} }, reason: ReasonDenied, status: http.StatusForbidden},
		{name: "database fails", change: func(s *changingStore) { s.err = broken }, err: broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &changingStore{token: &storage.Token{ID: 1, IsAdmin: tc.admin}, perms: []*storage.Permission{perm(1, 1), perm(2, 2)}}
			m := NewAuthenticator(store, NewBootstrapService(store, "bunny-key"))
			sent, reached := false, false
			guard := &ChangeGuard{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sent = true
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			})}
			var err error
			h := m.Authenticate(m.CheckPermissions(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				reached = true
				tc.change(store)
				var resp *http.Response
				if resp, err = guard.RoundTrip(r); resp != nil {
					_ = resp.Body.Close()
				}
			})))
			r := httptest.NewRequest(http.MethodDelete, "/dnszone/1/records/10", nil)
			r.Header.Set("AccessKey", "token")
			h.ServeHTTP(httptest.NewRecorder(), r)
			if !reached {
				t.Fatal("the request was refused at the start")
			}

			if wantSent := tc.reason == "" && tc.err == nil; sent != wantSent {
				t.Errorf("sent %v, want %v (error %v)", sent, wantSent, err)
			}
			if tc.err != nil && (!errors.Is(err, ErrRecheck) || !errors.Is(err, tc.err)) {
				t.Errorf("error %v, want ErrRecheck with its cause", err)
			}
			if tc.reason != "" {
				refused, ok := errors.AsType[*RefusedError](err)
				if !ok || refused.Reason != tc.reason || refused.Status != tc.status || !refused.NotSent() || !strings.Contains(err.Error(), refused.Message) {
					t.Errorf("error %#v, want reason %s and status %d", err, tc.reason, tc.status)
				}
			}
		})
	}
}
