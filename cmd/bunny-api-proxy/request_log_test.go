package main

// The log of requests at the default level, through the complete router: who
// did what, one JSON format, one request ID in all lines of a request, and
// never a token, a key or the value of a record.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/config"
)

// logEnv is a matrixEnv with its log, at level info.
type logEnv struct {
	*matrixEnv
	logs func() string
	sent int
}

func newLogEnv(t *testing.T) *logEnv {
	t.Helper()
	logs := captureStdout(t)
	e := &logEnv{matrixEnv: newMatrixEnv(t), logs: logs}
	e.setLogLevel(t, "info")
	return e
}

// send sends one request with its own request ID. It returns the status and
// the lines that the request added to the log, by message. It checks what is
// true for every line: valid JSON, with the request ID, without a secret. And
// the metrics count a refused request once, for the reason in the log.
func (e *logEnv) send(t *testing.T, role, method, target, body string) (int, map[string]map[string]any) {
	t.Helper()
	e.sent++
	id := fmt.Sprintf("log-request-%d", e.sent)
	before := len(e.logs())
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Request-ID", id)
	req.Header.Set("X-Stranger", "header-of-a-stranger")
	if key := e.tokens[role]; key != "" {
		req.Header.Set("AccessKey", key)
	}
	failures := metricSeries(t, authFailuresName, "reason")
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, req)

	added := e.logs()[before:]
	entries := parseLog(t, added)
	checkFailuresCounted(t, failures, entries)
	lines := map[string]map[string]any{}
	for _, entry := range entries {
		if entry["request_id"] != id {
			t.Errorf("line without request_id %s: %v", id, entry)
		}
		lines[fmt.Sprint(entry["msg"])] = entry
	}
	for role, key := range e.tokens {
		if key != "" && strings.Contains(added, key) {
			t.Errorf("the key of %q is in the log: %s", role, added)
		}
	}
	for _, secret := range []string{"header-of-a-stranger", "secret-value", "secret-query"} {
		if strings.Contains(added, secret) {
			t.Errorf("%q is in the log: %s", secret, added)
		}
	}
	return w.Code, lines
}

// checkFailuresCounted compares the auth failures since before with the lines
// that have a reason: one at most, because a request is refused once. A failure
// of the database or a client that left has none.
func checkFailuresCounted(t *testing.T, before map[string]float64, entries []map[string]any) {
	t.Helper()
	logged, refusals := map[string]float64{}, 0
	for _, entry := range entries {
		if reason, ok := entry["reason"].(string); ok {
			logged[reason]++
			refusals++
		}
	}
	if counted := increased(before, metricSeries(t, authFailuresName, "reason")); !maps.Equal(counted, logged) || refusals > 1 {
		t.Errorf("the metrics count %v, the log has %v", counted, logged)
	}
}

// parseLog reads the lines of a log. Each one must be a JSON object that names
// every attribute once, in snake_case.
func parseLog(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range strings.Lines(logs) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Errorf("log line is not JSON (%v): %q", err, line)
			continue
		}
		for name := range entry {
			if strings.ToLower(name) != name {
				t.Errorf("attribute %q is not in snake_case: %s", name, line)
			}
			if name != "body" && strings.Count(line, `,"`+name+`":`) > 1 {
				t.Errorf("attribute %q is in the line more than once: %s", name, line)
			}
		}
		// The documentation counts refused requests by this attribute.
		if reason, ok := entry["reason"]; ok && !slices.Contains([]any{"missing", "invalid", "expired", "permission_denied"}, reason) {
			t.Errorf("reason is not one of the documented ones: %s", line)
		}
		entries = append(entries, entry)
	}
	return entries
}

// wantLine compares some attributes of a log line; nil means not there.
func wantLine(t *testing.T, lines map[string]map[string]any, msg string, want map[string]any) {
	t.Helper()
	line, ok := lines[msg]
	if !ok {
		t.Errorf("no line %q in %v", msg, lines)
		return
	}
	for name, value := range want {
		if fmt.Sprint(line[name]) != fmt.Sprint(value) {
			t.Errorf("%q: %s = %v, want %v (%v)", msg, name, line[name], value, line)
		}
	}
}

