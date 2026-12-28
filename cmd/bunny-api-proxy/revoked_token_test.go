package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// A token can be deleted, expire or lose its permission while one of its
// requests is running (issue #563). The request must then change nothing.

// hookBody calls hook when the proxy starts to read the body of a request. At
// that moment the token has already been checked.
type hookBody struct {
	io.Reader
	hook func()
	once sync.Once
}

func (b *hookBody) Read(p []byte) (int, error) {
	b.once.Do(b.hook)
	return b.Reader.Read(p)
}

func (*hookBody) Close() error { return nil }

// lateBody returns a body that calls hook after the token of a DNS request is
// checked: the proxy reads the first 4 KB before that, see middleware.Turns.
func lateBody(body string, hook func()) io.Reader {
	return io.MultiReader(strings.NewReader(strings.Repeat(" ", 5000)), &hookBody{Reader: strings.NewReader(body), hook: hook})
}

// TestRevoked_AdminEveryRoute deletes the admin token while its request runs,
// for every route that is not a GET. At level debug the proxy reads the body of
// every request right after it has checked the token, also of a DELETE.
func TestRevoked_AdminEveryRoute(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	captureStdout(t) // the debug log
	refused := map[string]bool{}
	for _, c := range matrixCases() {
		if strings.HasPrefix(c.route, http.MethodGet+" ") {
			continue
		}
		t.Run(c.route+"/"+c.name, func(t *testing.T) {
			e := newMatrixEnv(t)
			second := e.createToken(t, e.tokens[roleAdmin], newAdminBody)
			e.setLogLevel(t, "debug")
			tokensBefore, bunnyBefore := storedTokens(t, e.store), e.mock.GetState()

			method, path, body := c.req(e)
			deleted := false
			req := httptest.NewRequest(method, path, nil)
			req.Body = io.NopCloser(lateBody(body, func() {
				deleted = true
				if err := e.store.DeleteToken(t.Context(), second.ID); err != nil {
					t.Error(err)
				}
			}))
			req.Header.Set("AccessKey", second.Token)
			w := httptest.NewRecorder()
			e.handler.ServeHTTP(w, req)

			if !deleted {
				t.Fatal("the token was not deleted during the request")
			}
			if w.Code < 400 || w.Code >= 500 {
				t.Errorf("status %d %s, want the request refused", w.Code, w.Body)
			}
			if w.Code == http.StatusUnauthorized {
				refused[c.route] = true
			}
			delete(tokensBefore, second.ID)
			if after := storedTokens(t, e.store); !reflect.DeepEqual(after, tokensBefore) {
				t.Errorf("tokens changed:\nbefore: %v\nafter:  %v", tokensBefore, after)
			}
			if after := e.mock.GetState(); !reflect.DeepEqual(after, bunnyBefore) {
				t.Errorf("bunny.net changed:\nbefore: %v\nafter:  %v", bunnyBefore, after)
			}
		})
	}

	// A request that is wrong gets 400 or 404, which says nothing about the
	// token: every route needs a case that gets as far as the change.
	mux, ok := newMatrixEnv(t).handler.(*chi.Mux)
	if !ok {
		t.Fatal("the main router is not a *chi.Mux")
	}
	if err := chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method != http.MethodGet && !refused[method+" "+route] {
			t.Errorf("%s %s: no case where the deleted token got 401", method, route)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// storedTokens returns the tokens in the database with their permissions.
func storedTokens(t *testing.T, store *storage.SQLiteStorage) map[int64]string {
	t.Helper()
	tokens, err := store.ListTokens(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	all := map[int64]string{}
	for _, token := range tokens {
		perms, err := store.GetPermissionsForToken(t.Context(), token.ID)
		if err != nil {
			t.Fatal(err)
		}
		all[token.ID] = token.Name
		for _, p := range perms {
			all[token.ID] += fmt.Sprintf(" %+v", *p)
		}
	}
	return all
}

// TestRevoked_SlowBody: the same at the normal log level, through the real
// server, with a client that sends the body slowly. The first request must not
// leave a new admin token behind.
func TestRevoked_SlowBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(0, http.StatusOK, `{"Id":1}`))
		stolen := p.createToken(t, p.admin, newAdminBody) // ID 3
		for path, body := range map[string]string{
			"/admin/api/tokens":   newAdminBody,
			"/admin/api/loglevel": `{"level":"debug"}`,
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxy.example"+path,
				&hookBody{Reader: strings.NewReader(body), hook: func() { time.Sleep(5 * time.Second) }})
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("AccessKey", stolen)
			done := make(chan int)
			go func() {
				resp, err := p.client.Do(req)
				if err != nil {
					t.Error(err)
					done <- 0
					return
				}
				_ = resp.Body.Close()
				done <- resp.StatusCode
			}()
			time.Sleep(time.Second)
			deleteOthers(t, p)
			if status := <-done; status != http.StatusUnauthorized {
				t.Errorf("%s: status %d, want 401", path, status)
			}
			if tokens := storedTokens(t, p.store); len(tokens) != 2 {
				t.Errorf("%s: tokens %v, want only the first admin and the scoped one", path, tokens)
			}
			stolen = p.createToken(t, p.admin, newAdminBody)
		}
		if p.logLevel.Level().String() != "ERROR" {
			t.Errorf("log level %v, want it unchanged", p.logLevel.Level())
		}
	})
}

