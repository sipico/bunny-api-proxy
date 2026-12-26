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
	"syscall"
	"testing"
	"time"
)

// slowServer answers "done" only after release is closed.
func slowServer(addr string) (server *http.Server, started, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	return &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			_, _ = io.WriteString(w, "done")
		}),
	}, started, release
}

// getWhenUp sends a GET request as soon as the server listens and returns the
// body of the answer, or the error, as text.
func getWhenUp(addr string) chan string {
	answer := make(chan string, 1)
	go func() {
		for range 200 {
			resp, err := http.Get("http://" + addr)
			if errors.Is(err, syscall.ECONNREFUSED) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			if err != nil {
				answer <- err.Error()
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			answer <- string(body)
			return
		}
		answer <- "the server does not listen"
	}()
	return answer
}

// TestListenerFails_OtherOneFinishes lets one listener fail while the other
// one is busy with a request: that request still gets its answer, and the
// error is returned after it.
func TestListenerFails_OtherOneFinishes(t *testing.T) {
	broken := errors.New("listener broke")
	for _, tt := range []struct {
		name  string
		start func(addr string) (started, release chan struct{}, done chan error)
		want  string
	}{
		{"metrics listener fails", func(addr string) (chan struct{}, chan struct{}, chan error) {
			mainServer, started, release := slowServer(addr)
			metricsErrors, done := make(chan error, 1), make(chan error, 1)
			go func() {
				done <- startServersAndWaitForShutdown(slog.New(slog.DiscardHandler), mainServer, &http.Server{}, metricsErrors)
			}()
			go func() { <-started; metricsErrors <- broken }()
			return started, release, done
		}, "metrics server error: listener broke"},
		{"main listener fails", func(addr string) (chan struct{}, chan struct{}, chan error) {
			metricsServer, started, release := slowServer(addr)
			metricsErrors, done := make(chan error, 1), make(chan error, 1)
			go func() { metricsErrors <- metricsServer.ListenAndServe() }()
			go func() {
				<-started
				done <- startServersAndWaitForShutdown(slog.New(slog.DiscardHandler),
					&http.Server{Addr: "invalid:address:99999"}, metricsServer, metricsErrors)
			}()
			return started, release, done
		}, "server error: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr := freeAddr(t)
			started, release, done := tt.start(addr)
			answer := getWhenUp(addr)
			select {
			case <-started:
			case text := <-answer:
				t.Fatalf("no request in progress: %s", text)
			}

			select {
			case err := <-done:
				t.Errorf("returned while a request was in progress: %v", err)
				done <- err
			case <-time.After(300 * time.Millisecond):
			}
			if conn, err := net.Dial("tcp", addr); err == nil {
				_ = conn.Close()
				t.Error("the other listener still takes new connections")
			}
			close(release)
			if text := <-answer; text != "done" {
				t.Errorf("the request in progress got %q", text)
			}
			select {
			case err := <-done:
				if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
					t.Errorf("error %v, want %q", err, tt.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("did not return after the last request")
			}
		})
	}
}

// startProxy starts the real binary against a bunny.net that never answers.
// asked is closed when the request with ?search=slow has reached bunny.net.
func startProxy(t *testing.T, addr, metricsAddr string) (cmd *exec.Cmd, log *bufio.Scanner, asked chan struct{}) {
	t.Helper()
	asked = make(chan struct{})
	stop := make(chan struct{})
	bunnyNet := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("search") == "slow" {
			close(asked)
		}
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	t.Cleanup(func() { close(stop); bunnyNet.Close() })

	cmd = exec.Command(makeBuild(t))
	cmd.Env = append(os.Environ(), "BUNNY_API_KEY=test-key", "BUNNY_API_URL="+bunnyNet.URL, "LOG_LEVEL=info",
		"DATABASE_PATH="+filepath.Join(t.TempDir(), "proxy.db"), "LISTEN_ADDR="+addr, "METRICS_LISTEN_ADDR="+metricsAddr)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, bufio.NewScanner(stdout), asked
}

// TestSecondSignalStopsAtOnce presses Ctrl-C twice while a request is in
// progress: after the first one the proxy waits for the request, after the
// second one it is gone.
func TestSecondSignalStopsAtOnce(t *testing.T) {
	t.Parallel()
	addr := freeAddr(t)
	cmd, log, asked := startProxy(t, addr, freeAddr(t))
	waitForLog := func(text string) {
		for log.Scan() {
			if strings.Contains(log.Text(), text) {
				return
			}
		}
		t.Fatalf("the log ended without %q", text)
	}

	waitForLog("Server listening")
	go func() {
		for range 200 {
			req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/dnszone?search=slow", nil)
			req.Header.Set("AccessKey", "test-key") // valid until there is an admin token
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, syscall.ECONNREFUSED) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the request did not reach bunny.net")
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	waitForLog("Received signal, shutting down")
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		t.Fatalf("the proxy did not wait for the request in progress: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Success() {
			t.Errorf("exit after the second signal: %v, want a failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still running 5 seconds after the second signal")
	}
}

// TestMetricsPortInUse_ExitCode starts the real binary with a metrics address
// that is in use.
func TestMetricsPortInUse_ExitCode(t *testing.T) {
	t.Parallel()
	used, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer used.Close()
	cmd, log, _ := startProxy(t, freeAddr(t), used.Addr().String())
	for log.Scan() { // until the proxy ends
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("exit: %v, want exit status 1", err)
	}
}