// TestRequestLog_EveryRoute sends every request of the authorization matrix
// as every role. send checks each line. Each request gets one summary line.
// A refused one also gets one WARN line that says why, and who it was.
func TestRequestLog_EveryRoute(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	reasons := map[string]string{roleNoKey: "missing", roleInvalid: "invalid", roleExpired: "expired", roleMaster: "invalid"}
	for _, c := range matrixCases() {
		if c.route == "POST /admin/api/loglevel" || strings.HasPrefix(c.route, "DELETE /admin") {
			continue // these change what the rest of the test needs
		}
		for _, role := range []string{roleNoKey, roleInvalid, roleExpired, roleMaster, roleScoped, roleAdmin} {
			method, path, body := c.req(e.matrixEnv)
			status, lines := e.send(t, role, method, path, body)
			summary := map[string]any{"level": "INFO", "method": method, "path": strings.SplitN(path, "?", 2)[0],
				"status": status, "remote_addr": "192.0.2.1:1234", "token_name": nil}
			if !c.public {
				summary["token_name"] = map[string]any{roleExpired: "matrix-expired", roleScoped: "matrix-scoped", roleAdmin: "matrix-admin"}[role]
			}
			wantLine(t, lines, "Request completed", summary)

			reason := reasons[role]
			if role == roleScoped && status == http.StatusForbidden {
				reason = "permission_denied"
			}
			if c.public || reason == "" {
				continue
			}
			var warnings int
			for _, line := range lines {
				if line["level"] != "WARN" {
					continue
				}
				warnings++
				if line["reason"] != reason || line["remote_addr"] != "192.0.2.1:1234" ||
					line["token_name"] != summary["token_name"] || (line["token_id"] == nil) != (line["token_name"] == nil) {
					t.Errorf("%s as %s: %v, want reason %s and the token %v", c.route, role, line, reason, summary["token_name"])
				}
			}
			if warnings != 1 {
				t.Errorf("%s as %s: %d WARN lines, want 1: %v", c.route, role, warnings, lines)
			}
		}
	}
}

// TestRequestLog_ListZones: a search text can be anything that the client typed.
func TestRequestLog_ListZones(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	for _, role := range []string{roleAdmin, roleScoped} {
		_, lines := e.send(t, role, http.MethodGet, "/dnszone?search=secret-query", "") // send looks for the text
		wantLine(t, lines, "list zones", map[string]any{"search": nil, "token_name": "matrix-" + role})
	}
}

// TestRequestLog_Reads: a request that changes no record has a line too, with
// what it was about and whose token it was.
func TestRequestLog_Reads(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	zone := fmt.Sprintf("/dnszone/%d", e.allowedZone)
	for _, tc := range []struct {
		method, path, body, msg string
		want                    map[string]any
	}{
		{http.MethodGet, zone, "", "get zone", map[string]any{"zone_id": e.allowedZone}},
		{http.MethodGet, zone + "/records?perPage=5", "", "list records", map[string]any{"zone_id": e.allowedZone, "page": 1}},
		{http.MethodGet, zone + "/export", "", "export records", map[string]any{"zone_id": e.allowedZone}},
		{http.MethodGet, zone + "/statistics", "", "get statistics", map[string]any{"zone_id": e.allowedZone}},
		{http.MethodPost, "/dnszone/records/scan", `{"Domain":"scan.example"}`, "trigger DNS scan", map[string]any{"domain": "scan.example", "zone_id": nil}},
		{http.MethodPost, "/dnszone/records/scan", fmt.Sprintf(`{"ZoneId":%d}`, e.allowedZone), "trigger DNS scan", map[string]any{"domain": nil, "zone_id": e.allowedZone}},
		{http.MethodGet, zone + "/records/scan", "", "get DNS scan result", map[string]any{"zone_id": e.allowedZone}},
		{http.MethodPost, "/dnszone/checkavailability", `{"Name":"free.example"}`, "check zone availability", map[string]any{"name": "free.example", "available": true}},
	} {
		status, lines := e.send(t, roleAdmin, tc.method, tc.path, tc.body)
		if status != http.StatusOK {
			t.Errorf("%s %s: status %d, want 200", tc.method, tc.path, status)
		}
		tc.want["level"], tc.want["token_name"] = "INFO", "matrix-admin"
		wantLine(t, lines, tc.msg, tc.want)
	}
}