// deleteOthers deletes every token except the two of newTimeoutProxy.
func deleteOthers(t *testing.T, p *timeoutProxy) {
	t.Helper()
	for id := range storedTokens(t, p.store) {
		if id > 2 {
			if err := p.store.DeleteToken(t.Context(), id); err != nil {
				t.Error(err)
			}
		}
	}
}

// TestRevoked_ScopedToken changes a scoped token while the proxy waits: for the
// body of the request, or for bunny.net's answer about the zone.
func TestRevoked_ScopedToken(t *testing.T) {
	logs := captureStdout(t)
	perm := func(zone int64) *storage.Permission {
		return &storage.Permission{ZoneID: zone, AllowedActions: []string{"add_record", "update_record", "delete_record"},
			RecordTypes: []string{"TXT"}, RecordNames: []string{"_acme-challenge"}}
	}
	type env struct {
		store        *storage.SQLiteStorage
		token        int64
		perm1, perm2 int64
	}
	for _, change := range []struct {
		name, reason string
		do           func(t *testing.T, e env) error
		want         int // 0: the request is carried out
	}{
		{"nothing", "", func(*testing.T, env) error { return nil }, 0},
		{"token deleted", "invalid", func(t *testing.T, e env) error { return e.store.DeleteToken(t.Context(), e.token) }, 401},
		{"token expired", "expired", func(*testing.T, env) error { time.Sleep(time.Minute / 6); return nil }, 401},
		{"permission deleted", "permission_denied", func(t *testing.T, e env) error {
			return e.store.RemovePermissionForToken(t.Context(), e.token, e.perm1)
		}, 403},
		{"permission replaced", "permission_denied", func(t *testing.T, e env) error {
			if err := e.store.RemovePermissionForToken(t.Context(), e.token, e.perm1); err != nil {
				return err
			}
			_, err := e.store.AddPermissionForToken(t.Context(), e.token, perm(1))
			return err
		}, 403},
		{"permission for another zone deleted", "", func(t *testing.T, e env) error {
			return e.store.RemovePermissionForToken(t.Context(), e.token, e.perm2)
		}, 0},
	} {
		for _, rq := range []struct {
			method, path, body string
			done               int
		}{
			{http.MethodPut, "/dnszone/1/records", recordBody, 201},
			{http.MethodPost, "/dnszone/1/records", recordBody, 201},
			{http.MethodPost, "/dnszone/1/records/10", `{"Value":"x"}`, 200},
			{http.MethodDelete, "/dnszone/1/records/10", "", 204},
		} {
			for _, during := range []string{"body", "lookup"} {
				if during == "body" && rq.body == "" {
					continue
				}
				t.Run(change.name+"/"+rq.method+" "+rq.path+"/"+during, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var hook func()
						var changes []string
						p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
							switch r.Method {
							case http.MethodGet:
								if during == "lookup" {
									hook()
								}
								_, _ = io.WriteString(w, `{"Id":1,"Domain":"a.example","Records":[{"Id":10,"Type":3,"Name":"_acme-challenge","Value":"v"}]}`)
								return
							case http.MethodDelete:
								w.WriteHeader(http.StatusNoContent)
							default:
								if r.Method == http.MethodPut {
									w.WriteHeader(http.StatusCreated)
								}
								_, _ = io.WriteString(w, `{"Id":10,"Type":3,"Name":"_acme-challenge","Value":"v"}`)
							}
							changes = append(changes, r.Method)
						})
						expires := time.Now().Add(5 * time.Second)
						if change.reason != "expired" {
							expires = expires.Add(time.Hour)
						}
						token, err := p.store.CreateTokenWithPermissions(t.Context(), "running", false, auth.HashToken("running"), &expires,
							[]*storage.Permission{perm(1), perm(2)})
						if err != nil {
							t.Fatal(err)
						}
						perms, err := p.store.GetPermissionsForToken(t.Context(), token.ID)
						if err != nil {
							t.Fatal(err)
						}
						hook = func() {
							if err := change.do(t, env{p.store, token.ID, perms[0].ID, perms[1].ID}); err != nil {
								t.Error(err)
							}
						}

						var body io.Reader
						if rq.body != "" {
							body = strings.NewReader(rq.body)
							if during == "body" {
								body = lateBody(rq.body, hook)
							}
						}
						req := httptest.NewRequest(rq.method, rq.path, body)
						req.Header.Set("AccessKey", "running")
						before := len(logs())
						w := httptest.NewRecorder()
						p.mainRouter.ServeHTTP(w, req)

						want, wantChanges := change.want, []string(nil)
						if want == 0 {
							want, wantChanges = rq.done, []string{rq.method}
							if rq.method == http.MethodPost && rq.done == 201 { // the proxy's alias for PUT
								wantChanges = []string{http.MethodPut}
							}
						}
						if w.Code != want || !slices.Equal(changes, wantChanges) {
							t.Errorf("status %d %s, changes at bunny.net %v; want %d and %v", w.Code, w.Body, changes, want, wantChanges)
						}
						log := logs()[before:]
						if change.reason != "" && !strings.Contains(log, `"reason":"`+change.reason+`"`) {
							t.Errorf("the log has no reason %q:\n%s", change.reason, log)
						}
						for _, attr := range map[string][]string{"expired": {"expired_at"}, "permission_denied": {"action", "zone_id"}}[change.reason] {
							if !strings.Contains(log, `"`+attr+`":`) {
								t.Errorf("the log has no %s:\n%s", attr, log)
							}
						}
						if strings.Contains(log, "change not confirmed") {
							t.Errorf("the log says that the change may have been made:\n%s", log)
						}
					})
				})
			}
		}
	}
}

