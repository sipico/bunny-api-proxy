package middleware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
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
// but its request needs one for the work after that. A small body is there before
// the request has its turn.
func TestTurns_SlowBody(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"small", strings.Repeat("x", smallBody), strings.Repeat("x", smallBody+1)} {
		for _, length := range []int64{int64(len(text)), -1} {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				done := map[string]time.Duration{}
				tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil || string(body) != text {
						t.Errorf("%s: body of %d bytes, %v; want %d", r.URL.Path, len(body), err, len(text))
					}
					if n, err := r.Body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
						t.Errorf("%s: read after the end: %d, %v", r.URL.Path, n, err)
					}
					time.Sleep(4 * time.Second)
					done[r.URL.Path] = time.Since(start) // one at a time
				})
				tt.send(t.Context(), "/slow", &slowBody{5 * time.Second, strings.NewReader(text)}, length)
				tt.send(t.Context(), "/first", strings.NewReader(text), length)
				tt.send(t.Context(), "/second", strings.NewReader(text), length)
				tt.wg.Wait()
				// The slow one has its body after 5 seconds, while the second one works
				for path, want := range map[string]time.Duration{"/first": 4 * time.Second, "/second": 8 * time.Second, "/slow": 12 * time.Second} {
					if done[path] != want {
						t.Errorf("%d bytes, %s was done after %v, want %v", len(text), path, done[path], want)
					}
				}
			})
		}
	}
}

// TestTurns_BrokenBody: the handler gets the error of a small body, after what
// came before it.
func TestTurns_BrokenBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tt := newTurnsTest(1, func(_ http.ResponseWriter, r *http.Request) {
			if body, err := io.ReadAll(r.Body); string(body) != "te" || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("body %q, error %v", body, err)
			}
		})
		tt.send(t.Context(), "/", io.MultiReader(strings.NewReader("te"), failingReader{io.ErrUnexpectedEOF}), 4)
	})
}

// TestTurns_LateBody: a request whose small body does not arrive in time is
// answered at once, and does not reach the handler. The log has the reason, and
// the answer does not.
func TestTurns_LateBody(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	handler := Turns(1, slog.New(slog.NewTextHandler(&logs, nil)))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached the handler")
	}))
	late := fmt.Errorf("read from 172.18.0.2: %w", os.ErrDeadlineExceeded)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/x", io.MultiReader(strings.NewReader("{"), failingReader{late})))
	if want := `{"error":"failed to read request body"}` + "\n"; w.Code != http.StatusBadRequest || w.Body.String() != want {
		t.Errorf("status %d, body %s; want 400, %s", w.Code, w.Body, want)
	}
	if got := logs.String(); !strings.Contains(got, "the request body did not arrive in time") || !strings.Contains(got, "172.18.0.2") {
		t.Errorf("log: %s", got)
	}

	logs.Reset()
	LogBodyError(httptest.NewRequest(http.MethodPut, "/x", nil), slog.New(slog.NewTextHandler(&logs, nil)), io.ErrUnexpectedEOF)
	if got := logs.String(); !strings.Contains(got, "could not read the request body") {
		t.Errorf("log for another reason: %s", got)
	}
}

// TestTurns_BodyWithoutTurn: the time is over, or the client gone, while the
// request waits for its place after a large body, or for a place among the large
// bodies. The handler gets the error, also if it reads again.
func TestTurns_BodyWithoutTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		large := func() io.Reader { return strings.NewReader(strings.Repeat("x", smallBody+1)) }
		tt := newTurnsTest(largeBodies, func(_ http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/long":
				time.Sleep(time.Minute)
				return
			case "/holds":
				_, _ = io.ReadAll(r.Body) // only its place among the large bodies is needed
				return
			}
			want := context.DeadlineExceeded
			if r.URL.Path == "/leaves" {
				want = context.Canceled
			}
			for range 2 {
				if _, err := io.ReadAll(r.Body); !errors.Is(err, want) {
					t.Errorf("%s: error %v, want %v", r.URL.Path, err, want)
				}
			}
		})
		logged := func(want int) {
			t.Helper()
			tt.wg.Wait()
			if n := strings.Count(tt.logs.String(), "too many requests at the same time"); n != want {
				t.Errorf("%d warnings, want %d: %s", n, want, &tt.logs)
			}
		}
		ctx, leave := context.WithCancel(t.Context())
		tt.send(t.Context(), "/body", &slowBody{time.Second, large()}, smallBody+1)
		tt.send(ctx, "/leaves", &slowBody{time.Second, large()}, smallBody+1)
		for range largeBodies {
			tt.send(t.Context(), "/long", nil, 0)
		}
		time.Sleep(2 * time.Second)
		leave()
		logged(1)

		for range largeBodies {
			tt.send(t.Context(), "/holds", &slowBody{40 * time.Second, large()}, smallBody+1)
		}
		tt.send(t.Context(), "/large", large(), smallBody+1)
		logged(2)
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
			tt.send(t.Context(), "/large", strings.NewReader(strings.Repeat("x", smallBody+1)), length)
			tt.send(t.Context(), "/small", strings.NewReader("text"), min(length, 4))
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