// TestRequestLog_Denied: the line says what the token wanted to do.
func TestRequestLog_Denied(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	allowed, other := fmt.Sprintf("/dnszone/%d", e.allowedZone), fmt.Sprintf("/dnszone/%d", e.otherZone)
	const value = `"Name":"denied","Value":"secret-value"}`
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		msg                      string
		want                     map[string]any
	}{
		{"zone", http.MethodGet, other, "", 403, "permission denied",
			map[string]any{"action": "get_zone", "zone_id": e.otherZone, "record_type": nil, "name": nil}},
		{"record type", http.MethodPut, allowed + "/records", `{"Type":0,` + value, 403, "permission denied",
			map[string]any{"action": "add_record", "zone_id": e.allowedZone, "record_type": "A", "name": "denied"}},
		{"admin only", http.MethodDelete, allowed, "", 403, "permission denied",
			map[string]any{"action": "delete_zone", "zone_id": e.allowedZone}},
		{"admin field", http.MethodPut, allowed + "/records", `{"Type":3,"ScriptId":7,` + value, 400, "permission denied",
			map[string]any{"action": "add_record", "zone_id": e.allowedZone, "record_type": "TXT", "fields": "ScriptId"}},
		{"changed admin field", http.MethodPost, fmt.Sprintf("%s/records/%d", allowed, e.txtRecord), `{"AutoSslIssuance":false,` + value, 400, "permission denied",
			map[string]any{"action": "update_record", "zone_id": e.allowedZone, "record_id": e.txtRecord, "record_type": "TXT", "fields": "AutoSslIssuance"}},
		{"type of the existing record, update", http.MethodPost, fmt.Sprintf("%s/records/%d", allowed, e.aRecord), `{"Ttl":60}`, 404,
			"record type not permitted for this token",
			map[string]any{"action": "update_record", "zone_id": e.allowedZone, "record_id": e.aRecord, "record_type": "A"}},
		{"type of the existing record, delete", http.MethodDelete, fmt.Sprintf("%s/records/%d", allowed, e.aRecord), "", 404,
			"record type not permitted for this token",
			map[string]any{"action": "delete_record", "zone_id": e.allowedZone, "record_id": e.aRecord, "record_type": "A"}},
		{"admin API", http.MethodGet, "/admin/api/tokens", "", 403, "permission denied",
			map[string]any{"path": "/admin/api/tokens"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, lines := e.send(t, roleScoped, tc.method, tc.path, tc.body)
			if status != tc.status {
				t.Errorf("status %d, want %d", status, tc.status)
			}
			tc.want["level"], tc.want["reason"] = "WARN", "permission_denied"
			tc.want["token_id"], tc.want["token_name"] = e.scopedTokenID, "matrix-scoped"
			wantLine(t, lines, tc.msg, tc.want)
		})
	}
}

// TestRequestLog_Changes: every change of a record or zone has a line with the
// token that made it.
func TestRequestLog_Changes(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	records := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)

	for _, role := range []string{roleAdmin, roleScoped} {
		who := map[string]any{"level": "INFO", "token_name": "matrix-" + role, "zone_id": e.allowedZone}
		change := func(msg, method, path, body, recordType string) {
			t.Helper()
			status, lines := e.send(t, role, method, path, body)
			if status >= 300 {
				t.Errorf("%s as %s: status %d", msg, role, status)
			}
			who["record_type"] = nil
			if recordType != "" {
				who["record_type"] = recordType
			}
			if lines[msg]["token_id"] == nil {
				t.Errorf("%s as %s: no token_id: %v", msg, role, lines)
			}
			wantLine(t, lines, msg, who)
		}
		change("add record", http.MethodPut, records, `{"Type":3,"Name":"changed","Value":"secret-value"}`, "TXT")
		var added int64 // the highest ID
		for _, record := range e.mock.GetZone(e.allowedZone).Records {
			added = max(added, record.ID)
		}
		_, lines := e.send(t, role, http.MethodPut, records, `{"Type":3,"Name":"changed-2","Value":"secret-value"}`)
		wantLine(t, lines, "add record", map[string]any{"record_id": added + 1, "name": "changed-2"})

		who["record_id"] = added
		path := fmt.Sprintf("%s/%d", records, added)
		change("update record", http.MethodPost, path, `{"Type":3,"Name":"changed","Value":"secret-value"}`, "TXT")
		// Without a type in the request, only the look-up for a scoped token knows it.
		known := map[string]string{roleScoped: "TXT"}[role]
		change("update record", http.MethodPost, path, `{"Name":"changed","Value":"secret-value"}`, known)
		// The name of a record that the proxy looked up, else the one in the
		// request, or none: "" would be the zone itself.
		for body, name := range map[string]any{`{"Value":"secret-value"}`: nil, `{"Name":"other","Value":"secret-value"}`: "other", `{"Name":"","Value":"secret-value"}`: ""} {
			if role == roleScoped {
				name = "changed"
			}
			_, lines := e.send(t, role, http.MethodPost, path, body)
			wantLine(t, lines, "update record", map[string]any{"record_id": added, "name": name})
		}
		change("delete record", http.MethodDelete, path, "", known)
	}

	zone := fmt.Sprintf("/dnszone/%d", e.allowedZone)
	for msg, req := range map[string][3]string{
		"create zone":       {http.MethodPost, "/dnszone", `{"Domain":"new.example"}`},
		"update zone":       {http.MethodPost, zone, `{"SoaEmail":"a@example.com"}`},
		"import records":    {http.MethodPost, zone + "/import", "x 300 IN TXT \"secret-value\"\n"},
		"enable DNSSEC":     {http.MethodPost, zone + "/dnssec", ""},
		"disable DNSSEC":    {http.MethodDelete, zone + "/dnssec", ""},
		"issue certificate": {http.MethodPost, zone + "/certificate/issue", `{"Domain":"*.allowed.example"}`},
		"trigger DNS scan":  {http.MethodPost, "/dnszone/records/scan", fmt.Sprintf(`{"ZoneId":%d}`, e.allowedZone)},
		"delete zone":       {http.MethodDelete, fmt.Sprintf("/dnszone/%d", e.otherZone), ""},
	} {
		_, lines := e.send(t, roleAdmin, req[0], req[1], req[2])
		wantLine(t, lines, msg, map[string]any{"level": "INFO", "token_name": "matrix-admin"})
		if lines[msg]["zone_id"] == nil || lines[msg]["token_id"] == nil {
			t.Errorf("%s: no zone_id or token_id: %v", msg, lines[msg])
		}
	}
}

