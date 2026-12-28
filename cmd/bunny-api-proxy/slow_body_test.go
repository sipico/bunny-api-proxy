package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSlowBody sends requests whose body does not arrive, over a real
// connection: only there does Go's server end the context of the request after
// the timeout. The client is told so and nothing is changed. The log does not say
// that the client has disconnected, unless it really has.
func TestSlowBody(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	e := newLogEnv(t)
	server := httptest.NewUnstartedServer(e.handler)
	server.Config.ReadTimeout = 300 * time.Millisecond // instead of 15 seconds
	server.Start()
	t.Cleanup(server.Close)

	records := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)
	token := fmt.Sprintf("/admin/api/tokens/%d", e.scopedTokenID)
	const (
		late = "the request body did not arrive in time"
		gone = "client disconnected before the answer"
		dns  = `{"error":"failed to read request body"}`
		api  = `{"error":"invalid_request","message":"failed to read request body"}`
	)
	for _, tc := range []struct {
		name, role, method, path string
		leaves                   bool
		want                     string
	}{
		{"add a record", roleScoped, http.MethodPut, records, false, dns},
		{"add a record, admin", roleAdmin, http.MethodPut, records, false, dns},
		{"add a record, wrong key", roleInvalid, http.MethodPut, records, false, dns},
		{"delete a record, needs no body", roleScoped, http.MethodDelete, fmt.Sprintf("%s/%d", records, e.txtRecord), false, dns},
		{"create a token", roleAdmin, http.MethodPost, "/admin/api/tokens", false, api},
		{"delete a token, needs no body", roleAdmin, http.MethodDelete, token, false, api},
		{"add a record, client leaves", roleScoped, http.MethodPut, records, true, ""},
		{"delete a token, client leaves", roleAdmin, http.MethodDelete, token, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(e.logs())
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_, _ = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: proxy\r\nAccessKey: %s\r\nContent-Length: 50\r\n\r\n{", tc.method, tc.path, e.tokens[tc.role])
			want, not, status := late, gone, float64(http.StatusBadRequest)
			if tc.leaves {
				want, not, status = gone, late, 499
				_ = conn.Close()
			} else {
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest || strings.TrimSpace(string(body)) != tc.want {
					t.Errorf("status %d, body %s; want 400, %s", resp.StatusCode, body, tc.want)
				}
			}
			// The last line can come just after the answer
			messages := map[any]map[string]any{}
			for range 500 {
				for _, line := range parseLog(t, e.logs()[before:]) {
					messages[line["msg"]] = line
				}
				if messages["Request completed"] != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if messages[want] == nil || messages[not] != nil {
				t.Errorf("want a line %q and none %q: %s", want, not, e.logs()[before:])
			}
			if got := messages["Request completed"]["status"]; got != status {
				t.Errorf("logged status %v, want %v", got, status)
			}
		})
	}
	if status, _ := e.do(roleAdmin, http.MethodGet, token, ""); status != http.StatusOK {
		t.Errorf("the token is gone: status %d", status)
	}
	if status, zone := e.do(roleAdmin, http.MethodGet, records, ""); status != http.StatusOK || !strings.Contains(string(zone), "allowed-txt") {
		t.Errorf("the record is gone: status %d, %s", status, zone)
	}
}
