package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

// TestAnswers_ContentType sends every request of the authorization matrix as
// every role: each answer with a body says that it is JSON. Only the export is
// a zone file.
func TestAnswers_ContentType(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	for _, role := range allRoles {
		e := newMatrixEnv(t)
		for _, c := range matrixCases() {
			if strings.HasPrefix(c.route, "DELETE /admin") {
				continue // these delete the tokens of the test; they have no body
			}
			method, path, body := c.req(e)
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("AccessKey", e.tokens[role])
			w := httptest.NewRecorder()
			e.handler.ServeHTTP(w, req)
			if w.Body.Len() == 0 {
				continue
			}
			want := "application/json"
			if strings.HasSuffix(c.route, "/export") && w.Code == http.StatusOK {
				want = "text/plain; charset=utf-8"
			}
			if got := w.Header().Get("Content-Type"); got != want {
				t.Errorf("%s (%s) as %s: status %d, Content-Type %q, want %q", c.route, c.name, role, w.Code, got, want)
			}
		}
	}
}

// TestIDs_TooLarge: an ID that does not fit in 64 bits is refused on every
// route of the DNS API that has one, for every token, and bunny.net is not
// asked.
func TestIDs_TooLarge(t *testing.T) {
	synctest.Test(t, testIDsTooLarge)
}

func testIDsTooLarge(t *testing.T) {
	const tooLarge = "9223372036854775808" // the largest int64 and 1
	called := 0
	p := newTimeoutProxy(t, "error", func(http.ResponseWriter, *http.Request) { called++ })
	tokens := map[string]string{roleAdmin: p.admin, roleScoped: p.scoped}
	tested := 0
	for route := range routeActions {
		method, pattern, _ := strings.Cut(route, " ")
		var paths []string
		if strings.Contains(pattern, "{zoneID}") {
			paths = append(paths, strings.NewReplacer("{zoneID}", tooLarge, "{recordID}", "1").Replace(pattern))
		}
		if strings.Contains(pattern, "{recordID}") {
			paths = append(paths, strings.NewReplacer("{zoneID}", "1", "{recordID}", tooLarge).Replace(pattern))
		}
		for _, path := range paths {
			for role, token := range tokens {
				tested++
				status, answer, err := p.do(t, token, method, path, fmt.Sprintf(`{"Type":%d,"Name":"a","Value":"b"}`, txtType))
				if err != nil || status != http.StatusBadRequest || !strings.Contains(answer, "invalid") {
					t.Errorf("%s %s as %s: %d %s %v, want 400", method, path, role, status, answer, err)
				}
			}
		}
	}
	if tested == 0 || called != 0 {
		t.Errorf("%d requests tested, bunny.net was called %d times", tested, called)
	}
}