// TestRequestLog_Tokens: changes of tokens name both the token that did it and
// the one that was changed.
func TestRequestLog_Tokens(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)

	_, lines := e.send(t, roleAdmin, http.MethodPost, "/admin/api/tokens",
		fmt.Sprintf(`{"name":"made","zones":[%d],"actions":["add_record"],"record_types":["TXT"]}`, e.allowedZone))
	wantLine(t, lines, "token created", map[string]any{"token_name": "matrix-admin", "name": "made", "is_admin": false})
	made := lines["token created"]["id"]
	if made == nil || made == lines["token created"]["token_id"] {
		t.Errorf("token created: %v, want the ID of the new token as id", lines["token created"])
	}
	path := fmt.Sprintf("/admin/api/tokens/%v", made)
	_, lines = e.send(t, roleAdmin, http.MethodPost, path+"/permissions",
		fmt.Sprintf(`{"zone_id":%d,"allowed_actions":["add_record"],"record_types":["TXT"]}`, e.otherZone))
	want := map[string]any{"token_name": "matrix-admin", "target_token_id": made, "permission_id": lines["permission added"]["permission_id"]}
	wantLine(t, lines, "permission added", want)
	_, lines = e.send(t, roleAdmin, http.MethodDelete, fmt.Sprintf("%s/permissions/%v", path, want["permission_id"]), "")
	wantLine(t, lines, "permission deleted", want)
	_, lines = e.send(t, roleAdmin, http.MethodDelete, path, "")
	wantLine(t, lines, "token deleted", map[string]any{"token_name": "matrix-admin", "id": made})

	// Whatever the old and the new level hide.
	for _, level := range []string{"warn", "error", "error", "info"} {
		_, lines = e.send(t, roleAdmin, http.MethodPost, "/admin/api/loglevel", `{"level":"`+level+`"}`)
		wantLine(t, lines, "log level changed", map[string]any{"token_name": "matrix-admin", "new_level": level, "level": "WARN"})
	}
}

