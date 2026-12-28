package middleware

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// turnsTest sends requests through Turns, in a synctest bubble.
type turnsTest struct {
	handler http.Handler
	logs    strings.Builder
	wg      sync.WaitGroup
}

func newTurnsTest(n int, work http.HandlerFunc) *turnsTest {
	tt := &turnsTest{}
	logger := slog.New(slog.NewTextHandler(&tt.logs, nil))
	tt.handler = Deadline(30 * time.Second)(Turns(n, logger)(work))
	return tt
}

// send starts a request and lets it run until it waits for something.
func (tt *turnsTest) send(ctx context.Context, path string, body io.Reader, length int64) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, body).WithContext(ctx)
	r.ContentLength = length
	tt.wg.Go(func() { tt.handler.ServeHTTP(w, r) })
	synctest.Wait()
	return w
}

// slowBody gives its text after a delay.
type slowBody struct {
	delay time.Duration
	text  io.Reader
}

func (b *slowBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	b.delay = 0
	return b.text.Read(p)
}

// TestTurns_InOrder: not more than n requests work at the same time, and the
// others follow in the order in which they came.
func TestTurns_InOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var order []string
		working, most := 0, 0
		tt := newTurnsTest(2, func(_ http.ResponseWriter, r *http.Request) {
			mu.Lock()
			order = append(order, r.URL.Path)
			working++
			most = max(most, working)
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			working--
			mu.Unlock()
		})
		want := []string{"/1", "/2", "/3", "/4", "/5", "/6", "/7"}
		for _, path := range want {
			tt.send(t.Context(), path, nil, 0)
			time.Sleep(time.Millisecond)
		}
		tt.wg.Wait()
		if most != 2 {
			t.Errorf("%d requests worked at the same time, want 2", most)
		}
		if !slices.Equal(order, want) {
			t.Errorf("order %v, want %v", order, want)
		}
	})
}

// TestTurns_NoTimeLeft: a request that never gets its turn has 503 after its 30
// seconds, and one whose client leaves ends at once. Neither reaches the
// handler, and their places in the queue are free again.
func TestTurns_NoTimeLeft(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/long":
				time.Sleep(time.Minute)
			case "/waits", "/leaves":
				t.Errorf("%s has reached the handler", r.URL.Path)
			}
		})
		tt.send(t.Context(), "/long", nil, 0)
		waits := tt.send(t.Context(), "/waits", nil, 0)
		ctx, leave := context.WithCancel(t.Context())
		leaves := tt.send(ctx, "/leaves", nil, 0)
		leave()
		synctest.Wait()
		if leaves.Code != StatusClientClosedRequest {
			t.Errorf("client gone: status %d", leaves.Code)
		}
		time.Sleep(31 * time.Second)
		synctest.Wait()
		const text = `{"error":"The request took too long. Nothing was changed. Try again later."}` + "\n"
		if h := waits.Header(); waits.Code != http.StatusServiceUnavailable || waits.Body.String() != text ||
			h.Get("Retry-After") != "10" || h.Get("Content-Type") != "application/json" {
			t.Errorf("no turn: %d %v %s", waits.Code, h, waits.Body)
		}
		if logs := tt.logs.String(); strings.Count(logs, "too many requests at the same time") != 1 || !strings.Contains(logs, "path=/waits") {
			t.Errorf("log: %s", logs)
		}
		tt.wg.Wait()
		if w := tt.send(t.Context(), "/after", nil, 0); w.Code != http.StatusOK {
			t.Errorf("afterwards: status %d", w.Code)
		}
	})
}

// TestTurns_SlowBody: a client that is slow with its body does not keep a place,
// but its request needs one for the work after that.
func TestTurns_SlowBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := map[string]time.Duration{}
		tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "text" {
				t.Errorf("%s: body %q, %v", r.URL.Path, body, err)
			}
			if n, err := r.Body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Errorf("%s: read after the end: %d, %v", r.URL.Path, n, err)
			}
			time.Sleep(4 * time.Second)
			done[r.URL.Path] = time.Since(start) // one at a time
		})
		tt.send(t.Context(), "/slow", &slowBody{5 * time.Second, strings.NewReader("text")}, 4)
		tt.send(t.Context(), "/first", strings.NewReader("text"), 4)
		tt.send(t.Context(), "/second", strings.NewReader("text"), 4)
		tt.wg.Wait()
		// The slow one has its body after 5 seconds, while the second one works
		for path, want := range map[string]time.Duration{"/first": 4 * time.Second, "/second": 8 * time.Second, "/slow": 12 * time.Second} {
			if done[path] != want {
				t.Errorf("%s was done after %v, want %v", path, done[path], want)
			}
		}
	})
}

// TestTurns_BodyWithoutTurn: the time is over while the request waits for its
// place after the body, or for a place among the large bodies. The handler gets
// the error, also if it reads again.
func TestTurns_BodyWithoutTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newTurnsTest(largeBodies, func(_ http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/long":
				time.Sleep(time.Minute)
				return
			case "/holds":
				_, _ = io.ReadAll(r.Body) // only its place among the large bodies is needed
				return
			}
			for range 2 {
				if _, err := io.ReadAll(r.Body); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("%s: error %v, want the end of the time", r.URL.Path, err)
				}
			}
		})
		tt.send(t.Context(), "/body", &slowBody{time.Second, strings.NewReader("text")}, 4)
		for range largeBodies {
			tt.send(t.Context(), "/long", nil, 0)
		}
		tt.wg.Wait()

		for range largeBodies {
			tt.send(t.Context(), "/holds", &slowBody{40 * time.Second, strings.NewReader("text")}, -1)
		}
		tt.send(t.Context(), "/large", strings.NewReader("text"), smallBody+1)
		tt.wg.Wait()
	})
}

