package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// bodyLimit is the largest request body, as docs/API.md says.
const bodyLimit = 1 << 20

// TestBodyLimit sends the requests of the authorization matrix that have a
// body once more, made longer with spaces. A body of exactly the limit changes
// nothing. One byte more gives 413 and changes nothing at bunny.net or in the
// database, but only for callers who may use the route: the others get the
// same 401 or 403 as before.
func TestBodyLimit(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	padded := func(c matrixCase, size int) matrixCase {
		request := c.req
		c.req = func(e *matrixEnv) (string, string, string) {
			method, path, body := request(e)
			return method, path, body + strings.Repeat(" ", size-len(body))
		}
		return c
	}
	data := func(e *matrixEnv) string {
		_, zones := e.do(roleAdmin, http.MethodGet, "/dnszone", "")
		_, tokens := e.do(roleAdmin, http.MethodGet, "/admin/api/tokens", "")
		_, token := e.do(roleAdmin, http.MethodGet, fmt.Sprintf("/admin/api/tokens/%d", e.scopedTokenID), "")
		return string(zones) + string(tokens) + string(token)
	}

	tested := 0
	// One proxy for all requests that are too large, because they change nothing.
	e := newMatrixEnv(t)
	before := data(e)
	for _, c := range matrixCases() {
		if _, _, body := c.req(e); body == "" {
			continue
		}
		tested++
		tooLarge := padded(c, bodyLimit+1)
		roles := []string{roleNoKey, roleScoped, roleAdmin}
		for _, role := range roles {
			t.Run(fmt.Sprintf("%s/%s/%s/too large", c.route, c.name, role), func(t *testing.T) {
				// The proxy needs the body to know which record type a scoped
				// token asks for.
				readsBody := role == roleAdmin || role == roleScoped && strings.Contains(c.route, "/records") &&
					!strings.HasSuffix(c.route, "/scan")
				if !readsBody {
					checkCase(t, e, tooLarge, role)
				} else {
					method, path, body := tooLarge.req(e)
					status, answer := e.do(role, method, path, body)
					checkTooLarge(t, status, answer, strings.HasPrefix(path, "/admin/"))
				}
			})
		}
		if after := data(e); after != before {
			t.Fatalf("%s/%s: a request that is too large changed something:\n%s\n%s", c.route, c.name, before, after)
		}

		fresh := newMatrixEnv(t)
		for _, role := range roles {
			t.Run(fmt.Sprintf("%s/%s/%s/at the limit", c.route, c.name, role), func(t *testing.T) {
				checkCase(t, fresh, padded(c, bodyLimit), role)
			})
		}
	}
	if tested < 15 {
		t.Errorf("only %d cases have a body", tested)
	}
}

// checkTooLarge checks a 413 and its body, in the error format of the API.
func checkTooLarge(t *testing.T, status int, answer []byte, adminAPI bool) {
	t.Helper()
	const text = "the request body is larger than 1048576 bytes"
	want := map[string]string{"error": text}
	if adminAPI {
		want = map[string]string{"error": "request_too_large", "message": text}
	}
	var got map[string]string
	if err := json.Unmarshal(answer, &got); err != nil || status != http.StatusRequestEntityTooLarge ||
		fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%d %s, want 413 %v", status, answer, want)
	}
}