// TestRequestLog_FirstSetup: the first token is made with the bunny.net key,
// which is not a token.
func TestRequestLog_FirstSetup(t *testing.T) {
	logs := captureStdout(t)
	c, err := initializeComponents(&config.Config{LogLevel: "info", DatabasePath: ":memory:", BunnyAPIKey: matrixMasterKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	(&matrixEnv{handler: c.mainRouter}).createToken(t, matrixMasterKey, `{"name":"first","is_admin":true}`)

	lines := map[string]map[string]any{}
	for _, entry := range parseLog(t, logs()) {
		lines[fmt.Sprint(entry["msg"])] = entry
	}
	wantLine(t, lines, "Server starting", map[string]any{"log_level": "info"})
	for _, msg := range []string{"token created", "Request completed"} {
		wantLine(t, lines, msg, map[string]any{"master_key": true, "token_id": nil, "token_name": nil})
	}
}

// TestRequestLog_UpstreamError: the lines about a failure of bunny.net belong
// to a request and a token.
func TestRequestLog_UpstreamError(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	records := fmt.Sprintf("/dnszone/%d/records", e.allowedZone)
	for _, tc := range []struct {
		upstream, status int
		msg, level       string
	}{
		{http.StatusInternalServerError, http.StatusBadGateway, "bunny.net server error", "ERROR"},
		{http.StatusUnauthorized, http.StatusBadGateway, "upstream authentication failed", "ERROR"},
		{http.StatusForbidden, http.StatusBadGateway, "bunny.net refused a request, without naming the proxy's API key as the cause", "ERROR"},
		{http.StatusTooManyRequests, http.StatusTooManyRequests, "bunny.net limits the number of requests", "WARN"},
	} {
		for _, role := range []string{roleAdmin, roleScoped} {
			e.mock.SetNextError(tc.upstream, "failed", 1)
			status, lines := e.send(t, role, http.MethodPut, records, `{"Type":3,"Name":"x","Value":"secret-value"}`)
			if status != tc.status {
				t.Errorf("bunny.net answers %d: status %d, want %d", tc.upstream, status, tc.status)
			}
			who := map[string]any{"token_name": "matrix-" + role}
			wantLine(t, lines, "Bunny API call", who)
			who["level"] = tc.level
			wantLine(t, lines, tc.msg, who)
			if lines["add record"] != nil {
				t.Errorf("the failed change is logged as made: %v", lines)
			}
		}
	}

	// A search text can be the value of a record. The connection fails.
	e.mock.Close()
	status, lines := e.send(t, roleScoped, http.MethodGet, records+"?search=secret-query", "")
	if status != http.StatusBadGateway {
		t.Errorf("status %d, want 502", status)
	}
	wantLine(t, lines, "bunny.net unreachable", map[string]any{"level": "ERROR", "token_name": "matrix-scoped"})
	// Nothing was sent, so nothing can have changed.
	_, lines = e.send(t, roleAdmin, http.MethodPut, records, `{"Type":3,"Name":"x","Value":"secret-value"}`)
	wantLine(t, lines, "bunny.net unreachable", nil)
	if lines["change not confirmed"] != nil {
		t.Errorf("a change that was not sent is logged: %v", lines)
	}
}

// TestRequestLog_ClientDisconnects: a client that leaves is not a failure of
// bunny.net, and neither is the end of the other calls when one zone of a list
// cannot be read.
func TestRequestLog_ClientDisconnects(t *testing.T) {
	for _, path := range []string{"/dnszone/1/records", "/dnszone"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureStdout(t)
				p := newTimeoutProxy(t, "info", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
				before := len(logs())
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://proxy.example"+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("AccessKey", p.scoped)
				if resp, err := p.client.Do(req); err == nil {
					_ = resp.Body.Close()
					t.Fatalf("answer %d before the client left", resp.StatusCode)
				}
				time.Sleep(time.Minute)

				lines := map[string]map[string]any{}
				for _, entry := range parseLog(t, logs()[before:]) {
					if entry["level"] != "INFO" {
						t.Errorf("%v, want no WARN or ERROR", entry)
					}
					lines[fmt.Sprint(entry["msg"])] = entry
				}
				wantLine(t, lines, "Bunny API call cancelled", map[string]any{"token_name": "timeout-scoped"})
				wantLine(t, lines, "client disconnected before the answer",
					map[string]any{"method": http.MethodGet, "path": path, "token_name": "timeout-scoped"})
				wantLine(t, lines, "Request completed", map[string]any{"status": 499})
			})
		})
	}
}

// TestRequestLog_WithoutToken: what someone without a token can write into the
// log is short, and cannot break or forge a line, at any level.
func TestRequestLog_WithoutToken(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	for _, level := range []string{"info", "debug"} {
		e := newLogEnv(t)
		e.setLogLevel(t, level)
		for name, target := range map[string]string{
			"long path":     "/dnszone/" + strings.Repeat("p", 30_000),
			"control bytes": "/dnszone/" + strings.Repeat("%00", 10_000),
			"forged line":   `/x%22%7D%0A%7B%22level%22:%22ERROR%22,%22msg%22:%22forged%22%7D%0A%1B%5B31m`,
			"query":         "/dnszone?search=secret-query",
			"admin":         "/admin/api/" + strings.Repeat("p", 30_000),
		} {
			before := len(e.logs())
			for _, role := range []string{roleNoKey, roleInvalid} {
				for _, method := range []string{http.MethodPost, strings.Repeat("M", 30_000)} {
					if status, lines := e.send(t, role, method, target, "secret-value"); len(lines) > 3 || status < 400 {
						t.Errorf("%s at %s: status %d with %d lines: %v", name, level, status, len(lines), lines)
					}
				}
			}
			for line := range strings.Lines(e.logs()[before:]) {
				if len(line) > 4500 || strings.Contains(line, `"msg":"forged"`) || strings.Contains(line, "\x1b") {
					t.Errorf("%s at %s: line of %d bytes: %.300q", name, level, len(line), line)
				}
			}
		}
	}
}

