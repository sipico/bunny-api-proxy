package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

// pinger is a database whose Ping the test decides.
type pinger func(context.Context) error

func (p pinger) Ping(ctx context.Context) error { return p(ctx) }

// readyLog captures the lines of the default logger about the database.
func readyLog(t *testing.T) func() []string {
	t.Helper()
	var logs bytes.Buffer
	defaultLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(defaultLogger) })
	slog.SetDefault(slog.New(logging.NewHandler(&logs, slog.LevelInfo, "")))
	return func() []string {
		entries := parseLog(t, logs.String())
		lines := make([]string, 0, len(entries))
		for _, entry := range entries {
			line := fmt.Sprint(entry["level"], " ", entry["msg"])
			if reason, ok := entry["error"]; ok {
				line += fmt.Sprint(": ", reason)
			}
			lines = append(lines, line)
		}
		logs.Reset()
		return lines
	}
}

func probe(ctx context.Context, h http.Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/ready", nil))
	return w
}

// TestReadyLog: the log says once why the database is unavailable, and once
// that it works again, however many probes there are. The answer never has the
// reason.
func TestReadyLog(t *testing.T) {
	logs := readyLog(t)
	var failure error
	h := readyHandler(pinger(func(context.Context) error { return failure }))
	const available = "INFO database available again"
	for _, step := range []struct {
		failure error
		want    string
	}{
		{nil, ""}, // works from the start: nothing to say
		{errors.New("disk error"), "ERROR database unavailable: disk error"},
		{nil, available},
		{errors.New("file is locked"), "ERROR database unavailable: file is locked"},
		{errors.New("another reason"), ""}, // still the same problem
		{nil, available},
	} {
		failure = step.failure
		for range 3 {
			w := probe(t.Context(), h)
			status, body := http.StatusOK, `{"status":"ok"}`
			if failure != nil {
				status, body = http.StatusServiceUnavailable, `{"status":"not_ready","error":"database unavailable"}`
			}
			if w.Code != status || w.Body.String() != body {
				t.Errorf("%v: answer %d %s, want %d %s", failure, w.Code, w.Body, status, body)
			}
		}
		if got := strings.Join(logs(), "\n"); got != step.want {
			t.Errorf("%v: log %q, want %q", failure, got, step.want)
		}
	}
}

// TestReadyLog_ClientDisconnects: anyone can do that, and it says nothing about
// the database.
func TestReadyLog_ClientDisconnects(t *testing.T) {
	logs := readyLog(t)
	h := readyHandler(pinger(func(ctx context.Context) error { return ctx.Err() }))
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for range 3 {
		probe(gone, h)
		probe(t.Context(), h)
	}
	if got := logs(); len(got) != 0 {
		t.Errorf("log %q, want nothing", got)
	}
}

// TestReadyLog_NoAnswer: the database hangs. That is a problem of the database,
// also if the client (such as Kubernetes) gives up before the proxy does. A
// client that leaves at once has not waited for it.
func TestReadyLog_NoAnswer(t *testing.T) {
	for _, tc := range []struct {
		wait time.Duration // of the client
		want string
	}{
		{100 * time.Millisecond, ""},
		{time.Second, "ERROR database unavailable: no answer after 1s: context canceled"},
		{time.Minute, "ERROR database unavailable: no answer after 5s: context deadline exceeded"},
	} {
		synctest.Test(t, func(t *testing.T) {
			logs := readyLog(t)
			h := readyHandler(pinger(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}))
			for range 3 {
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(tc.wait, cancel)
				probe(ctx, h)
				cancel()
			}
			if got := strings.Join(logs(), "\n"); got != tc.want {
				t.Errorf("client waits %v: log %q, want %q", tc.wait, got, tc.want)
			}
		})
	}
}

// TestReadyLog_Simultaneous: many probes at the same time also give one line,
// and a slow probe does not bring back an older result.
func TestReadyLog_Simultaneous(t *testing.T) {
	logs := readyLog(t)
	var failure error
	h := readyHandler(pinger(func(context.Context) error { return failure }))
	for _, step := range []struct {
		failure error
		want    string
	}{
		{errors.New("disk error"), "ERROR database unavailable: disk error"},
		{nil, "INFO database available again"},
	} {
		failure = step.failure
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() { probe(t.Context(), h) })
		}
		wg.Wait()
		if got := strings.Join(logs(), "\n"); got != step.want {
			t.Errorf("%v: log %q, want %q", failure, got, step.want)
		}
	}

	type slow struct{}
	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h = readyHandler(pinger(func(ctx context.Context) error {
		if ctx.Value(slow{}) == nil {
			return nil
		}
		close(started)
		<-finish
		return errors.New("too slow")
	}))
	go func() {
		defer close(done)
		probe(context.WithValue(t.Context(), slow{}, true), h)
	}()
	<-started
	probe(t.Context(), h)
	close(finish)
	<-done
	if got := logs(); len(got) != 0 {
		t.Errorf("log %q after a newer probe that succeeded, want nothing", got)
	}
}

// TestReadyLog_ClosedDatabase: the same through the complete proxy.
func TestReadyLog_ClosedDatabase(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newLogEnv(t)
	_ = e.store.Close()
	for i := range 3 {
		status, lines := e.send(t, roleNoKey, http.MethodGet, "/ready", "")
		line, logged := lines["database unavailable"]
		if status != http.StatusServiceUnavailable || logged != (i == 0) {
			t.Errorf("probe %d: status %d, logged: %v", i, status, lines)
		}
		if logged && (line["level"] != "ERROR" || !strings.Contains(fmt.Sprint(line["error"]), "database is closed")) {
			t.Errorf("line %v, want ERROR with the reason", line)
		}
		if _, answer := e.do(roleNoKey, http.MethodGet, "/ready", ""); strings.Contains(string(answer), "closed") {
			t.Errorf("the reason is in the answer: %s", answer)
		}
	}
}
