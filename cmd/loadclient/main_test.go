package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

const testKey = "load-test-key"

// startMock starts a mockbunny that wants testKey.
func startMock(t *testing.T) string {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", testKey)
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	// As in cmd/mockbunny. mockbunny's own server starts before its routes are
	// complete, and the race detector does not see that another process, the
	// proxy, only sends requests later.
	server := httptest.NewServer(mock.Handler())
	t.Cleanup(server.Close)
	return server.URL
}

// proxyBinary builds the real proxy, once for all tests.
var proxyBinary = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("go", "build", "-o", binaryDir, "../bunny-api-proxy").CombinedOutput()
	if err != nil {
		err = fmt.Errorf("go build: %w\n%s", err, out)
	}
	return filepath.Join(binaryDir, "bunny-api-proxy"), err
})

var binaryDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "loadclient")
	if err != nil {
		panic(err)
	}
	binaryDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// startProxy starts the real proxy in front of mockURL.
func startProxy(t *testing.T, mockURL string) (proxyURL, metricsURL string) {
	t.Helper()
	binary, err := proxyBinary()
	if err != nil {
		t.Fatal(err)
	}
	addr, metricsAddr := freeAddr(t), freeAddr(t)
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), "BUNNY_API_KEY="+testKey, "BUNNY_API_URL="+mockURL, "LOG_LEVEL=error",
		"LISTEN_ADDR="+addr, "METRICS_LISTEN_ADDR="+metricsAddr, "DATABASE_PATH="+filepath.Join(t.TempDir(), "proxy.db"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	proxyURL = "http://" + addr
	for range 100 {
		if resp, err := http.Get(proxyURL + "/ready"); err == nil {
			_ = resp.Body.Close()
			return proxyURL, "http://" + metricsAddr + "/metrics"
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the proxy does not answer")
	return "", ""
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// runClient runs the load client for a second, unless args say otherwise.
func runClient(t *testing.T, args ...string) (code int, output string) {
	t.Helper()
	var out bytes.Buffer
	args = append([]string{"-duration", "1s", "-interval", "400ms", "-workers", "4", "-zones", "3", "-records", "2"}, args...)
	code = run(context.Background(), args, &out, &out)
	return code, out.String()
}

func TestRun_AllAnswersRight(t *testing.T) {
	mock := startMock(t)
	proxy, metrics := startProxy(t, mock)
	code, out := runClient(t, "-proxy", proxy, "-mock", mock, "-metrics", metrics, "-duration", "12s",
		"-zones", "33") // two pages in the list of zones
	if code != 0 || !strings.Contains(out, " 0 wrong answers") {
		t.Fatalf("exit code %d, output:\n%s", code, out)
	}
	for _, step := range []string{"find zone", "add record", "list records", "update record", "get zone", "delete record", "list after delete",
		"refused: other type", "refused: other zone", "refused: unknown key", "refused: deleted token",
		"client leaves early", "health and ready", "refused: no key", "refused: admin only",
		"refused: no such route", "refused: slash at the end",
		"types: add", "types: add with POST", "types: list records", "types: update", "types: get zone", "types: delete",
		"refused: add other type or name", "refused: change to other type or name", "not found: update other type or name", "not found: delete other type or name",
		"refused: broken JSON", "refused: no value", "refused: unknown field", "refused: unknown log level", "refused: ID not a number", "refused: too large",
		"not found: zone", "not found: record", "not found: hidden record", "not found: token", "not found: deleted zone",
		"admin: create token", "new token", "whoami", "admin: token details", "admin: list tokens", "admin: delete token",
		"refused: no permission yet", "admin: add permission", "new permission", "refused: second permission",
		"admin: delete permission", "refused: deleted permission", "reduced token", "refused: reduced token",
		"token before it expires", "refused: expired token",
		"admin: create admin token", "admin: list zones", "refused: deleted admin token",
		"admin: check availability", "admin: create zone", "refused: zone exists", "admin: update zone", "admin: get zone", "admin: delete zone",
		"admin: add record", "admin: update record", "admin: delete record", "admin: import", "admin: export",
		"admin: DNSSEC", "admin: statistics", "admin: scan", "admin: scan result", "refused: certificate",
		"bunny.net 429", "bunny.net 503: change", "bunny.net 503: read"} {
		if !strings.Contains(out, "\n"+step+" ") {
			t.Errorf("no step %q in the report", step)
		}
	}
	// Seconds, req/s, three times, wrong answers; the processor (all, stolen, and
	// the load client, as the test gives no IDs) and memory; the proxy
	computer := `( +[\d.]+){2} +- +- +[\d.]+ \| +- +[\d.]+`
	if runtime.GOOS != "linux" {
		computer = " open /proc/stat: .*"
	}
	if !regexp.MustCompile(`(?m)^( +[\d.]+){6} \|` + computer + ` \|( +[\d.]+){5}$`).MatchString(out) {
		t.Errorf("no line with the state of the proxy in:\n%s", out)
	}
	if t.Failed() {
		t.Log(out)
	}
}

// With TLS, the proxy uses HTTP/2, as with the real bunny.net. It needs no
// setting of its own: SSL_CERT_FILE is one of Go's.
func TestRun_HTTP2(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Go does not use SSL_CERT_FILE on every system")
	}
	t.Setenv("BUNNY_API_KEY", testKey)
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	handler := mock.Handler()
	plain := httptest.NewServer(handler) // for the load client's own preparation
	t.Cleanup(plain.Close)
	var http2, other atomic.Int64
	secure := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			http2.Add(1)
		} else {
			other.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	secure.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused certificate below
	secure.EnableHTTP2 = true
	secure.StartTLS()
	t.Cleanup(secure.Close)

	// Without SSL_CERT_FILE, the proxy must not trust this certificate.
	proxy, metrics := startProxy(t, secure.URL)
	code, out := runClient(t, "-proxy", proxy, "-mock", plain.URL, "-metrics", metrics)
	if code != 2 || !strings.Contains(out, "502") || http2.Load()+other.Load() != 0 {
		t.Errorf("unknown certificate: exit code %d, %d requests, want 2 and 0; output:\n%s", code, http2.Load()+other.Load(), out)
	}

	certFile := filepath.Join(t.TempDir(), "cert.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw})
	if err := os.WriteFile(certFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)
	proxy, metrics = startProxy(t, secure.URL)
	code, out = runClient(t, "-proxy", proxy, "-mock", plain.URL, "-metrics", metrics)
	if code != 0 || !strings.Contains(out, " 0 wrong answers") {
		t.Errorf("exit code %d, output:\n%s", code, out)
	}
	if http2.Load() == 0 || other.Load() != 0 {
		t.Errorf("%d requests with HTTP/2 and %d without, want all with HTTP/2", http2.Load(), other.Load())
	}
}

func TestRun_Direct(t *testing.T) {
	code, out := runClient(t, "-direct", "-mock", startMock(t), "-proxy", "http://127.0.0.1:1")
	if code != 0 || !strings.Contains(out, "delete record") || strings.Contains(out, "refused") {
		t.Errorf("exit code %d, output:\n%s", code, out)
	}
}

// With -start-file, the setup is done before the start, and the load only comes
// after it.
func TestRun_StartFile(t *testing.T) {
	mock := startMock(t)
	file := filepath.Join(t.TempDir(), "start")
	args := []string{"-mock", mock, "-direct", "-workers", "2", "-zones", "2", "-duration", "300ms", "-start-file", file}
	out := &watcher{stop: func() {}}
	ended := make(chan int, 1)
	go func() { ended <- run(t.Context(), args, out, out) }()
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(out.String(), "waiting for "+file); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the setup is not done:\n%s", out)
		}
	}
	select {
	case <-ended:
		t.Fatalf("it did not wait:\n%s", out)
	case <-time.After(time.Second):
	}
	if strings.Contains(out.String(), "right/s") {
		t.Errorf("load before the start:\n%s", out)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := <-ended; code != 0 || !strings.Contains(out.String(), " 0 wrong answers") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
}

// The error is that of mockbunny, and not that the others have stopped after it.
func TestRun_SetupFails(t *testing.T) {
	mock, err := url.Parse(startMock(t))
	if err != nil {
		t.Fatal(err)
	}
	var records atomic.Int64
	forward := httputil.NewSingleHostReverseProxy(mock)
	forward.ErrorLog = log.New(io.Discard, "", 0) // requests that the others stop
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/records") && records.Add(1) == 100 {
			http.Error(w, "no more records", http.StatusInsufficientStorage)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	code, out := runClient(t, "-mock", server.URL, "-zones", "40")
	if code != 2 || !strings.Contains(out, "making a record in mockbunny: status 507 instead of 201: no more records") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
}

// stepLine is a line of the table of -steps, with these last columns.
func stepLine(clients int, failed, recovered string) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`(?m)^step %d +\d+ +\d+ +[\d.]+ +[\d.]+ +[\d.]+ +%s +0 +\d+ +%s$`, clients, failed, recovered))
}

