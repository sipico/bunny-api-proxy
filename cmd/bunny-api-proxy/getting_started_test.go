package main

// Getting-started tests: the README's walkthrough and the certbot hook in
// examples/certbot are run as written, against the real stack and
// mockbunny. If the documentation and the code drift apart, these fail.
// (The first walkthrough by hand found a Quick Start that could not start
// and a certbot example that could not work.)

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const (
	readmeFile  = "../../README.md"
	quickStart  = "<!-- quickstart:begin -->"
	quickEnd    = "<!-- quickstart:end -->"
	docsZone    = "example.com"
	docsBaseURL = "http://localhost:8080"
)

// hookFile is absolute, so that a test can run the hook in another directory.
var hookFile, _ = filepath.Abs("../../examples/certbot/bunny-proxy-hook.sh")

// requireTools skips locally when a tool is missing, but fails in CI, where
// the tests must run.
func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI: %v", tool, err)
			}
			t.Skipf("%s not installed", tool)
		}
	}
}

// startDocsProxy starts the real proxy on a real port against mockbunny,
// with the zone the docs use.
func startDocsProxy(t *testing.T) (proxyURL string, mock *mockbunny.Server) {
	t.Helper()
	return startDocsProxyWithKey(t, matrixMasterKey, func(*mockbunny.Server, int64) {})
}

// startDocsProxyWithKey is startDocsProxy with another bunny.net key as the
// proxy's own key; prepare can register it, given the ID of the docs' zone.
func startDocsProxyWithKey(t *testing.T, key string, prepare func(mock *mockbunny.Server, zoneID int64)) (proxyURL string, mock *mockbunny.Server) {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", matrixMasterKey) // read by mockbunny.New
	mock = mockbunny.New()
	t.Cleanup(mock.Close)
	zoneID := mock.AddZone(docsZone)
	mock.AddZone("other.org")
	prepare(mock, zoneID)
	cfg := &config.Config{LogLevel: "error", ListenAddr: ":0", DatabasePath: filepath.Join(t.TempDir(), "proxy.db"),
		BunnyAPIURL: mock.URL(), BunnyAPIKey: key, MetricsListenAddr: "localhost:0"}
	c, err := initializeComponents(cfg)
	if err != nil {
		t.Fatalf("initializeComponents: %v", err)
	}
	t.Cleanup(func() { _ = c.store.Close() })
	srv := httptest.NewServer(c.mainRouter)
	t.Cleanup(srv.Close)
	return srv.URL, mock
}

// readmeQuickstart returns the shell commands of the README walkthrough:
// every ```bash block between the quickstart markers.
func readmeQuickstart(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start, end := strings.Index(s, quickStart), strings.Index(s, quickEnd)
	if start < 0 || end < start {
		t.Fatalf("README has no %s ... %s section", quickStart, quickEnd)
	}
	var script strings.Builder
	rest := s[start:end]
	for {
		i := strings.Index(rest, "```bash\n")
		if i < 0 {
			break
		}
		rest = rest[i+len("```bash\n"):]
		j := strings.Index(rest, "```")
		if j < 0 {
			t.Fatal("unterminated code block in the quickstart section")
		}
		script.WriteString(rest[:j])
		rest = rest[j+3:]
	}
	if script.Len() == 0 {
		t.Fatal("no bash blocks in the quickstart section")
	}
	return script.String()
}

// TestReadmeQuickstart runs the README walkthrough with bash -e: bootstrap,
// find the zone, create the ACME token, add and delete a TXT record, and
// see an A record and a TXT record with another name refused.
func TestReadmeQuickstart(t *testing.T) {
	requireTools(t, "bash", "curl", "jq")
	proxyURL, mock := startDocsProxy(t)
	runQuickstart(t, strings.ReplaceAll(readmeQuickstart(t), docsBaseURL, proxyURL), matrixMasterKey, mock)
}

// TestReadmeQuickstart_LimitedKey runs the walkthrough with the key that the
// README recommends, limited to the zone. The list to find the zone is
// refused then, so ZONE_ID is filled in by hand, as the README says.
func TestReadmeQuickstart_LimitedKey(t *testing.T) {
	requireTools(t, "bash", "curl", "jq")
	var zone int64
	proxyURL, mock := startDocsProxyWithKey(t, scopedUpstreamKey, func(mock *mockbunny.Server, zoneID int64) {
		zone = zoneID
		key := upstreamKey(mockbunny.PermissionUpdate)
		key.ZoneIDs = []int64{zoneID}
		mock.AddScopedKey(*key)
	})
	raw, err := os.ReadFile(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "set it yourself, for example `ZONE_ID=") {
		t.Error("the README does not say how to go on with a limited key")
	}
	script := strings.ReplaceAll(readmeQuickstart(t), docsBaseURL, proxyURL)
	start := strings.Index(script, "ZONE_ID=$(")
	const lookupEnd = ".Id')\n"
	end := strings.Index(script, lookupEnd)
	if start < 0 || end < start {
		t.Fatalf("no lookup of ZONE_ID in the walkthrough:\n%s", script)
	}
	runQuickstart(t, fmt.Sprintf("%sZONE_ID=%d\n%s", script[:start], zone, script[end+len(lookupEnd):]), scopedUpstreamKey, mock)
}