// TestRequestLog_UpstreamValues: text from bunny.net cannot break a line, and
// a long one is cut off.
func TestRequestLog_UpstreamValues(t *testing.T) {
	logs := captureStdout(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"ErrorKey":"a\"}\n{\"msg\":\"forged\"}\u001b[31m`+strings.Repeat("m", 100_000)+`"}`)
	}))
	t.Cleanup(upstream.Close)
	c, err := initializeComponents(&config.Config{LogLevel: "info", DatabasePath: ":memory:",
		BunnyAPIURL: upstream.URL, BunnyAPIKey: matrixMasterKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	e := &matrixEnv{handler: c.mainRouter}
	e.tokens = map[string]string{roleAdmin: e.createToken(t, matrixMasterKey, `{"name":"admin","is_admin":true}`).Token}
	if status, _ := e.do(roleAdmin, http.MethodGet, "/dnszone/1", ""); status != http.StatusBadGateway {
		t.Fatalf("status %d", status)
	}
	found := false
	for _, entry := range parseLog(t, logs()) {
		if message, ok := entry["error_key"].(string); ok {
			found = true
			if len(message) > 600 || !strings.HasSuffix(message, "[cut off after 500 bytes]") {
				t.Errorf("error_key has %d bytes: %.700s", len(message), message)
			}
		}
		if entry["msg"] == "forged" {
			t.Errorf("forged line: %v", entry)
		}
	}
	if !found {
		t.Error("no line with bunny.net's error key")
	}
}

// TestDebugLogging_NoPartOfAKey: the debug log has the headers, but not even
// the end of a key.
func TestDebugLogging_NoPartOfAKey(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	e.setLogLevel(t, "debug")
	before := len(e.logs())
	if status, _ := e.do(roleScoped, http.MethodGet, "/dnszone?search=visible&AccessKey=key-in-query&Api%5FTo%6ben=key-in-query", ""); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if logs := e.logs()[before:]; strings.Contains(logs, "key-in-query") || !strings.Contains(logs, "search=visible") {
		t.Errorf("want the query without the values of keys: %s", logs)
	}
	for _, msg := range []string{"HTTP Request", "Bunny API request"} {
		found := false
		for _, entry := range parseLog(t, e.logs()[before:]) {
			headers, _ := entry["headers"].(map[string]any)
			if entry["msg"] != msg {
				continue
			}
			for name, value := range headers {
				if strings.EqualFold(name, "AccessKey") {
					found = true
					if value != "[REDACTED]" {
						t.Errorf("%s: AccessKey is logged as %v", msg, value)
					}
				}
			}
		}
		if !found {
			t.Errorf("no %q with the header AccessKey", msg)
		}
	}
}

// TestRequestLog_ClientLeftEarly: anyone can send requests and disconnect at
// once. That is not a failure of the proxy, whatever it was doing.
func TestRequestLog_ClientLeftEarly(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, path := range []string{"/dnszone", "/admin/api/whoami", "/admin/api/tokens"} {
		for _, role := range []string{roleInvalid, roleMaster, roleScoped, roleAdmin} {
			before := len(e.logs())
			req := httptest.NewRequestWithContext(gone, http.MethodGet, path, nil)
			req.Header.Set("AccessKey", e.tokens[role])
			failures := metricSeries(t, authFailuresName, "reason")
			w := httptest.NewRecorder()
			e.handler.ServeHTTP(w, req)
			if counted := increased(failures, metricSeries(t, authFailuresName, "reason")); len(counted) != 0 {
				t.Errorf("%s as %s: auth failures %v, want none", path, role, counted)
			}
			if w.Code != 499 || w.Body.Len() != 0 {
				t.Errorf("%s as %s: answer %d %s, want 499 without a body", path, role, w.Code, w.Body)
			}
			entries := parseLog(t, e.logs()[before:])
			if len(entries) != 2 {
				t.Errorf("%s as %s: %d lines, want 2: %v", path, role, len(entries), entries)
			}
			for _, entry := range entries {
				if entry["level"] != "INFO" {
					t.Errorf("%s as %s: %v, want INFO", path, role, entry)
				}
			}
		}
	}
}

// TestRequestLog_DatabaseFails: that is not a wrong key, in the log or in the
// metrics.
func TestRequestLog_DatabaseFails(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	_ = e.store.Close()
	for _, path := range []string{"/dnszone", "/admin/api/tokens"} {
		for _, role := range []string{roleInvalid, roleScoped, roleAdmin} {
			failures := metricSeries(t, authFailuresName, "reason")
			status, lines := e.send(t, role, http.MethodGet, path, "")
			if status != http.StatusInternalServerError {
				t.Errorf("%s as %s: status %d, want 500", path, role, status)
			}
			if counted := increased(failures, metricSeries(t, authFailuresName, "reason")); len(counted) != 0 {
				t.Errorf("%s as %s: auth failures %v, want none: %v", path, role, counted, lines)
			}
		}
	}
}

// TestRequestLog_ChangeNotConfirmed: bunny.net may have made a change that it
// did not confirm. The log says who tried what. It does not if bunny.net
// refused the change.
func TestRequestLog_ChangeNotConfirmed(t *testing.T) {
	const zone = `{"Id":1,"Records":[{"Id":10,"Type":3,"Name":"a","Value":"v"}]}`
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
		want   bool
	}{
		{"client disconnects", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true},
		{"timeout", func(_ http.ResponseWriter, r *http.Request) { time.Sleep(requestDeadline + time.Second) }, true},
		{"broken connection", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
		{"500", answerAfter(0, 500, `{"ErrorKey":"k","Message":"m"}`), true},
		{"302", answerAfter(0, 302, ""), true},
		{"408 of a gateway", answerAfter(0, 408, `{"ErrorKey":"k","Message":"m"}`), true},
		{"400", answerAfter(0, 400, `{"ErrorKey":"k","Message":"m"}`), false},
		{"400 without a message", answerAfter(0, 400, ""), false},
		{"401", answerAfter(0, 401, ""), false},
		{"403", answerAfter(0, 403, ""), false},
		{"404", answerAfter(0, 404, ""), false},
		{"429", answerAfter(0, 429, ""), false},
	} {
		for _, change := range []struct {
			method, path, body string
			want               map[string]any
		}{
			{http.MethodPut, "/dnszone/1/records", `{"Type":3,"Name":"n","Value":"secret-value"}`,
				map[string]any{"action": "add_record", "record_id": nil, "record_type": "TXT", "name": "n"}},
			{http.MethodPost, "/dnszone/1/records/10", `{"Name":"n","Value":"secret-value"}`, // it keeps the name "a"
				map[string]any{"action": "update_record", "record_id": 10, "record_type": "TXT", "name": "a"}},
			{http.MethodDelete, "/dnszone/1/records/10", "",
				map[string]any{"action": "delete_record", "record_id": 10, "record_type": "TXT", "name": nil}},
		} {
			t.Run(tc.name+", "+change.method, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					logs := captureStdout(t)
					failures := metricSeries(t, authFailuresName, "reason")
					p := newTimeoutProxy(t, "warn", func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body) // or a disconnect is not noticed
						if r.Method == http.MethodGet {
							_, _ = io.WriteString(w, zone)
							return
						}
						tc.answer(w, r)
					})
					ctx := t.Context()
					if tc.name == "client disconnects" {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, time.Second)
						defer cancel()
					}
					req, err := http.NewRequestWithContext(ctx, change.method, "http://proxy.example"+change.path, strings.NewReader(change.body))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("AccessKey", p.scoped)
					if resp, err := p.client.Do(req); err == nil {
						_ = resp.Body.Close()
					}
					time.Sleep(time.Minute)

					entries := parseLog(t, logs())
					checkFailuresCounted(t, failures, entries)
					lines := map[string]map[string]any{}
					for _, entry := range entries {
						lines[fmt.Sprint(entry["msg"])] = entry
					}
					if _, ok := lines["change not confirmed"]; ok != tc.want {
						t.Fatalf("logged %v, want %v: %s", ok, tc.want, logs())
					}
					if tc.want {
						change.want["level"], change.want["token_name"], change.want["zone_id"] = "WARN", "timeout-scoped", 1
						wantLine(t, lines, "change not confirmed", change.want)
					}
					if strings.Contains(logs(), "secret-value") {
						t.Errorf("the value is in the log: %s", logs())
					}
				})
			})
		}
	}
}

// TestRequestLog_UpdateKeepsType: an update never changes the type of a record
// at bunny.net, so the log has the type of the record that the proxy looked up,
// like its name. For an admin there is no look-up, only the request.
func TestRequestLog_UpdateKeepsType(t *testing.T) {
	for msg, answer := range map[string]http.HandlerFunc{"update record": answerAfter(0, 204, ""), "change not confirmed": answerAfter(0, 500, "")} {
		t.Run(msg, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						_, _ = io.WriteString(w, `{"Id":1,"Domain":"a.example","Records":[{"Id":10,"Type":0,"Name":"home","Value":"192.0.2.7"}]}`)
						return
					}
					answer(w, r)
				})
				both := p.createToken(t, p.admin, `{"name":"both","is_admin":false,"zones":[1],"actions":["update_record"],"record_types":["A","TXT"]}`)
				for token, want := range map[string]string{both: "A", p.admin: "TXT"} {
					before := len(logs())
					if _, _, err := p.do(t, token, http.MethodPost, "/dnszone/1/records/10", `{"Type":3,"Name":"home","Value":"v"}`); err != nil {
						t.Fatal(err)
					}
					lines := map[string]map[string]any{}
					for _, entry := range parseLog(t, logs()[before:]) {
						lines[fmt.Sprint(entry["msg"])] = entry
					}
					wantLine(t, lines, msg, map[string]any{"record_id": 10, "name": "home", "record_type": want})
				}
			})
		})
	}
}

// TestRequestLog_ChangeAfterRetry: the first attempt to delete may have worked,
// so a refusal of the second one does not mean that nothing changed.
func TestRequestLog_ChangeAfterRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureStdout(t)
		attempts := 0
		p := newTimeoutProxy(t, "warn", func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			w.WriteHeader(map[bool]int{true: 502, false: 404}[attempts == 1])
		})
		if status, _, err := p.do(t, p.admin, http.MethodDelete, "/dnszone/1/records/10", ""); err != nil || status != http.StatusNotFound {
			t.Fatalf("answer %d %v, want 404", status, err)
		}
		if !strings.Contains(logs(), "change not confirmed") {
			t.Errorf("not logged: %s", logs())
		}
	})
}

// TestRequestLog_Retry: the lines about a retry have the status, no search
// text and no reason, which only refused requests have (see parseLog).
func TestRequestLog_Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureStdout(t)
		p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
		if status, _, err := p.do(t, p.admin, http.MethodGet, "/dnszone/1/records?search=secret-query", ""); err != nil || status != http.StatusBadGateway {
			t.Fatalf("answer %d %v, want 502", status, err)
		}
		if strings.Contains(logs(), "secret-query") {
			t.Errorf("the search text is in the log: %s", logs())
		}
		lines := map[string]map[string]any{}
		for _, entry := range parseLog(t, logs()) {
			lines[fmt.Sprint(entry["msg"])] = entry
		}
		for _, msg := range []string{"HTTP request failed, retrying", "HTTP request failed, no more retries"} {
			wantLine(t, lines, msg, map[string]any{"status": 502, "url": "http://bunny.example/dnszone/1/records", "token_name": "admin", "reason": nil})
		}
	})
}

// TestRequestLog_ErrorsThatRepeatTheRequest: bunny.net, or a gateway, can
// repeat the request in its error text. Only the debug log has that text, and
// it never has the proxy's bunny.net key.
func TestRequestLog_ErrorsThatRepeatTheRequest(t *testing.T) {
	const key = "bunny-net-key-0123456789"
	for _, level := range []string{"info", "debug"} {
		for _, status := range []int{400, 403, 422, 500, 503, 600} {
			t.Run(fmt.Sprintf("%d at %s", status, level), func(t *testing.T) {
				logs := captureStdout(t)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					message, _ := json.Marshal("error-text " + r.Header.Get("AccessKey") + string(body))
					w.Header().Set("X-Repeated", r.Header.Get("AccessKey"))
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"ErrorKey":"the-error-key","Field":"the-field","Message":%s}`, message)
				}))
				t.Cleanup(upstream.Close)
				c, err := initializeComponents(&config.Config{LogLevel: level, DatabasePath: ":memory:",
					BunnyAPIURL: upstream.URL, BunnyAPIKey: key})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.store.Close() })
				e := &matrixEnv{handler: c.mainRouter}
				e.tokens = map[string]string{roleAdmin: e.createToken(t, key, `{"name":"admin","is_admin":true}`).Token}
				e.do(roleAdmin, http.MethodPut, "/dnszone/1/records", `{"Type":3,"Name":"x","Value":"secret-value"}`)

				parseLog(t, logs())
				if strings.Contains(logs(), key) {
					t.Errorf("bunny.net's key is in the log: %s", logs())
				}
				for _, text := range []string{"error-text", "secret-value"} {
					if strings.Contains(logs(), text) != (level == "debug") {
						t.Errorf("%q in the log: %v: %s", text, level != "debug", logs())
					}
				}
				if status >= 500 && (!strings.Contains(logs(), "the-error-key") || !strings.Contains(logs(), "the-field") || !strings.Contains(logs(), fmt.Sprint(status))) {
					t.Errorf("the log has no status, error key and field: %s", logs())
				}
			})
		}
	}
}