// startCrowded starts something before the proxy that answers 503 if there are
// more than 20 requests at the same time, and then calls full.
func startCrowded(t *testing.T, proxy string, full func(http.ResponseWriter)) string {
	t.Helper()
	target, err := url.Parse(proxy)
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(target)
	forward.ErrorLog = log.New(io.Discard, "", 0) // clients that leave early
	var now atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer now.Add(-1)
		if now.Add(1) > 20 {
			full(w)
			return
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestRun_Steps(t *testing.T) {
	mock := startMock(t)
	proxy, metrics := startProxy(t, mock)
	crowded := startCrowded(t, proxy, func(w http.ResponseWriter) { http.Error(w, "too busy", http.StatusServiceUnavailable) })
	code, out := runClient(t, "-proxy", crowded, "-mock", mock, "-metrics", metrics, "-steps", "2,60,60", "-recovery", "2s")
	if code != 0 || strings.Contains(out, "too busy") || !stepLine(2, "0", `\d+\.\d`).MatchString(out) || !stepLine(60, `[1-9]\d*`, `\d+\.\d`).MatchString(out) {
		t.Errorf("exit code %d:\n%s", code, out)
	}
}

// An answer that does not come from too much load is a mistake, also in a run
// with -steps. The details are not in the output, because that can be public.
func TestRun_StepsFindMistakes(t *testing.T) {
	mock := startMock(t)
	proxy, metrics := startProxy(t, mock)
	crowded := startCrowded(t, proxy, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"secret":1}`)) })
	code, out := runClient(t, "-proxy", crowded, "-mock", mock, "-metrics", metrics, "-steps", "60", "-recovery", "2s")
	if code != 1 || !strings.Contains(out, "not because of too much load") || strings.Contains(out, "secret") || strings.Contains(out, "instead of") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
}

// When the proxy has ended, the steps after that make no sense.
func TestRun_StepsNoRecovery(t *testing.T) {
	mock := startMock(t)
	proxy, metrics := startProxy(t, mock)
	var requests atomic.Int64
	broken := startBroken(t, proxy, func(r *http.Request, _ string) {
		// Only the load searches, the setup does not. The first requests are right.
		if (requests.Load() > 0 || r.URL.Query().Has("search")) && requests.Add(1) > 20 {
			r.URL.Host = "127.0.0.1:1" // nothing there: the answer is 502
		}
	}, nil)
	code, out := runClient(t, "-proxy", broken, "-mock", mock, "-metrics", metrics, "-steps", "8,9", "-recovery", "1s")
	if code != 0 || !stepLine(8, `[1-9]\d*`, "never").MatchString(out) || strings.Contains(out, "step 9") {
		t.Errorf("exit code %d:\n%s", code, out)
	}
}

func TestStepList(t *testing.T) {
	var s stepList
	if err := s.Set("64, 256,1024"); err != nil || !slices.Equal(s, []int{64, 256, 1024}) {
		t.Errorf("got %v, %v", s, err)
	}
	for _, text := range []string{"", "0", "64,", "64,-1", "many"} {
		if err := s.Set(text); err == nil {
			t.Errorf("%q is accepted", text)
		}
	}
}

func TestOverloaded(t *testing.T) {
	for kind, expected := range map[string]bool{
		"status 503 instead of 200": true, "status 504 instead of 200": true, "status 429 instead of 200": true,
		"status 400 instead of 200": false, "status 200 instead of 413": false,
		"status 200 instead of 403": false, "status 404 instead of 204": false, "another zone": false,
	} {
		if got := overloaded(&wrongAnswer{kind, ""}); got != expected {
			t.Errorf("%s: got %v", kind, got)
		}
	}
	for details, expected := range map[string]bool{
		`{"error":"failed to read request body: i/o timeout"}`:                   true,
		`{"error":"failed to parse request body: unexpected end of JSON input"}`: false,
	} {
		if got := overloaded(&wrongAnswer{"status 400 instead of 413", details}); got != expected {
			t.Errorf("%s: got %v", details, got)
		}
	}
	if !overloaded(io.ErrUnexpectedEOF) {
		t.Error("no answer: got false")
	}
}

func TestRun_StoppedBeforeStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	args := []string{"-mock", startMock(t), "-direct", "-zones", "2", "-start-file", filepath.Join(t.TempDir(), "never")}
	if code := run(ctx, args, &out, &out); code != 2 || !strings.Contains(out.String(), "stopped before the start") {
		t.Errorf("exit code %d:\n%s", code, out.String())
	}
}

func TestRun_Rate(t *testing.T) {
	code, out := runClient(t, "-direct", "-mock", startMock(t), "-rate", "50")
	match := regexp.MustCompile(`(\d+) requests, 0 wrong`).FindStringSubmatch(out)
	if code != 0 || match == nil {
		t.Fatalf("exit code %d, output:\n%s", code, out)
	}
	// Less is possible on a slow machine, more is not.
	if n := match[1]; len(n) > 2 || n == "0" || n > "60" && len(n) == 2 {
		t.Errorf("%s requests in a second, want about 50", n)
	}
}

// startBroken starts something between the client and the proxy that makes
// mistakes, as a bug in the proxy would. rewrite can change a request, given
// the token of the admin; modify can change an answer.
func startBroken(t *testing.T, proxy string, rewrite func(r *http.Request, admin string), modify func(*http.Response)) string {
	t.Helper()
	target, err := url.Parse(proxy)
	if err != nil {
		t.Fatal(err)
	}
	var admin atomic.Value
	admin.Store("")
	broken := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			if token, _ := admin.Load().(string); token != "" && rewrite != nil {
				rewrite(r.Out, token)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if modify != nil {
				modify(resp)
			}
			if resp.Request.URL.Path != "/admin/api/tokens" || admin.Load() != "" {
				return nil
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			var made struct{ Token string }
			if err == nil {
				err = json.Unmarshal(body, &made)
			}
			admin.Store(made.Token)
			return err
		},
		ErrorLog: log.New(io.Discard, "", 0), // clients that leave early
	})
	t.Cleanup(broken.Close)
	return broken.URL
}

// watcher keeps the output of the load client, and calls stop when it has a
// line "WRONG after 1 s: ..." for everything in want.
type watcher struct {
	mu   sync.Mutex
	out  strings.Builder
	want []string
	stop func()
}

func (w *watcher) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out.Write(p)
	if !slices.ContainsFunc(w.want, func(want string) bool { return !strings.Contains(w.out.String(), " s: "+want) }) {
		w.stop()
	}
	return len(p), nil
}

func (w *watcher) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.String()
}

func TestRun_FindsMistakes(t *testing.T) {
	mock := startMock(t)
	isZone := regexp.MustCompile(`^/dnszone/\d+$`)
	for _, tt := range []struct {
		name    string
		rewrite func(r *http.Request, admin string)
		modify  func(*http.Response)
		want    []string
	}{
		{"every token reads a zone as the admin", func(r *http.Request, admin string) {
			if r.Method == http.MethodGet && r.Header.Get("AccessKey") != "" && isZone.MatchString(r.URL.Path) {
				r.Header.Set("AccessKey", admin)
			}
		}, nil, []string{"get zone: LEAK: the token sees another record"}},
		{"every token lists the zones as the admin", func(r *http.Request, admin string) {
			if r.URL.Path == "/dnszone" {
				r.URL.RawQuery = ""
				r.Header.Set("AccessKey", admin)
			}
		}, nil, []string{"find zone: LEAK: the token sees another zone"}},
		{"a delete does nothing", func(r *http.Request, _ string) {
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/records/") {
				r.Method, r.URL.Path = http.MethodGet, "/health"
			}
		}, func(resp *http.Response) {
			if resp.Request.URL.Path == "/health" {
				resp.StatusCode = http.StatusNoContent
				resp.Body = http.NoBody
				resp.Header.Del("Content-Length")
			}
		}, []string{"list after delete: deleted record is still there"}},
		{"the admin sees no zones", func(r *http.Request, admin string) {
			if r.URL.Path == "/dnszone" && r.Header.Get("AccessKey") == admin {
				r.URL.RawQuery = "search=nothing"
			}
		}, nil, []string{"admin: list zones: wrong number of zones"}},
		{"a deleted permission still works", func(r *http.Request, admin string) {
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/permissions/") {
				r.Method, r.URL.Path = http.MethodGet, "/health"
			}
		}, func(resp *http.Response) {
			if resp.Request.URL.Path == "/health" && resp.Request.Header.Get("AccessKey") != "" {
				resp.StatusCode = http.StatusNoContent
				resp.Body = http.NoBody
				resp.Header.Del("Content-Length")
			}
		}, []string{"refused: deleted permission: status 200 instead of 403"}},
		{"a token sees no records", nil, func(resp *http.Response) {
			if resp.Request.Method == http.MethodGet && isZone.MatchString(resp.Request.URL.Path) && resp.StatusCode == http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				resp.Body = io.NopCloser(strings.NewReader(strings.Replace(string(body), `"Records"`, `"NoRecords"`, 1)))
				resp.ContentLength = -1
				resp.Header.Del("Content-Length")
			}
		}, []string{"new token: record is missing"}},
		{"a permission without its limit to names", nil, func(resp *http.Response) {
			if resp.Request.Method == http.MethodGet && resp.Request.URL.Path == "/admin/api/whoami" {
				body, _ := io.ReadAll(resp.Body)
				resp.Body = io.NopCloser(strings.NewReader(strings.ReplaceAll(string(body), "record_names", "no_names")))
				resp.ContentLength = -1
				resp.Header.Del("Content-Length")
			}
		}, []string{"whoami: another permission"}},
		{"errors do not hide a leak", func(r *http.Request, admin string) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/records") && r.Method == http.MethodPut:
				if rand.IntN(2) == 0 {
					r.URL.Path = "/nothing"
				}
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records"):
				r.Header.Set("AccessKey", admin)
			}
		}, nil, []string{"add record: status 400 instead of 201", "list records: LEAK: the token sees another record"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proxy, metrics := startProxy(t, mock)
			// Until the mistakes are found: a slow machine needs more time
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			found := &watcher{want: tt.want, stop: stop}
			code := run(ctx, []string{"-duration", "1m", "-workers", "4", "-zones", "3", "-records", "2",
				"-proxy", startBroken(t, proxy, tt.rewrite, tt.modify), "-mock", mock, "-metrics", metrics}, found, found)
			out := found.String()
			live, report, _ := strings.Cut(out, " wrong answers\n")
			for _, want := range tt.want {
				if code != 1 || !regexp.MustCompile(`(?m)^WRONG after \d+ s: `+want).MatchString(live) ||
					!regexp.MustCompile(`(?m)^ +\d+  `+want+`$`).MatchString(report) {
					t.Errorf("exit code %d, want 1 and %q in:\n%s", code, want, out)
				}
			}
		})
	}
}

// TestRun_OtherUpstream checks that no load goes to a proxy that uses another
// server than this mockbunny, such as bunny.net.
func TestRun_OtherUpstream(t *testing.T) {
	proxy, metrics := startProxy(t, startMock(t))
	code, out := runClient(t, "-proxy", proxy, "-mock", startMock(t), "-metrics", metrics)
	if code != 2 || !strings.Contains(out, "does not use this mockbunny") {
		t.Errorf("exit code %d, output:\n%s", code, out)
	}
}

// With -steps, the output can be public, so it does not show what was wrong in
// the setup either.
func TestRun_StepsWrongSetup(t *testing.T) {
	mock := startMock(t)
	proxy, metrics := startProxy(t, mock)
	broken := startBroken(t, proxy, nil, func(resp *http.Response) {
		if resp.Request.Method == http.MethodGet && strings.HasPrefix(resp.Request.URL.Path, "/dnszone/") {
			resp.Body = io.NopCloser(strings.NewReader(`{"Domain":"secret.example"}`))
			resp.ContentLength = -1
			resp.Header.Del("Content-Length")
		}
	})
	code, out := runClient(t, "-proxy", broken, "-mock", mock, "-metrics", metrics, "-steps", "2")
	if code != 2 || !strings.Contains(out, "wrong answer in the setup: another zone") || strings.Contains(out, "secret") {
		t.Errorf("exit code %d, output:\n%s", code, out)
	}
}

func TestRun_CannotStart(t *testing.T) {
	mock := startMock(t)
	for name, args := range map[string][]string{
		"unknown flag": {"-nonsense"},
		"no clients":   {"-workers", "0"},
		"one zone":     {"-zones", "1"},
		"many zones":   {"-zones", "1001"},
		"many records": {"-records", "401"},
		"many clients": {"-zones", "2", "-workers", "1001"},
		"no mockbunny": {"-mock", "http://127.0.0.1:1"},
		"no proxy":     {"-mock", mock, "-proxy", "http://127.0.0.1:1"},
	} {
		if code, out := runClient(t, args...); code != 2 || out == "" {
			t.Errorf("%s: exit code %d, output %q", name, code, out)
		}
	}
}

// TestLimits checks the client's own idea of what a token may see.
func TestLimits(t *testing.T) {
	dev := limits{types: []string{"MX"}, dev: true}
	for _, tt := range []struct {
		limits limits
		record record
		want   bool
	}{
		{dev, record{Type: 4, Name: "dev.x"}, true},
		{dev, record{Type: 4, Name: "x"}, false},
		{dev, record{Type: 3, Name: "dev.x"}, false},
		{limits{types: []string{"MX"}}, record{Type: 4, Name: "x"}, true},
	} {
		if got := tt.limits.allow(tt.record); got != tt.want {
			t.Errorf("%+v allows %+v: %v, want %v", tt.limits, tt.record, got, tt.want)
		}
	}

	z := &zone{limits: dev, seeds: []record{{Type: 4, Name: "dev.seed4", Value: seedValue}, {Type: 4, Name: "seed4", Value: seedValue}}}
	seen, mine := record{ID: 1, Type: 4, Name: "dev.seed4", Value: seedValue}, record{ID: 2, Type: 4, Name: "dev.w", Value: "v"}
	for want, records := range map[string][]record{
		"":                                     {seen, mine},
		"wrong number of records":              {mine},
		"record is missing":                    {seen},
		"wrong number of records:":             {{ID: 1, Type: 4, Name: "dev.seed4", Value: "changed"}, mine},
		"LEAK: the token sees another record":  {seen, mine, {Type: 4, Name: "seed4"}},
		"LEAK: the token sees another record:": {seen, mine, {Type: 99, Name: "dev.x"}},
	} {
		if err := z.sees(records, 2, "v"); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%v: got %v, want %q", records, err, want)
		}
	}
}

// TestLeave_OwnConnections checks that a client that leaves early never shares
// a connection with others.
func TestLeave_OwnConnections(t *testing.T) {
	var mu sync.Mutex
	paths := map[string]map[string]bool{} // of each connection
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if paths[r.RemoteAddr] == nil {
			paths[r.RemoteAddr] = map[string]bool{}
		}
		paths[r.RemoteAddr][r.URL.Path] = true
		_ = json.NewEncoder(w).Encode(zoneList{Items: []zoneAnswer{{ID: 7, Records: []record{{ID: 8, Type: typeTXT, Name: "_acme-challenge", Value: seedValue}}}}})
	}))
	t.Cleanup(server.Close)
	l := newLoad(options{proxy: server.URL, workers: 1}, io.Discard)
	for range 50 {
		if err := l.leave(t.Context(), &zone{id: 7, challenge: 8}); err != nil {
			t.Fatal(err)
		}
		if err := l.send(t.Context(), l.proxy, request{method: http.MethodGet, path: "/other", status: http.StatusOK}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	left := false
	for _, used := range paths {
		left = left || used["/dnszone"]
		if len(used) > 1 {
			t.Errorf("one connection for both: %v", used)
		}
	}
	if !left {
		t.Error("no request of a client that leaves arrived")
	}
}

func TestAllZones(t *testing.T) {
	const total = 65
	l := &load{zones: total}
	seeds := make([]record, 2*len(recordTypes))
	for i := range seeds {
		seeds[i] = record{Name: "host1", Value: seedValue}
	}
	all := make([]zoneAnswer, total+1) // one more than there should be
	for i := range all {
		all[i] = zoneAnswer{ID: int64(i + 1), Records: seeds}
		l.zone = append(l.zone, zone{id: int64(i + 1)})
	}
	for name, tc := range map[string]struct {
		page  int
		zones []zoneAnswer
		right bool
	}{
		"first page":     {1, all[:32], true},
		"second page":    {2, all[32:64], true},
		"last page":      {3, all[64:65], true},
		"zone missing":   {1, all[:31], false},
		"nothing":        {3, nil, false},
		"zone too many":  {3, all[64:], false},
		"wrong page":     {2, all[:32], false},
		"record missing": {3, []zoneAnswer{{ID: 65, Records: seeds[1:]}}, false},
	} {
		if err := l.allZones(zoneList{Items: tc.zones}, tc.page); (err == nil) != tc.right {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHas(t *testing.T) {
	records := []record{{ID: 1, Value: "a"}, {ID: 2, Value: "b"}}
	for _, tt := range []struct {
		id    int64
		value string
		ok    bool
	}{{2, "b", true}, {2, "a", false}, {3, "a", false}} {
		if err := has(records, tt.id, tt.value); (err == nil) != tt.ok {
			t.Errorf("has(%d, %q) = %v", tt.id, tt.value, err)
		}
	}
	if has([]record{{Value: "a"}}, 0, "a") == nil {
		t.Error("a record without an ID is accepted")
	}
}

func TestHistogram(t *testing.T) {
	var h histogram
	if h.quantile(0.5) != 0 {
		t.Error("an empty histogram has a quantile")
	}
	for i := range 100 {
		h.add(time.Duration(i+1) * time.Millisecond)
	}
	for part, want := range map[float64]float64{0.5: 50, 0.99: 99, 1: 100} {
		if got := h.quantile(part); got < want || got > want*1.06 {
			t.Errorf("quantile(%v) = %v ms, want %v to 5%% more", part, got, want)
		}
	}
	h.add(24 * time.Hour) // above the last bucket
	if got := h.quantile(1); got != h.max {
		t.Errorf("quantile(1) = %v, want the maximum %v", got, h.max)
	}
}

func TestProxyState_NoMetrics(t *testing.T) {
	empty := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(empty.Close)
	for url, want := range map[string]string{
		empty.URL:            "no process_resident_memory_bytes",
		"http://127.0.0.1:1": "refused",
		"::":                 "missing protocol scheme",
	} {
		l := &load{metrics: url, client: http.DefaultClient}
		if got := l.proxyState(); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", url, got, want)
		}
	}
}

// TestStats_Begin checks that the time of the setup does not count.
func TestStats_Begin(t *testing.T) {
	s := newStats(io.Discard)
	s.begin()
	s.add("slow step", time.Minute, nil, true)
	s.add("step", time.Millisecond, nil, false)
	if h, seconds := s.interval(); h.count != 1 || seconds > 60 {
		t.Errorf("%d requests in %v seconds", h.count, seconds)
	}
}

func TestReport_NoRequests(t *testing.T) {
	if err := newStats(io.Discard).report(); err == nil {
		t.Error("a run without requests counts as good")
	}
}