// runQuickstart runs the walkthrough and checks how it ends.
func runQuickstart(t *testing.T, script, key string, mock *mockbunny.Server) {
	t.Helper()
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
	cmd.Env = append(os.Environ(), "BUNNY_API_KEY="+key)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("README quickstart failed: %v\n--- script ---\n%s\n--- output ---\n%s", err, script, out.String())
	}
	// On a line of its own: the random tokens in the output can contain "403".
	if !strings.HasSuffix(out.String(), "\n403\n403\n") {
		t.Errorf("the walkthrough should end with the A record and the other name refused (403); output:\n%s", out.String())
	}
	// The test record was removed again.
	for _, z := range mock.GetState() {
		if len(z.Records) != 0 {
			t.Errorf("zone %s still has records after the walkthrough: %+v", z.Domain, z.Records)
		}
	}
}

// hookEnv is a scoped token as the README creates it for ACME: add and
// delete TXT records for challenges in example.com.
func hookEnv(t *testing.T) (proxyURL, token string, mock *mockbunny.Server) {
	t.Helper()
	proxyURL, mock = startDocsProxy(t)
	return proxyURL, acmeToken(t, proxyURL, matrixMasterKey, mock), mock
}

// acmeToken creates the admin token with the proxy's bunny.net key, and with
// that the token for hookEnv.
func acmeToken(t *testing.T, proxyURL, key string, mock *mockbunny.Server) string {
	t.Helper()
	admin := postToken(t, proxyURL, key, `{"name":"admin","is_admin":true}`)
	var zoneID int64
	for id, z := range mock.GetState() {
		if z.Domain == docsZone {
			zoneID = id
		}
	}
	return postToken(t, proxyURL, admin, `{"name":"acme","is_admin":false,"zones":[`+strconv.FormatInt(zoneID, 10)+
		`],"actions":["add_record","delete_record"],"record_types":["TXT"],"record_names":["_acme-challenge","_acme-challenge.*"]}`)
}

// postToken creates a token through the admin API and returns its value.
func postToken(t *testing.T, proxyURL, key, body string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, proxyURL+"/admin/api/tokens", strings.NewReader(body))
	req.Header.Set("AccessKey", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var created createdToken
	if resp.StatusCode != http.StatusCreated || json.NewDecoder(resp.Body).Decode(&created) != nil || created.Token == "" {
		t.Fatalf("create token %s: status %d", body, resp.StatusCode)
	}
	return created.Token
}

