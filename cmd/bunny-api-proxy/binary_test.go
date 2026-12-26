package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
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
// the version in its log. It stops by itself: the directory of its database
// does not exist.
func TestMakeBuild_HasVersion(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("../../.git"); err != nil {
		t.Skip("no Git repository, so there is no version to find")
	}
	cmd := exec.Command(makeBuild(t))
	cmd.Env = append(os.Environ(), "BUNNY_API_KEY=test-key", "LOG_LEVEL=info",
		"DATABASE_PATH="+filepath.Join(t.TempDir(), "missing", "proxy.db"))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err == nil {
		t.Error("the proxy started without a database")
	}
	firstLine, _, _ := strings.Cut(stdout.String(), "\n")
	var entry struct{ Msg, Version string }
	if err := json.Unmarshal([]byte(firstLine), &entry); err != nil {
		t.Fatalf("first log line %q: %v", firstLine, err)
	}
	if entry.Msg != "Server starting" || !strings.HasPrefix(entry.Version, "v") {
		t.Errorf("log says %q, version %q; want Go's version of the commit", entry.Msg, entry.Version)
	}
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