// TestRevoked_CannotCheck: if the token cannot be checked again, nothing is
// sent to bunny.net.
func TestRevoked_CannotCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		hook   func(p *timeoutProxy)
		status int
		answer string
	}{
		"database fails": {func(p *timeoutProxy) { _ = p.store.Close() }, http.StatusInternalServerError, "internal error. Nothing was changed."},
		"no time left": {func(*timeoutProxy) { time.Sleep(requestDeadline + time.Second) }, http.StatusGatewayTimeout,
			"the request took too long. Nothing was changed."},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				p := newTimeoutProxy(t, "error", func(http.ResponseWriter, *http.Request) { calls++ })
				req := httptest.NewRequest(http.MethodPost, "/dnszone", lateBody(`{"Domain":"a.example"}`, func() { tc.hook(p) }))
				req.Header.Set("AccessKey", p.admin)
				w := httptest.NewRecorder()
				p.mainRouter.ServeHTTP(w, req)
				if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.answer) || calls != 0 {
					t.Errorf("status %d %s, %d requests at bunny.net; want %d %s and none", w.Code, w.Body, calls, tc.status, tc.answer)
				}
			})
		})
	}
}

// TestRevoked_DeletesItself: an admin token can delete itself if there is
// another one.
func TestRevoked_DeletesItself(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	second := e.createToken(t, e.tokens[roleAdmin], newAdminBody)
	e.tokens["second"] = second.Token
	if status := e.deleteToken("second", second.ID); status != http.StatusNoContent {
		t.Errorf("status %d, want 204", status)
	}
}