// TestTurns_LargeBodies: only so many large bodies are in memory at the same
// time, until their requests end. Small ones do not wait for them.
func TestTurns_LargeBodies(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		inMemory := map[string]int{}
		tt := newTurnsTest(1000, func(_ http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				t.Error(err)
			}
			mu.Lock()
			inMemory[r.URL.Path]++
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			inMemory[r.URL.Path]--
			mu.Unlock()
		})
		for i := range largeBodies + 6 {
			length := int64(-1) // the client does not say it
			if i%2 == 0 {
				length = smallBody + 1
			}
			tt.send(t.Context(), "/large", strings.NewReader("text"), length)
			tt.send(t.Context(), "/small", strings.NewReader("text"), smallBody)
		}
		mu.Lock()
		if inMemory["/large"] != largeBodies || inMemory["/small"] != largeBodies+6 {
			t.Errorf("in memory: %v", inMemory)
		}
		mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		mu.Lock()
		if inMemory["/large"] != 6 {
			t.Errorf("in memory after the first ones: %v", inMemory)
		}
		mu.Unlock()
		tt.wg.Wait()
	})
}

// TestWaitWithoutTurn: others work during the wait. A request that waits for
// two things at the same time takes only one place afterwards, and gives back
// what it has.
func TestWaitWithoutTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/waits":
				var wg sync.WaitGroup
				for range 3 {
					wg.Go(func() {
						if err := WaitWithoutTurn(r.Context(), 2*time.Second); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
			case "/other":
				if since := time.Since(start); since != 0 {
					t.Errorf("the other request had to wait for %v", since)
				}
			case "/late":
				if err := WaitWithoutTurn(r.Context(), time.Minute); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error %v, want the end of the time", err)
				}
			}
		})
		tt.send(t.Context(), "/waits", nil, 0)
		tt.send(t.Context(), "/other", nil, 0)
		tt.wg.Wait()
		tt.send(t.Context(), "/late", nil, 0)
		tt.wg.Wait()
		for range 3 { // the only place is free
			if w := tt.send(t.Context(), "/after", nil, 0); w.Code != http.StatusOK {
				t.Errorf("afterwards: status %d", w.Code)
			}
		}
		if err := WaitWithoutTurn(t.Context(), time.Second); err != nil {
			t.Errorf("without a turn: %v", err)
		}
	})
}

// TestLargeAnswer: with little memory, one request at a time has large answers.
// Those that wait leave their place to others.
func TestLargeAnswer(t *testing.T) { // not parallel: it changes the memory limit
	before := debug.SetMemoryLimit(100 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		start := time.Now()
		done := map[string]time.Duration{}
		tt := newTurnsTest(2, func(_ http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/small" {
				for range 2 { // two zones of a list: together one request
					err := LargeAnswer(r.Context())
					if late := r.URL.Path == "/late"; late != errors.Is(err, context.DeadlineExceeded) || !late && err != nil {
						t.Errorf("%s: error %v", r.URL.Path, err)
					}
				}
				time.Sleep(20 * time.Second)
			}
			mu.Lock()
			defer mu.Unlock()
			done[r.URL.Path] = time.Since(start)
		})
		tt.send(t.Context(), "/first", nil, 0)
		tt.send(t.Context(), "/second", nil, 0)
		tt.send(t.Context(), "/late", nil, 0)
		time.Sleep(time.Second)
		tt.send(t.Context(), "/small", nil, 0)
		tt.wg.Wait()
		for path, want := range map[string]time.Duration{"/small": time.Second, "/first": 20 * time.Second, "/second": 40 * time.Second, "/late": 50 * time.Second} {
			if done[path] != want {
				t.Errorf("%s was done after %v, want %v", path, done[path], want)
			}
		}
		// Nothing is left behind
		for range 3 {
			tt.send(t.Context(), "/again", nil, 0)
			tt.wg.Wait()
		}
		if since := time.Since(start); since != 110*time.Second {
			t.Errorf("three more after %v, want 1m50s", since)
		}
		if err := LargeAnswer(t.Context()); err != nil {
			t.Errorf("without a turn: %v", err)
		}
	})
}

// TestLargeAnswer_SameRequest: a request that reads several zones at the same time
// waits for one place, and gives it back.
func TestLargeAnswer_SameRequest(t *testing.T) { // not parallel: it changes the memory limit
	before := debug.SetMemoryLimit(100 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	working := 0
	tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if err := LargeAnswer(r.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		working++ // the race detector says if there are two
	})
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() { tt.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)) })
	}
	wg.Wait()
	if working != 100 {
		t.Errorf("%d requests worked, want 100", working)
	}
}

// TestLargeAnswers: how many fit in the memory limit.
func TestLargeAnswers(t *testing.T) { // not parallel: it changes the memory limit
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	for limit, want := range map[int64]int{math.MaxInt64: 64, 1 << 40: 64, 400 << 20: 5, 200 << 20: 2, 100 << 20: 1, 1 << 20: 1} {
		debug.SetMemoryLimit(limit)
		got := largeAnswers()
		debug.SetMemoryLimit(before)
		if got != want {
			t.Errorf("limit %d: %d, want %d", limit, got, want)
		}
	}
}
