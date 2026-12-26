package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// makeBuild runs `make build` and returns the path of the binary.
func makeBuild(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "bunny-api-proxy")
	cmd := exec.Command("make", "-C", "../..", "build", "BINARY="+binary)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make build: %v\n%s", err, out)
	}
	return binary
}

// TestMakeBuild_HasVersion starts the binary of `make build` and looks for
// the version in its log and its metrics. The metrics also have every reason of
// a refused request from the start.
func TestMakeBuild_HasVersion(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("../../.git"); err != nil {
		t.Skip("no Git repository, so there is no version to find")
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := free.Addr().String()
	cmd := exec.Command(makeBuild(t))
	cmd.Env = append(os.Environ(), "BUNNY_API_KEY=test-key", "LOG_LEVEL=info",
		"BUNNY_API_URL=http://127.0.0.1:1", "LISTEN_ADDR=127.0.0.1:0", "METRICS_LISTEN_ADDR="+metricsAddr,
		"DATABASE_PATH="+filepath.Join(t.TempDir(), "proxy.db"))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = free.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	metrics := waitForMetrics("http://" + metricsAddr + "/metrics")
	_ = cmd.Process.Kill()
	_ = cmd.Wait() // stdout is complete after it
	firstLine, _, _ := strings.Cut(stdout.String(), "\n")
	var entry struct{ Msg, Version string }
	if err := json.Unmarshal([]byte(firstLine), &entry); err != nil {
		t.Fatalf("first log line %q: %v", firstLine, err)
	}
	if entry.Msg != "Server starting" || !strings.HasPrefix(entry.Version, "v") {
		t.Errorf("log says %q, version %q; want Go's version of the commit", entry.Msg, entry.Version)
	}
	for _, want := range []string{
		`bunny_proxy_info{version="` + entry.Version + `"} 1`,
		`bunny_proxy_auth_failures_total{reason="missing"} 0`,
		`bunny_proxy_auth_failures_total{reason="invalid"} 0`,
		`bunny_proxy_auth_failures_total{reason="expired"} 0`,
		`bunny_proxy_auth_failures_total{reason="permission_denied"} 0`,
	} {
		if !strings.Contains(metrics, want+"\n") {
			t.Errorf("no line %s in the metrics:\n%s", want, metrics)
		}
	}
}

// waitForMetrics returns the answer of url, or "" if there is none in 10 seconds.
func waitForMetrics(url string) string {
	for range 100 {
		if resp, err := http.Get(url); err == nil {
			var body bytes.Buffer
			_, _ = body.ReadFrom(resp.Body)
			_ = resp.Body.Close()
			return body.String()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return ""
}

func TestBuildVersion(t *testing.T) {
	t.Parallel()
	goVersion := func(v string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: v}}
	}
	for _, tt := range []struct {
		name string
		set  string
		info *debug.BuildInfo
		want string
	}{
		{"set with -ldflags", "2026.11.1", goVersion("v0.0.0-1"), "2026.11.1"},
		{"built in a Git repository", "dev", goVersion("v0.0.0-1"), "v0.0.0-1"},
		{"built without Git", "dev", goVersion("(devel)"), "dev"},
		{"built by go test", "dev", goVersion(""), "dev"},
		{"no build information", "dev", nil, "dev"},
		{"set to nothing", "", goVersion("v0.0.0-1"), "v0.0.0-1"},
		{"set to nothing, built without Git", "", nil, "dev"},
	} {
		if got := buildVersion(tt.set, tt.info); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
