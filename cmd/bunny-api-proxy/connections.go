package main

import (
	"container/list"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// memoryPerConnection is what the default maximum counts for one connection. An
	// idle one needs about a quarter of it. One with almost 32 KB of headers, of
	// which the end does not come, needs nearly all.
	memoryPerConnection = 100 << 10
	// readBuffer limits what the operating system keeps of a request that the
	// proxy does not read yet. Without it, that can be megabytes. GOMEMLIMIT does
	// not count it, but the memory limit of a container does.
	readBuffer = 16 << 10
	// extraConnections are for the health checks if all others are busy. Any
	// other request on them gets 503.
	extraConnections = 32
	// extraReadTimeout is the time for a request on an extra connection.
	extraReadTimeout = time.Second
	// minIdle is how long a connection must have waited before it may be closed
	// for a new one. A client that uses its connection all the time, or has just
	// opened it, is not idle: its next request can be on its way.
	minIdle = time.Second
	// logInterval is the shortest time between two warnings that the maximum is
	// reached.
	logInterval = time.Minute
)

// maxConnections returns the maximum number of connections, 0 is none:
// configured (MAX_CONNECTIONS), or else a number that fits in GOMEMLIMIT.
func maxConnections(configured *int) int {
	if configured != nil {
		return *configured
	}
	limit := debug.SetMemoryLimit(-1) // only reads it
	if limit == math.MaxInt64 {
		return 0
	}
	return max(1, int(limit/memoryPerConnection))
}

// connections is a listener with a maximum number of connections. For a new one
// above it, it closes the one that has waited longest for a request: since its
// last answer, or since it was opened. A connection with only a part of the
// headers of a request also counts as waiting. If all are busy, the new one is an
// extra connection.
type connections struct {
	net.Listener
	max    int
	logger *slog.Logger
	extra  chan struct{} // one place per extra connection
	stop   context.CancelFunc
	closed <-chan struct{}

	mu     sync.Mutex
	open   int        // without the extra ones
	idle   *list.List // of *connection, the one that has waited longest first
	logged time.Time  // last warning
}

// connection is one of connections. The fields place and since belong to the
// mutex of the owner.
type connection struct {
	net.Conn
	owner     *connections
	extra     bool
	answering atomic.Bool   // only of an extra one: its request has been read
	place     *list.Element // in idle, nil if busy
	since     time.Time     // of place
	closing   sync.Once
}

// extraKey is the context key of the *connection of a request, if it is an extra
// one.
type extraKey struct{}

// limitConnections prepares the server for the listener that it returns. Its
// handler needs refuseExtra.
func limitConnections(server *http.Server, listener net.Listener, maximum int, logger *slog.Logger) net.Listener {
	open, stop := context.WithCancel(context.Background())
	l := &connections{Listener: listener, max: maximum, logger: logger, stop: stop, closed: open.Done(),
		extra: make(chan struct{}, extraConnections), idle: list.New()}
	if tcp, ok := listener.(syscall.Conn); ok {
		if err := setReadBuffer(tcp, readBuffer); err != nil { // coverage-ignore: only if the listener is closed already
			logger.Warn("could not limit the read buffer of connections", "error", err) // coverage-ignore: as above
		}
	}
	server.ConnState = l.changed
	server.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		if conn, ok := c.(*connection); ok && conn.extra {
			return context.WithValue(ctx, extraKey{}, conn)
		}
		return ctx
	}
	return l
}

// refuseExtra is middleware for the requests on extra connections: only the health
// checks go on, all others get 503.
func refuseExtra(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, ok := r.Context().Value(extraKey{}).(*connection)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Connection", "close")
		if r.URL.Path == "/health" || r.URL.Path == "/ready" {
			if r.ContentLength == 0 {
				conn.answer()
			}
			next.ServeHTTP(w, r)
			return
		}
		const text = "Too many connections. Nothing was changed. Try again later."
		body := map[string]string{"error": text}
		if strings.HasPrefix(r.URL.Path, "/admin/") { // the format of the admin API
			body = map[string]string{"error": "too_many_connections", "message": text}
		}
		w.Header().Set("Retry-After", "10")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(body) //nolint:errcheck // the client is gone
	})
}

// Accept implements net.Listener.
func (l *connections) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	conn := &connection{Conn: c, owner: l}
	if oldest := l.add(conn); oldest != nil {
		_ = oldest.Close() //nolint:errcheck // it is not used any more
	}
	if conn.extra {
		select {
		case l.extra <- struct{}{}: // others wait in the queue of the operating system
		case <-l.closed:
			_ = c.Close() //nolint:errcheck // it was never used
			return nil, net.ErrClosed
		}
	}
	return conn, nil
}

// Close implements net.Listener.
func (l *connections) Close() error {
	l.stop()
	return l.Listener.Close()
}

// add counts a new connection. It returns the one to close for it, or makes it
// an extra one.
func (l *connections) add(conn *connection) (oldest *connection) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.open >= l.max {
		if now.Sub(l.logged) >= logInterval {
			l.logged = now
			l.logger.Warn("maximum number of connections reached", "max_connections", l.max)
		}
		oldest = l.longestIdle()
		if oldest == nil || now.Sub(oldest.since) < minIdle {
			conn.extra = true
			return nil
		}
		l.setBusy(oldest)
	}
	l.open++
	l.setIdle(conn, now)
	return oldest
}

func (l *connections) longestIdle() *connection {
	if first := l.idle.Front(); first != nil {
		if conn, ok := first.Value.(*connection); ok {
			return conn
		}
	}
	return nil
}

func (l *connections) setIdle(conn *connection, now time.Time) {
	if conn.place == nil {
		conn.place, conn.since = l.idle.PushBack(conn), now
	}
}

func (l *connections) setBusy(conn *connection) {
	if conn.place != nil {
		l.idle.Remove(conn.place)
		conn.place = nil
	}
}

// changed is the ConnState hook of the server.
func (l *connections) changed(c net.Conn, state http.ConnState) {
	conn, ok := c.(*connection)
	if !ok || conn.extra {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	switch state {
	case http.StateActive:
		l.setBusy(conn)
	case http.StateIdle:
		l.setIdle(conn, time.Now())
	}
}

// SetReadDeadline implements net.Conn. An extra connection gets less time until
// its request has been read.
func (c *connection) SetReadDeadline(t time.Time) error {
	if soon := time.Now().Add(extraReadTimeout); c.extra && !c.answering.Load() && (t.IsZero() || t.After(soon)) {
		t = soon
	}
	return c.Conn.SetReadDeadline(t)
}

// answer ends the short time to read of an extra connection: the server also
// reads during the work, to notice that the client has gone. Not for a request
// with a body: the server reads the rest of it after the answer, and would then
// wait for it without an end.
func (c *connection) answer() {
	c.answering.Store(true)
	_ = c.Conn.SetReadDeadline(time.Time{}) //nolint:errcheck // only fails if the connection is closed
}

// CloseWrite is what the server calls before it closes a connection of which it
// has not read everything. The client then still gets the answer.
func (c *connection) CloseWrite() error {
	if tcp, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return tcp.CloseWrite()
	}
	return nil
}

// Close implements net.Conn.
func (c *connection) Close() error {
	err := c.Conn.Close()
	c.closing.Do(func() {
		if c.extra {
			<-c.owner.extra
			return
		}
		c.owner.mu.Lock()
		defer c.owner.mu.Unlock()
		c.owner.open--
		c.owner.setBusy(c) // not idle: it is gone
	})
	return err
}
