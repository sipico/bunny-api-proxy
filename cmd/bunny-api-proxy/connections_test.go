package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// pipes is a listener whose connections are in memory, for the fake clock of
// testing/synctest.
type pipes struct {
	incoming chan net.Conn
	once     sync.Once
	closed   chan struct{}
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.incoming:
		return c, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

func (p *pipes) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func (p *pipes) Addr() net.Addr { return &net.TCPAddr{} }

// limitedServer is a server with a maximum number of connections.
type limitedServer struct {
	pipes *pipes
	limit *connections
	logs  bytes.Buffer
}

// newLimitedServer must be called inside a synctest bubble. The path /ready takes
// 3 seconds, and /busy 15.
func newLimitedServer(t *testing.T, maximum int) *limitedServer {
	t.Helper()
	s := &limitedServer{pipes: &pipes{incoming: make(chan net.Conn, 1000), closed: make(chan struct{})}}
	server := &http.Server{ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
		Handler: refuseExtra(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/busy":
				select {
				case <-time.After(15 * time.Second):
				case <-r.Context().Done(): // the end of the test
				}
			case "/ready":
				select {
				case <-time.After(3 * time.Second):
				case <-r.Context().Done():
					t.Errorf("the request for /ready ended: %v", r.Context().Err())
				}
			}
			_, _ = io.WriteString(w, "ok")
		}))}
	listener := limitConnections(server, s.pipes, maximum, slog.New(slog.NewTextHandler(&s.logs, nil)))
	s.limit = listener.(*connections)
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	return s
}

// testConn is the end of a connection that the client has.
type testConn struct {
	net.Conn
	reader *bufio.Reader
}

func (s *limitedServer) connect(t *testing.T) *testConn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	s.pipes.incoming <- server
	synctest.Wait()
	return &testConn{client, bufio.NewReader(client)}
}

// get sends a request and returns the answer, or status 0 if there is none.
func (c *testConn) get(t *testing.T, path string) (int, http.Header, string) {
	t.Helper()
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: proxy\r\n\r\n"); err != nil {
		return 0, nil, err.Error()
	}
	resp, err := http.ReadResponse(c.reader, nil)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("read the answer: %v", err)
	}
	synctest.Wait()
	return resp.StatusCode, resp.Header, string(body)
}

func (c *testConn) want(t *testing.T, name, path string, want int) {
	t.Helper()
	if status, _, body := c.get(t, path); status != want {
		t.Errorf("%s: %d %s, want %d", name, status, body, want)
	}
}

// send sends a request, or only the start of one, and does not wait for the
// answer.
func (c *testConn) send(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(c, text); err != nil {
		t.Error(err)
	}
	synctest.Wait()
}

const (
	busyRequest = "GET /busy HTTP/1.1\r\nHost: proxy\r\n\r\n"
	halfRequest = "GET / HTTP/1.1\r\n"
)

// TestConnections_LongestIdleIsClosed: above the maximum, a new connection takes
// the place of the one that has waited longest, not of one that is in use.
func TestConnections_LongestIdleIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLimitedServer(t, 3)
		first, second, unused := s.connect(t), s.connect(t), s.connect(t)
		unused.send(t, halfRequest)
		first.want(t, "first", "/", http.StatusOK)
		time.Sleep(time.Second)
		second.want(t, "second", "/", http.StatusOK)
		if s.logs.Len() != 0 {
			t.Errorf("log before the maximum is reached: %s", &s.logs)
		}
		time.Sleep(time.Second)

		s.connect(t).want(t, "fourth", "/", http.StatusOK)
		if _, err := unused.reader.ReadByte(); err == nil {
			t.Error("the connection without a complete request is still open")
		}
		s.connect(t).want(t, "fifth", "/", http.StatusOK)
		first.want(t, "longest without a request, closed", "/", 0)
		second.want(t, "second, after that", "/", http.StatusOK)
		if logs := s.logs.String(); strings.Count(logs, "maximum number of connections reached") != 1 || !strings.Contains(logs, "max_connections=3") {
			t.Errorf("log: %s", logs)
		}
	})
}

// TestConnections_AllBusy: if there is no connection to close, the health checks
// still work, and other requests get 503.
func TestConnections_AllBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLimitedServer(t, 2)
		s.connect(t).send(t, busyRequest)
		used := s.connect(t)
		used.want(t, "just used", "/", http.StatusOK)

		s.connect(t).want(t, "health check", "/health", http.StatusOK)
		slow := s.connect(t)
		slow.want(t, "ready check of 3 seconds", "/ready", http.StatusOK)
		slow.want(t, "second request on an extra connection", "/health", 0)
		used.want(t, "just used, still open", "/", http.StatusOK)

		status, header, body := s.connect(t).get(t, "/dnszone")
		if status != http.StatusServiceUnavailable || header.Get("Retry-After") != "10" || header.Get("Content-Type") != "application/json" ||
			body != `{"error":"Too many connections. Nothing was changed. Try again later."}`+"\n" {
			t.Errorf("other request: %d %v %s", status, header, body)
		}

		if status, _, body := s.connect(t).get(t, "/admin/api/whoami"); status != http.StatusServiceUnavailable ||
			body != `{"error":"too_many_connections","message":"Too many connections. Nothing was changed. Try again later."}`+"\n" {
			t.Errorf("request to the admin API: %d %s", status, body)
		}

		silent := s.connect(t)
		start := time.Now()
		if _, err := silent.reader.ReadByte(); err == nil || time.Since(start) != extraReadTimeout {
			t.Errorf("extra connection without a request: closed after %v (%v), want %v", time.Since(start), err, extraReadTimeout)
		}

		time.Sleep(15 * time.Second)
		s.connect(t).want(t, "after the long request", "/dnszone", http.StatusOK)
	})
}

