package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/scopedkeys"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

func TestRun(t *testing.T) {
	const account = "account-key"
	t.Setenv("BUNNY_API_KEY", account) // read by mockbunny.New
	mock := mockbunny.New()
	defer mock.Close()
	dir := t.TempDir()
	file, report := filepath.Join(dir, "keys.json"), filepath.Join(dir, "report.md")
	newFile := filepath.Join(dir, "new.json")
	key := account
	do := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		if len(args) > 0 {
			args = append([]string{args[0], "-base-url", mock.URL(), "-pause", "1ms", "-file", file}, args[1:]...)
		}
		code := run(args, func(string) string { return key }, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	for _, args := range [][]string{{}, {"check"}, {"get"}, {"nonsense"}, {"get", "-nonsense"}, {"create", "-out", dir}, {"create", "-out", file}} {
		if code, out, _ := do(args...); code != 2 || out != "" {
			t.Errorf("%v: exit %d %q, want 2 and no output", args, code, out)
		}
	}

	code, out, stderr := do("create", "-out", newFile, "-report", report)
	if code != 0 || strings.Contains(out, "bnyscpd_") || !strings.Contains(out, "Keys made: 32") {
		t.Fatalf("create: exit %d %q %q", code, out, stderr)
	}
	if err := os.Rename(newFile, file); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(report); err != nil || !strings.Contains(string(b), "Keys made: 32") {
		t.Errorf("report: %q %v", b, err)
	}
	if code, out, stderr = do("check"); code != 0 {
		t.Errorf("check: exit %d %q %q", code, out, stderr)
	}
	code, out, _ = do("get")
	if code != 0 || !strings.HasPrefix(out, "bnyscpd_") || strings.Count(out, "\n") != 1 {
		t.Errorf("get: exit %d", code)
	}
	if code, _, _ = do("get", "-name", "unknown"); code != 2 {
		t.Errorf("get unknown: exit %d", code)
	}

	// A key of the set was deleted at bunny.net: the check reports it.
	mock.RevokeScopedKey(strings.TrimSpace(out))
	if code, out, _ = do("check"); code != 1 || !strings.Contains(out, "all-RUCDS") {
		t.Errorf("check with a deleted key: exit %d", code)
	}

	if code, _, stderr = do("clean", "-unused-keys"); code != 0 {
		t.Errorf("clean: exit %d %q", code, stderr)
	}
	if code, _, _ = do("get"); code != 0 {
		t.Error("clean broke the file in use")
	}

	if code, _, stderr = do("clean"); code != 0 {
		t.Errorf("clean: exit %d %q", code, stderr)
	}
	expired, err := scopedkeys.Seal(account, scopedkeys.Header{Batch: "1", Expires: time.Now().Add(-time.Minute)},
		&scopedkeys.Set{Keys: []scopedkeys.Key{{Name: scopedkeys.FullKeyName, Key: "bnyscpd_x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, expired, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr = do("get", "-file", newFile); code != 2 || out != "" || !strings.Contains(stderr, "expired") {
		t.Errorf("get an expired key: exit %d %q %q", code, out, stderr)
	}

	key = "replaced-account-key"
	if batch, err := currentBatch(key, file); batch != "" || err != nil {
		t.Errorf("keys that only an old account key can open are kept: %q %v", batch, err)
	}
	if code, _, stderr = do("get"); code != 2 || !strings.Contains(stderr, scopedkeys.ErrCannotOpen.Error()) {
		t.Errorf("another account key: exit %d %q", code, stderr)
	}
	key = ""
	if code, _, stderr = do("get"); code != 2 || !strings.Contains(stderr, "BUNNY_API_KEY is not set") {
		t.Errorf("no account key: exit %d %q", code, stderr)
	}
}

func TestCurrentBatch(t *testing.T) {
	if _, err := currentBatch("k", t.TempDir()); err == nil {
		t.Error("a directory has a batch")
	}
	bad := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := currentBatch("k", bad); err == nil {
		t.Error("nonsense has a batch")
	}
}