// TestRevoked_RepeatedDelete: bunny.net answers a delete with 503, and the token
// is deleted before the proxy tries again. It must not repeat the delete. The
// first attempt may have worked, so the log says that the result is not known.
func TestRevoked_RepeatedDelete(t *testing.T) {
	logs := captureStdout(t)
	synctest.Test(t, func(t *testing.T) {
		deletes := 0
		var p *timeoutProxy
		p = newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `{"Id":1,"Records":[{"Id":10,"Type":3,"Name":"n","Value":"v"}]}`)
				return
			}
			deletes++
			if err := p.store.DeleteToken(t.Context(), 2); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		status, body, err := p.do(t, p.scoped, http.MethodDelete, "/dnszone/1/records/10", "")
		if err != nil || status != http.StatusUnauthorized || deletes != 1 {
			t.Errorf("status %d %s (%v), %d deletes at bunny.net; want 401 and 1", status, body, err, deletes)
		}
		if !strings.Contains(logs(), "change not confirmed") {
			t.Error("the log does not say that the delete may have been made")
		}
		if strings.Contains(logs(), "HTTP request failed after retries") {
			t.Error("the log blames bunny.net for a token that was deleted")
		}
	})
}

// TestRevoked_AdminAPILog: a refusal in the admin API is logged like any other.
func TestRevoked_AdminAPILog(t *testing.T) {
	logs := captureStdout(t)
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "info", answerAfter(0, http.StatusOK, `{"Id":1}`))
		stolen := p.createToken(t, p.admin, newAdminBody)
		req := httptest.NewRequest(http.MethodPost, "/admin/api/tokens",
			&hookBody{Reader: strings.NewReader(newAdminBody), hook: func() { deleteOthers(t, p) }})
		req.Header.Set("AccessKey", stolen)
		p.mainRouter.ServeHTTP(httptest.NewRecorder(), req)
		for line := range strings.Lines(logs()) {
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) == nil && entry["reason"] == "invalid" && entry["token_id"] == 3.0 {
				return
			}
		}
		t.Errorf("no line with reason invalid and token_id 3:\n%s", logs())
	})
}

// TestRevoked_RepeatedDeleteCannotCheck: the same, but the database fails before
// the proxy tries again. The answer must not say that nothing was changed.
func TestRevoked_RepeatedDeleteCannotCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deletes := 0
		var p *timeoutProxy
		p = newTimeoutProxy(t, "error", func(w http.ResponseWriter, _ *http.Request) {
			deletes++
			_ = p.store.Close()
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		status, body, err := p.do(t, p.admin, http.MethodDelete, "/dnszone/1", "")
		if err != nil || status != http.StatusInternalServerError || !strings.Contains(body, "it may have been applied") || deletes != 1 {
			t.Errorf("status %d %s (%v), %d deletes at bunny.net; want 500, not known if it was applied, and 1", status, body, err, deletes)
		}
	})
}