// TestConnections_ExtraOnesWait: there is a maximum for extra connections too.
// The next one waits until one of them is gone. Closing the listener ends that.
func TestConnections_ExtraOnesWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLimitedServer(t, 1)
		s.connect(t).send(t, busyRequest)
		for range extraConnections {
			s.connect(t).send(t, halfRequest)
		}
		start := time.Now()
		s.connect(t).want(t, "health check", "/health", http.StatusOK)
		if waited := time.Since(start); waited != extraReadTimeout {
			t.Errorf("health check after %v, want %v", waited, extraReadTimeout)
		}
		for range extraConnections + 1 { // the cleanup closes the server
			s.connect(t).send(t, halfRequest)
		}
	})
}

// TestConnections_ExtraOneWithoutBody: a health check on an extra connection that
// says it has a body, but does not send it, does not keep its place.
func TestConnections_ExtraOneWithoutBody(t *testing.T) {
	for _, header := range []string{"Content-Length: 10", "Transfer-Encoding: chunked"} {
		synctest.Test(t, func(t *testing.T) {
			s := newLimitedServer(t, 1)
			s.connect(t).send(t, busyRequest)
			for range extraConnections {
				c := s.connect(t)
				go func() { _, _ = io.Copy(io.Discard, c) }() // gets the answer
				c.send(t, "GET /health HTTP/1.1\r\nHost: proxy\r\n"+header+"\r\n\r\n")
			}
			start := time.Now()
			s.connect(t).want(t, header, "/health", http.StatusOK)
			if waited := time.Since(start); waited > 2*time.Second {
				t.Errorf("%s: health check after %v", header, waited)
			}
		})
	}
}

// TestConnections_PlacesComeBack: closed connections do not count any more, and are
// not among those that can be closed.
func TestConnections_PlacesComeBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLimitedServer(t, 2)
		for i := range 10 {
			c := s.connect(t)
			if i%2 == 0 {
				c.want(t, "one after the other", "/", http.StatusOK)
			}
			_ = c.Close()
			synctest.Wait()
		}
		s.limit.mu.Lock()
		open, idle := s.limit.open, s.limit.idle.Len()
		s.limit.mu.Unlock()
		if open != 0 || idle != 0 || s.logs.Len() != 0 {
			t.Errorf("%d open, %d idle, log %q; want nothing", open, idle, &s.logs)
		}
	})
}

// TestConnections_AnswerBeforeTheEndOfTheBody: a client that is still sending gets
// the whole answer. For that, the server has to end the connection in two steps:
// closing it at once would reset it.
func TestConnections_AnswerBeforeTheEndOfTheBody(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 15 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	})}
	go func() { _ = server.Serve(limitConnections(server, listener, 10, slog.New(slog.DiscardHandler))) }()
	t.Cleanup(func() { _ = server.Close() })
	c, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// More than the server reads and drops to keep the connection
	if _, err := io.WriteString(c, "POST / HTTP/1.1\r\nHost: proxy\r\nContent-Length: 9000000\r\n\r\n"+strings.Repeat("x", 20_000)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(c)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d", resp.StatusCode)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Errorf("the connection ended with %v, want EOF", err)
	}
}

// TestRun_MaxConnections: the setting works in the whole proxy.
func TestRun_MaxConnections(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", "test-key")
	t.Setenv("BUNNY_API_URL", "http://bunny.invalid") // for the check of the key
	t.Setenv("DATABASE_PATH", ":memory:")
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("MAX_CONNECTIONS", "none")
	if err := run(net.Listen); err == nil || !strings.Contains(err.Error(), "MAX_CONNECTIONS") {
		t.Errorf("not a number: error %v", err)
	}

	t.Setenv("MAX_CONNECTIONS", "1")
	metricsFail := errors.New("no metrics in this test")
	addresses := make(chan string, 1)
	inUse := make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		first := true
		returned <- run(func(string, string) (net.Listener, error) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if first {
				first = false
				addresses <- l.Addr().String()
				return l, err
			}
			return &failingListener{Listener: l, wait: inUse, err: metricsFail}, err
		})
	}()
	address := <-addresses
	busy, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	for path, want := range map[string]int{"/health": http.StatusOK, "/dnszone": http.StatusServiceUnavailable} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ownClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, resp.StatusCode, want)
		}
		if resp.Header.Get("X-Request-ID") == "" {
			t.Errorf("%s: no X-Request-ID", path)
		}
	}
	_ = busy.Close()
	close(inUse)
	if err := <-returned; !errors.Is(err, metricsFail) {
		t.Errorf("run: %v", err)
	}
}

// failingListener fails as soon as wait is closed, which stops the proxy.
type failingListener struct {
	net.Listener
	wait <-chan struct{}
	err  error
}

func (l *failingListener) Accept() (net.Conn, error) {
	<-l.wait
	return nil, l.err
}

// TestMaxConnections: the setting goes before the number that fits in the memory.
func TestMaxConnections(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	number := func(n int) *int { return &n }
	for _, tc := range []struct {
		configured *int
		limit      int64
		want       int
	}{
		{nil, math.MaxInt64, 0},
		{nil, 100 << 20, 2048},
		{nil, 200 << 20, 4096},
		{nil, 1000, 1},
		{number(10), 200 << 20, 10},
		{number(0), 200 << 20, 0},
	} {
		debug.SetMemoryLimit(tc.limit)
		got := maxConnections(tc.configured)
		debug.SetMemoryLimit(before)
		if got != tc.want {
			t.Errorf("GOMEMLIMIT %d: %d connections, want %d", tc.limit, got, tc.want)
		}
	}
}
