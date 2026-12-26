package main

import (
	"bufio"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// closeSignal is a listener that closes the channel closed when it is closed.
type closeSignal struct {
	net.Listener
	once   sync.Once
	closed chan struct{}
}

func (l *closeSignal) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

func listenLocal(t *testing.T) *closeSignal {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return &closeSignal{Listener: l, closed: make(chan struct{})}
}

// ownClient shares no connections with other tests.
func ownClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

// TestListenerFails_OtherOneFinishes lets one listener fail while the other
// one is busy with a request: that one takes no new requests, but the request
// still gets its answer, and only then the error is returned.
func TestListenerFails_OtherOneFinishes(t *testing.T) {
	for _, tt := range []struct {
		name        string
		mainFails   bool
		wantInError string
	}{
		{"metrics listener fails", false, "metrics server error: "},
		{"main listener fails", true, "server error: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			busy := &http.Server{
				ReadHeaderTimeout: 5 * time.Second,
				Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					close(started)
					<-release
					_, _ = io.WriteString(w, "done")
				}),
			}
			broken := &http.Server{ReadHeaderTimeout: 5 * time.Second}
			busyListener, brokenListener := listenLocal(t), listenLocal(t)
			metricsErrors, returned := make(chan error, 1), make(chan error, 1)
			mainServer, mainListener, metricsServer, metricsListener := busy, busyListener, broken, brokenListener
			if tt.mainFails {
				mainServer, mainListener, metricsServer, metricsListener = broken, brokenListener, busy, busyListener
			}
			go func() { metricsErrors <- metricsServer.Serve(metricsListener) }()
			go func() {
				returned <- startServersAndWaitForShutdown(slog.New(slog.DiscardHandler), mainServer, mainListener, metricsServer, metricsErrors)
			}()

			answer := make(chan string, 1)
			go func() {
				resp, err := ownClient().Get("http://" + busyListener.Addr().String())
				if err != nil {
					answer <- err.Error()
					return
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				answer <- string(body)
			}()
			select {
			case <-started:
			case text := <-answer:
				t.Fatalf("no request in progress: %s", text)
			}

			_ = brokenListener.Listener.Close() // its server cannot accept any more
			select {
			case <-busyListener.closed:
			case err := <-returned:
				t.Fatalf("returned without shutting down the other server: %v", err)
			}
			select {
			case err := <-returned:
				t.Errorf("returned while a request was in progress: %v", err)
				returned <- err
			default:
			}
			close(release)
			if text := <-answer; text != "done" {
				t.Errorf("the request in progress got %q", text)
			}
			if err := <-returned; !errors.Is(err, net.ErrClosed) || !strings.HasPrefix(err.Error(), tt.wantInError) {
				t.Errorf("error %v, want %q and the error of the listener", err, tt.wantInError)
			}
		})
	}
}

// proxyProcess is set in a process that proxyCommand starts: to "main" for
// main itself, or to "run" for run with the addresses in the output.
const proxyProcess = "TEST_PROXY_PROCESS"

// TestProxyProcess is not a test: it is the proxy in a process of its own.
func TestProxyProcess(t *testing.T) {
	switch os.Getenv(proxyProcess) {
	case "":
		t.Skip("only for the tests below")
	case "main":
		main()
		os.Exit(0)
	}
	if err := run(func(network, address string) (net.Listener, error) {
		l, err := net.Listen(network, address)
		if err == nil {
			_, _ = io.WriteString(os.Stdout, "listens on "+l.Addr().String()+"\n")
		}
		return l, err
	}); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

// proxyCommand returns the command that starts the proxy as a process.
func proxyCommand(t *testing.T, mode, bunnyURL, metricsAddr string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProxyProcess$")
	cmd.Env = append(os.Environ(), proxyProcess+"="+mode, "BUNNY_API_KEY=test-key", "BUNNY_API_URL="+bunnyURL, "LOG_LEVEL=info",
		"DATABASE_PATH="+filepath.Join(t.TempDir(), "proxy.db"), "LISTEN_ADDR=127.0.0.1:0", "METRICS_LISTEN_ADDR="+metricsAddr)
	return cmd
}

// TestSecondSignalStopsAtOnce presses Ctrl-C twice while a request is in
// progress that would take 30 seconds: the second one ends the process.
func TestSecondSignalStopsAtOnce(t *testing.T) {
	t.Parallel()
	asked := make(chan struct{})
	bunnyNet := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("search") == "slow" { // not the check of the key at startup
			close(asked)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(bunnyNet.Close)

	cmd := proxyCommand(t, "run", bunnyNet.URL, "127.0.0.1:0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	log := bufio.NewScanner(stdout)
	waitForLog := func(text string) (rest string) {
		for log.Scan() {
			if _, rest, found := strings.Cut(log.Text(), text); found {
				return rest
			}
		}
		t.Fatalf("the log ended without %q", text)
		return ""
	}

	addr := waitForLog("listens on ") // run opens the port of the proxy first
	waitForLog("Server listening")
	request, err := http.NewRequest(http.MethodGet, "http://"+addr+"/dnszone?search=slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("AccessKey", postToken(t, "http://"+addr, "test-key", newAdminBody))
	answered := make(chan string, 1)
	go func() {
		resp, err := ownClient().Do(request)
		if err != nil {
			answered <- err.Error()
			return
		}
		_ = resp.Body.Close()
		answered <- resp.Status
	}()
	select {
	case <-asked:
	case answer := <-answered:
		t.Fatalf("the request did not reach bunny.net: %s", answer)
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	waitForLog("Received signal, shutting down")
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	for log.Scan() { // until the process ends
		if strings.Contains(log.Text(), "Server shut down") {
			t.Error("the proxy finished the shutdown instead of stopping at once")
		}
	}
	err = cmd.Wait()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Errorf("the process ended with %v, want it ended by the signal", err)
	}
}

// TestAddressInUse_ExitCode: a server that cannot listen gives exit code 1.
// TestRun_AddressInUse checks the error itself.
func TestAddressInUse_ExitCode(t *testing.T) {
	t.Parallel()
	used := listenLocal(t)
	out, err := proxyCommand(t, "main", "http://bunny.invalid", used.Addr().String()).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "metrics server error") {
		t.Errorf("exit: %v, want exit status 1 and the error:\n%s", err, out)
	}
}
