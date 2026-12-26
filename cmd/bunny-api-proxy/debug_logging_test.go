package main

// Debug logging through the real stack: what is read from a client and what
// ends up in the log, before and after authentication.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func (e *matrixEnv) setLogLevel(t *testing.T, level string) {
	t.Helper()
	if status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/loglevel", fmt.Sprintf(`{"level":%q}`, level)); status != http.StatusOK {
		t.Fatalf("log level: %d %s", status, body)
	}
}

// countingBody is a request body that counts how much of it is read.
type countingBody struct {
	r    io.Reader
	read int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func (*countingBody) Close() error { return nil }

// TestDebugLogging_NothingReadBeforeAuthentication sends a large body to
// every route without a valid key: nothing of it is read or logged.
func TestDebugLogging_NothingReadBeforeAuthentication(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	logs := captureStdout(t)
	e := newMatrixEnv(t)
	e.setLogLevel(t, "debug")

	const marker = "body-of-a-stranger"
	content := bytes.Repeat([]byte(marker+" "), 4*bodyLimit/len(marker))
	for _, c := range matrixCases() {
		for _, role := range []string{roleNoKey, roleInvalid, roleExpired} {
			method, path, _ := c.req(e)
			body := &countingBody{r: bytes.NewReader(content)}
			req := httptest.NewRequest(method, path, body)
			req.ContentLength = int64(len(content))
			req.Header.Set("AccessKey", e.tokens[role])
			req.Header.Set("X-Stranger", "header-of-a-stranger")
			w := httptest.NewRecorder()
			e.handler.ServeHTTP(w, req)
			if w.Code != c.expected(role) {
				t.Errorf("%s as %s: status %d, want %d", c.route, role, w.Code, c.expected(role))
			}
			if body.read != 0 {
				t.Errorf("%s as %s: read %d bytes of the body, want 0", c.route, role, body.read)
			}
		}
	}

	out := logs()
	for _, s := range []string{marker, "header-of-a-stranger"} {
		if n := strings.Count(out, s); n != 0 {
			t.Errorf("%q is in the log %d times", s, n)
		}
	}
	// Method, path and size are logged.
	line := findLog(t, out, "HTTP Request received", "/admin/api/tokens")
	if line["method"] == "" || line["content_length"] != float64(len(content)) || line["request_id"] == nil {
		t.Errorf("log line = %v, want method, request ID and content_length %d", line, len(content))
	}
}

// findLog returns the first JSON log line with this message and URL path.
func findLog(t *testing.T, logs, msg, path string) map[string]any {
	t.Helper()
	for line := range strings.Lines(logs) {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == msg && entry["url"] == path {
			return entry
		}
	}
	t.Errorf("no log line %q for %s", msg, path)
	return nil
}

// TestDebugLogging_AuthenticatedRequests verifies that bodies of
// authenticated requests are still logged, also when the token's permissions
// do not allow the request, and that a token in an answer is not.
func TestDebugLogging_AuthenticatedRequests(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	logs := captureStdout(t)
	e := newMatrixEnv(t)
	e.setLogLevel(t, "debug")
	records := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)

	if status, body := e.do(roleScoped, http.MethodPut, records, txtBody("allowed-name")); status != http.StatusCreated {
		t.Fatalf("add TXT: %d %s", status, body)
	}
	if status, _ := e.do(roleScoped, http.MethodPut, records, aBody("refused-name")); status != http.StatusForbidden {
		t.Fatalf("add A: %d, want 403", status)
	}
	status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", `{"name":"logged-token","is_admin":true}`)
	var created createdToken
	if status != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.Token == "" {
		t.Fatalf("create token: %d %s", status, body)
	}

	if status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", strings.TrimSuffix(newTokenBody(e.allowedZone), "}")+`,"record_names":["logged-limit"]}`); status != http.StatusCreated {
		t.Fatalf("create token with record_names: %d %s", status, body)
	}

	var requests, responses []string
	for line := range strings.Lines(logs()) {
		if strings.Contains(line, created.Token) {
			t.Errorf("a new token is in the log: %s", line)
		}
		for _, key := range e.tokens {
			if key != "" && strings.Contains(line, key) {
				t.Errorf("a key is in the log: %s", line)
			}
		}
		var entry struct {
			Msg, Body string
			Status    int `json:"status_code"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		switch entry.Msg {
		case "HTTP Request":
			requests = append(requests, entry.Body)
		case "HTTP Response":
			responses = append(responses, fmt.Sprintf("%d %s", entry.Status, entry.Body))
		}
	}
	for _, want := range []string{"allowed-name", "refused-name", "logged-token", `"record_names":["logged-limit"]`} {
		if !strings.Contains(strings.Join(requests, "\n"), want) {
			t.Errorf("no request body with %q in the log: %q", want, requests)
		}
	}
	for _, want := range []string{"201 ", "403 ", "permission denied", `"token":"[REDACTED]"`, `"record_names":["logged-limit"]`} {
		if !strings.Contains(strings.Join(responses, "\n"), want) {
			t.Errorf("no response with %q in the log: %q", want, responses)
		}
	}
}

// TestDebugLogging_HandlerGetsCompleteBody sends a body larger than what is
// logged: the record arrives complete, the log has the start of the body.
func TestDebugLogging_HandlerGetsCompleteBody(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	logs := captureStdout(t)
	e := newMatrixEnv(t)
	e.setLogLevel(t, "debug")

	value := strings.Repeat("v", 200_000) + "end-of-value"
	records := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)
	status, body := e.do(roleScoped, http.MethodPut, records,
		fmt.Sprintf(`{"Type":%d,"Name":"large","Value":%q,"Ttl":300}`, txtType, value))
	if status != http.StatusCreated {
		t.Fatalf("add record: %d %.200s", status, body)
	}
	var record struct{ Value string }
	if err := json.Unmarshal(body, &record); err != nil || record.Value != value {
		t.Errorf("record value has %d bytes (%v), want %d", len(record.Value), err, len(value))
	}

	for _, msg := range []string{"HTTP Request", "HTTP Response"} {
		logged, _ := findLog(t, logs(), msg, records)["body"].(string)
		if len(logged) < 64<<10 || len(logged) > 65<<10 || strings.Contains(logged, "end-of-value") ||
			!strings.HasSuffix(logged, "[cut off after 65536 bytes]") {
			t.Errorf("%s: logged body has %d bytes, ending in %q; want 64 KB, marked as cut off",
				msg, len(logged), logged[max(0, len(logged)-40):])
		}
	}
}

// TestDebugLogging_SameAnswerForOversizedBody verifies that the log level does
// not change how a body above the limit is answered.
func TestDebugLogging_SameAnswerForOversizedBody(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	captureStdout(t)
	e := newMatrixEnv(t)
	zone := fmt.Sprintf("/dnszone/%d", e.allowedZone)
	padding := strings.Repeat("x", bodyLimit)
	for _, tc := range []struct{ role, method, path, body string }{
		{roleAdmin, http.MethodPost, "/dnszone", `{"Domain":"` + padding + `"}`},
		{roleAdmin, http.MethodPost, zone + "/import", padding + padding},
		{roleScoped, http.MethodPut, zone + "/records", `{"Type":3,"Value":"` + padding + `"}`},
		{roleAdmin, http.MethodPost, "/admin/api/tokens", `{"is_admin":true,"name":"` + padding + `"}`},
	} {
		answers := map[string]string{}
		for _, level := range []string{"info", "debug"} {
			e.setLogLevel(t, level)
			status, body := e.do(tc.role, tc.method, tc.path, tc.body)
			answers[level] = fmt.Sprintf("%d %s", status, body)
			if status != http.StatusRequestEntityTooLarge {
				t.Errorf("%s %s at %s: %d, want 413", tc.method, tc.path, level, status)
			}
		}
		if answers["info"] != answers["debug"] {
			t.Errorf("%s %s: %q at info, %q at debug", tc.method, tc.path, answers["info"], answers["debug"])
		}
	}
}

// TestDebugLogging_EnvironmentVariablesAreMasked: the variables of a Script
// record can be secrets. bunny.net and the admin get them, the log does not,
// neither from the client's request nor from the calls to bunny.net.
func TestDebugLogging_EnvironmentVariablesAreMasked(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	logs := captureStdout(t)
	e := newMatrixEnv(t)
	e.setLogLevel(t, "debug")

	const secret = "value-of-a-variable"
	zone := fmt.Sprintf("/dnszone/%d", e.allowedZone)
	status, body := e.do(roleAdmin, http.MethodPut, zone+"/records",
		`{"Type":11,"Name":"script-record","Value":"v","EnviromentalVariables":[{"Name":"KEY","Value":"`+secret+`"}]}`)
	if status != http.StatusCreated || !strings.Contains(string(body), secret) {
		t.Fatalf("add record: %d %s", status, body)
	}
	if status, body := e.do(roleAdmin, http.MethodGet, zone, ""); status != http.StatusOK || !strings.Contains(string(body), secret) {
		t.Fatalf("read zone: %d %s", status, body)
	}

	// Unusual forms, also ones that the proxy refuses: it logs the request first.
	for _, field := range []string{
		`"\u0045nviromentalVariables":[{"Name":"KEY","Value":"` + secret + `"}]`,
		`"EnviromentalVariables":{"KEY":"` + secret + `"}`,
		`"EnviromentalVariables":"` + secret + `"`,
	} {
		e.do(roleAdmin, http.MethodPut, zone+"/records", `{"Type":11,"Name":"script-record-2","Value":"v",`+field+`}`)
	}

	seen := map[string]bool{}
	for line := range strings.Lines(logs()) {
		if strings.Contains(line, secret) {
			t.Errorf("a value is in the log: %s", line)
		}
		var entry struct{ Msg, Body string }
		if json.Unmarshal([]byte(line), &entry) == nil && strings.Contains(entry.Body, "script-record") {
			seen[entry.Msg] = true
		}
	}
	for _, msg := range []string{"HTTP Request", "HTTP Response", "Bunny API request", "Bunny API response"} {
		if !seen[msg] {
			t.Errorf("no %q with the rest of the record in the log", msg)
		}
	}
}
