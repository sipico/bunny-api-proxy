package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// brokenBody is a request body that starts, and then fails as one that does not
// arrive in time: Go's error has the addresses of both ends of the connection.
func brokenBody(start string) io.Reader {
	return io.MultiReader(strings.NewReader(start), errorReader{&net.OpError{
		Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded,
		Source: &net.TCPAddr{IP: net.IPv4(172, 18, 0, 3), Port: 8080},
		Addr:   &net.TCPAddr{IP: net.IPv4(172, 18, 0, 2), Port: 54321},
	}})
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// TestBodyReadError sends every request of the authorization matrix that has a
// body once more, with a body that breaks off. No caller may learn the internal
// addresses in the error, and nothing may be changed. The log has the error.
func TestBodyReadError(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	e := newLogEnv(t)
	records := func() string {
		_, zones := e.do(roleAdmin, http.MethodGet, "/dnszone", "")
		_, tokens := e.do(roleAdmin, http.MethodGet, "/admin/api/tokens", "")
		return string(zones) + string(tokens)
	}
	before := records()

	tested := 0
	for _, c := range matrixCases() {
		method, path, body := c.req(e.matrixEnv)
		if body == "" {
			continue
		}
		readsBody := strings.Contains(c.route, "/records") && !strings.HasSuffix(c.route, "/scan")
		for _, role := range allRoles {
			// Bodies above 4 KB are read later than the others. Small ones
			// come before the authentication: see TestSlowBody for a real connection.
			for _, size := range []int{1, 5000} {
				t.Run(fmt.Sprintf("%s/%s/%s/%d", c.route, c.name, role, size), func(t *testing.T) {
					tested++
					logged := len(e.logs())
					req := httptest.NewRequest(method, path, brokenBody("{"+strings.Repeat(" ", size-1)))
					if key := e.tokens[role]; key != "" {
						req.Header.Set("AccessKey", key)
					}
					w := httptest.NewRecorder()
					e.handler.ServeHTTP(w, req)

					answer := w.Body.String()
					if w.Code < 400 || w.Code >= 500 {
						t.Errorf("status %d, want an error of the client (body %s)", w.Code, answer)
					}
					for _, internal := range []string{"172.18", ":8080", ":54321", "timeout"} {
						if strings.Contains(answer, internal) || strings.Contains(fmt.Sprint(w.Header()), internal) {
							t.Errorf("the answer contains %q: %s %v", internal, answer, w.Header())
						}
					}
					if (role != roleScoped && role != roleNamed && role != roleAdmin) || !readsBody {
						return
					}
					if want := `{"error":"failed to read request body"}` + "\n"; w.Code != http.StatusBadRequest || answer != want {
						t.Errorf("status %d, body %s; want 400, %s", w.Code, answer, want)
					}
					var entry map[string]any
					for _, line := range parseLog(t, e.logs()[logged:]) {
						if line["msg"] == "the request body did not arrive in time" {
							entry = line
						}
					}
					if got := fmt.Sprint(entry["error"]); !strings.Contains(got, "172.18.0.3:8080->172.18.0.2:54321") {
						t.Errorf("the log does not have the error: %v", entry)
					}
					if entry["request_id"] == nil || size > 1 && entry["token_name"] == nil {
						t.Errorf("the log does not say which request and token: %v", entry)
					}
				})
			}
		}
	}
	if tested == 0 {
		t.Error("no request with a body in the matrix")
	}
	if after := records(); after != before {
		t.Errorf("something was changed:\n%s\n%s", before, after)
	}
}
