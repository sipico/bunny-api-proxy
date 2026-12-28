package middleware

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// limitMemory sets the memory limit for a test, which must not be parallel.
func limitMemory(t *testing.T, limit int64) {
	before := debug.SetMemoryLimit(limit)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
}

// TestLargeAnswer: with little memory, one request at a time has answers above
// 1 MB, until its end. Others go on, and also this request with more answers.
func TestLargeAnswer(t *testing.T) {
	limitMemory(t, 100<<20)
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		start := time.Now()
		done := map[string]time.Duration{}
		tt := newTurnsTest(100, func(_ http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/small" {
				for range 3 { // zones of a list
					read, err := ReadAnswer(r.Context())
					if err != nil {
						t.Errorf("%s: read: %v", r.URL.Path, err)
						return
					}
					err = LargeAnswer(r.Context())
					read()
					if late := r.URL.Path == "/late"; late != errors.Is(err, ErrLargeAnswers) || !late && err != nil {
						t.Errorf("%s: %v", r.URL.Path, err)
					}
					if err != nil {
						break
					}
				}
				if r.URL.Path != "/late" {
					time.Sleep(20 * time.Second)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			done[r.URL.Path] = time.Since(start)
		})
		for _, path := range []string{"/first", "/second", "/late", "/small"} {
			tt.send(t.Context(), path, nil, 0)
		}
		tt.wg.Wait()
		for path, want := range map[string]time.Duration{"/small": 0, "/first": 20 * time.Second, "/second": 40 * time.Second, "/late": 30 * time.Second} {
			if done[path] != want {
				t.Errorf("%s was done after %v, want %v", path, done[path], want)
			}
		}
		// Nothing is left behind
		for range 3 {
			tt.send(t.Context(), "/again", nil, 0)
			tt.wg.Wait()
		}
		if since := time.Since(start); since != 100*time.Second {
			t.Errorf("three more after %v, want 1m40s", since)
		}
	})
}

// TestReadAnswer: with little memory, only some answers are read at the same time.
// They do not stop a request that already has large answers, because others can
// wait for that one.
func TestReadAnswer(t *testing.T) {
	limitMemory(t, 100<<20) // 12 answers
	synctest.Test(t, func(t *testing.T) {
		hasLarge := make(chan struct{})
		start := time.Now()
		tt := newTurnsTest(100, func(_ http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/large":
				var wg sync.WaitGroup
				wg.Go(func() { // waits for a place until the request has large answers
					time.Sleep(2 * time.Second)
					read, err := ReadAnswer(r.Context())
					if err != nil || time.Since(start) != 3*time.Second {
						t.Errorf("second answer of the same request after %v: %v", time.Since(start), err)
						return
					}
					read()
				})
				time.Sleep(3 * time.Second)
				if err := LargeAnswer(r.Context()); err != nil {
					t.Error(err)
				}
				close(hasLarge)
				wg.Wait()
			case "/reads":
				time.Sleep(time.Second)
				read, err := ReadAnswer(r.Context())
				if err != nil {
					t.Error(err)
					return
				}
				defer read()
				<-hasLarge
				if err := LargeAnswer(r.Context()); err != nil {
					t.Error(err)
				}
			case "/late", "/leaves":
				time.Sleep(2 * time.Second)
				want := ErrLargeAnswers
				if r.URL.Path == "/leaves" {
					want = context.Canceled
				}
				if _, err := ReadAnswer(r.Context()); !errors.Is(err, want) {
					t.Errorf("%s: %v, want %v", r.URL.Path, err, want)
				}
			case "/holds":
				read, err := ReadAnswer(r.Context())
				if err != nil {
					t.Error(err)
					return
				}
				defer read()
				time.Sleep(time.Minute)
			}
		})
		tt.send(t.Context(), "/large", nil, 0)
		for range 12 {
			tt.send(t.Context(), "/reads", nil, 0)
		}
		tt.wg.Wait()
		if since := time.Since(start); since != 3*time.Second {
			t.Errorf("done after %v, want 3s", since)
		}

		for range 12 {
			tt.send(t.Context(), "/holds", nil, 0)
		}
		ctx, leave := context.WithTimeoutCause(t.Context(), time.Hour, nil)
		tt.send(t.Context(), "/late", nil, 0)
		tt.send(ctx, "/leaves", nil, 0)
		time.Sleep(3 * time.Second)
		leave()
		tt.wg.Wait()
	})
}

// TestLargeAnswer_SameRequest: a request that reads several zones at the same time
// takes one place, and gives it back.
func TestLargeAnswer_SameRequest(t *testing.T) {
	limitMemory(t, 100<<20)
	working := 0
	tt := newTurnsTest(100, func(_ http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				read, err := ReadAnswer(r.Context())
				if err != nil {
					t.Error(err)
					return
				}
				defer read()
				if err := LargeAnswer(r.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		working++ // the race detector says if there are two
	})
	for range 100 {
		tt.wg.Go(func() { tt.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)) })
	}
	tt.wg.Wait()
	if working != 100 {
		t.Errorf("%d requests worked, want 100", working)
	}
}

// TestAnswers_WithoutTurn: calls that do not belong to a request do not wait.
func TestAnswers_WithoutTurn(t *testing.T) {
	t.Parallel()
	read, err := ReadAnswer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	read()
	if err := LargeAnswer(t.Context()); err != nil {
		t.Error(err)
	}
}

// TestAnswersAtOnce: how many fit in the memory limit.
func TestAnswersAtOnce(t *testing.T) {
	limitMemory(t, -1)
	for limit, want := range map[int64][2]int{math.MaxInt64: {640, 64}, 1 << 40: {131072, 64}, 400 << 20: {50, 5}, 200 << 20: {25, 2}, 100 << 20: {12, 1}, 1 << 20: {1, 1}} {
		before := debug.SetMemoryLimit(limit)
		reading, large := answersAtOnce()
		debug.SetMemoryLimit(before)
		if got := [2]int{cap(reading), cap(large)}; got != want {
			t.Errorf("limit %d: %v, want %v", limit, got, want)
		}
	}
}
