package main

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestAdminKeyErrors: the admin API answers a request without a usable key in
// JSON, like all its other errors. The locked bunny.net key gets exactly the
// answer of an unknown key, also in the headers, and also if the database fails.
func TestAdminKeyErrors(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	const invalid = `{"error":"invalid_credentials","message":"Invalid token"}` + "\n"
	const failed = `{"error":"internal_error","message":"Internal error"}` + "\n"
	answers := map[string]struct {
		status int
		body   string
	}{
		roleNoKey:   {http.StatusUnauthorized, `{"error":"invalid_credentials","message":"missing API key"}` + "\n"},
		roleInvalid: {http.StatusUnauthorized, invalid},
		roleMaster:  {http.StatusUnauthorized, invalid},
		roleExpired: {http.StatusUnauthorized, `{"error":"invalid_credentials","message":"Token expired"}` + "\n"},
	}
	check := func(t *testing.T) {
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/admin/api/whoami"},
			{http.MethodGet, "/admin/api/tokens"},
			{http.MethodPost, "/admin/api/tokens"},
			{http.MethodDelete, "/admin/api/tokens/1"},
			{http.MethodPost, "/admin/api/loglevel"},
		} {
			headers := map[string]http.Header{}
			for role, want := range answers {
				req := httptest.NewRequest(route.method, route.path, strings.NewReader(newAdminBody))
				if key := e.tokens[role]; key != "" {
					req.Header.Set("AccessKey", key)
				}
				w := httptest.NewRecorder()
				e.handler.ServeHTTP(w, req)
				if w.Code != want.status || w.Body.String() != want.body {
					t.Errorf("%s %s with %s: %d %q, want %d %q", route.method, route.path, role, w.Code, w.Body, want.status, want.body)
				}
				if ct := w.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("%s %s with %s: Content-Type %q, want application/json", route.method, route.path, role, ct)
				}
				headers[role] = w.Header()
				headers[role].Del("X-Request-ID") // different for every request
			}
			if !maps.EqualFunc(headers[roleMaster], headers[roleInvalid], func(a, b []string) bool {
				return strings.Join(a, "\n") == strings.Join(b, "\n")
			}) {
				t.Errorf("%s %s: headers %v for the locked bunny.net key, %v for an unknown key", route.method, route.path, headers[roleMaster], headers[roleInvalid])
			}
		}
	}
	t.Run("key", check)

	_ = e.store.Close()
	for _, role := range []string{roleInvalid, roleMaster, roleExpired} {
		want := answers[role]
		want.status, want.body = http.StatusInternalServerError, failed
		answers[role] = want
	}
	t.Run("database fails", check)
}