// TestRequestLog_PasswordInBunnyURL: BUNNY_API_URL can have a password for
// something in between.
func TestRequestLog_PasswordInBunnyURL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	working := strings.Replace(upstream.URL, "http://", "http://user:url-password@", 1)
	t.Cleanup(upstream.Close)
	stopped := httptest.NewServer(nil)
	stopped.Close()
	for name, url := range map[string]string{
		"working": working,
		"stopped": strings.Replace(stopped.URL, "http://", "http://user:url-password@", 1),
		"invalid": "http://user:url-password@bunny.example:port",
	} {
		logs := captureStdout(t)
		c, err := initializeComponents(&config.Config{LogLevel: "debug", DatabasePath: ":memory:", BunnyAPIURL: url, BunnyAPIKey: matrixMasterKey})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.store.Close() })
		e := &matrixEnv{handler: c.mainRouter}
		e.tokens = map[string]string{roleAdmin: e.createToken(t, matrixMasterKey, `{"name":"admin","is_admin":true}`).Token}
		if status, _ := e.do(roleAdmin, http.MethodPut, "/dnszone/1/records", `{"Type":3}`); status < 500 {
			t.Errorf("%s: status %d", name, status)
		}
		if strings.Contains(logs(), "url-password") {
			t.Errorf("%s: the password is in the log: %s", name, logs())
		}
	}
}

// callerAttrs are the attributes that every line of a request starts with.
var callerAttrs = regexp.MustCompile(`,"request_id":"[^"]*"(?:,"token_id":\d+,"token_name":"[^"]*")?`)

// withoutCaller removes them, for tests about the rest of a line.
func withoutCaller(logs string) string {
	return callerAttrs.ReplaceAllString(logs, "")
}