// runHook runs the hook once. In every case, what it prints must not hold the
// token: certbot logs it.
func runHook(t *testing.T, proxyURL, token, mode string, env ...string) (stdout, stderr string, err error) {
	t.Helper()
	// Go cannot see that bash reads the hook. This makes the hook an input of
	// the test, so that a change to it alone does not give a cached result.
	if _, err := os.Stat(hookFile); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", hookFile, mode)
	cmd.Env = append(os.Environ(),
		"BUNNY_PROXY_URL="+proxyURL, "BUNNY_PROXY_TOKEN="+token, "BUNNY_PROXY_PROPAGATION_SECONDS=0")
	cmd.Env = append(cmd.Env, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	if token != "" && strings.Contains(o.String()+e.String(), token) {
		t.Errorf("%s hook printed the token:\nstdout: %s\nstderr: %s", mode, o.String(), e.String())
	}
	return o.String(), e.String(), err
}

func txtRecords(mock *mockbunny.Server) map[string]string {
	recs := map[string]string{}
	for _, z := range mock.GetState() {
		if z.Domain != docsZone {
			continue
		}
		for _, r := range z.Records {
			if r.Type == txtType {
				recs[r.Name] = r.Value
			}
		}
	}
	return recs
}

// checkHook runs the auth hook and then the cleanup hook for a domain, and
// checks that the record is added and removed.
func checkHook(t *testing.T, proxyURL, token string, mock *mockbunny.Server, domain, wantName string) {
	t.Helper()
	out, errOut, err := runHook(t, proxyURL, token, "auth",
		"CERTBOT_DOMAIN="+domain, "CERTBOT_VALIDATION=challenge-"+wantName)
	if err != nil {
		t.Fatalf("auth hook: %v\nstderr: %s", err, errOut)
	}
	if got := txtRecords(mock)[wantName]; got != "challenge-"+wantName {
		t.Fatalf("after auth: TXT %q = %q, records %v", wantName, got, txtRecords(mock))
	}
	if _, _, err := runHook(t, proxyURL, token, "cleanup", "CERTBOT_DOMAIN="+domain,
		"CERTBOT_VALIDATION=challenge-"+wantName, "CERTBOT_AUTH_OUTPUT="+out); err != nil {
		t.Fatalf("cleanup hook: %v", err)
	}
	if _, still := txtRecords(mock)[wantName]; still {
		t.Errorf("cleanup left the record %q", wantName)
	}
}

// TestCertbotHook runs the hook the way certbot does: the auth hook adds the
// challenge record and prints its location, which certbot hands to the
// cleanup hook as CERTBOT_AUTH_OUTPUT.
func TestCertbotHook(t *testing.T) {
	requireTools(t, "bash", "curl", "python3")
	for _, tc := range []struct {
		domain, wantName string
	}{
		{"example.com", "_acme-challenge"},
		{"www.example.com", "_acme-challenge.www"},
		{"a.b.example.com", "_acme-challenge.a.b"},
		{"*.example.com", "_acme-challenge"}, // certbot passes the base domain; the hook copes with both
	} {
		t.Run(tc.domain, func(t *testing.T) {
			proxyURL, token, mock := hookEnv(t)
			checkHook(t, proxyURL, token, mock, tc.domain, tc.wantName)
		})
	}

	// The safest setup: the proxy's own bunny.net key is limited to the zone
	// too, so bunny.net does not let the proxy list zones.
	t.Run("bunny.net key limited to the zone", func(t *testing.T) {
		proxyURL, mock := startDocsProxyWithKey(t, scopedUpstreamKey, func(mock *mockbunny.Server, zoneID int64) {
			key := upstreamKey(mockbunny.PermissionRead, mockbunny.PermissionUpdate)
			key.ZoneIDs = []int64{zoneID}
			mock.AddScopedKey(*key)
		})
		checkHook(t, proxyURL, acmeToken(t, proxyURL, scopedUpstreamKey, mock), mock, "www.example.com", "_acme-challenge.www")
	})

	t.Run("domain outside the token's zones", func(t *testing.T) {
		proxyURL, token, mock := hookEnv(t)
		_, errOut, err := runHook(t, proxyURL, token, "auth", "CERTBOT_DOMAIN=www.other.org", "CERTBOT_VALIDATION=x")
		if err == nil {
			t.Fatal("auth hook succeeded for a domain outside the token's zones")
		}
		if !strings.Contains(errOut, "other.org") {
			t.Errorf("error should name the domain: %s", errOut)
		}
		if len(txtRecords(mock)) != 0 {
			t.Errorf("records were added: %v", txtRecords(mock))
		}
	})

	// Every local user can read the arguments of a running command in the
	// process list.
	t.Run("token not in the arguments of a command", func(t *testing.T) {
		proxyURL, token, mock := hookEnv(t)
		dir := t.TempDir()
		argsFile := filepath.Join(dir, "args")
		for _, tool := range []string{"curl", "python3", "sleep"} {
			path, err := exec.LookPath(tool)
			if err != nil {
				t.Fatal(err)
			}
			wrapper := fmt.Sprintf("#!/bin/sh\necho %s \"$@\" >>'%s'\nexec '%s' \"$@\"\n", tool, argsFile, path)
			if err := os.WriteFile(filepath.Join(dir, tool), []byte(wrapper), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		checkHook(t, proxyURL, token, mock, "www.example.com", "_acme-challenge.www")

		args, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"curl ", "python3 ", "sleep ", "PUT", "DELETE"} {
			if !strings.Contains(string(args), want) {
				t.Errorf("the wrappers did not record %q:\n%s", want, args)
			}
		}
		if strings.Contains(string(args), token) {
			t.Errorf("the token is in the arguments of a command:\n%s", args)
		}
	})

	// certbot runs hooks in the directory it was started in, where another
	// user may be able to write.
	t.Run("json.py in the current directory", func(t *testing.T) {
		proxyURL, token, mock := hookEnv(t)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "json.py"), []byte("raise SystemExit('json.py of the current directory was run')\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		checkHook(t, proxyURL, token, mock, "www.example.com", "_acme-challenge.www")
	})

	t.Run("missing settings", func(t *testing.T) {
		_, errOut, err := runHook(t, "", "", "auth", "CERTBOT_DOMAIN=example.com", "CERTBOT_VALIDATION=x")
		if err == nil || !strings.Contains(errOut, "BUNNY_PROXY_URL") {
			t.Errorf("want an error naming BUNNY_PROXY_URL, got %v: %s", err, errOut)
		}
	})
}
