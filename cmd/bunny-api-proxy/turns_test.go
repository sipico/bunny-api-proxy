package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// proxyTurns is how many requests the DNS API works on at the same time, as
// docs/API.md says.
const proxyTurns = 256

// fill starts as many reads of zone 1 as may work at the same time. The fake
// bunny.net must be slow with them.
func (p *timeoutProxy) fill(t *testing.T, wg *sync.WaitGroup, want int) {
	t.Helper()
	for range proxyTurns {
		wg.Go(func() {
			if status, answer, err := p.do(t, p.scoped, http.MethodGet, "/dnszone/1", ""); err != nil || status != want {
				t.Errorf("a request that fills the proxy: %d %s %v, want %d", status, answer, err, want)
			}
		})
	}
	synctest.Wait()
}

// TestTurns_TokenCheckedAfterTheWait: a token that is deleted while its request
// waits for its turn is refused, and bunny.net is not asked. The health checks
// and the admin API do not wait.
func TestTurns_TokenCheckedAfterTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			time.Sleep(10 * time.Second)
			_, _ = io.WriteString(w, `{"Id":1}`)
		})
		second := p.createToken(t, p.admin, `{"name":"second","is_admin":true}`) // ID 3
		start := time.Now()
		var wg sync.WaitGroup
		p.fill(t, &wg, http.StatusOK)
		if calls.Load() != proxyTurns {
			t.Fatalf("bunny.net has %d requests, want %d", calls.Load(), proxyTurns)
		}

		wg.Go(func() {
			status, answer, err := p.do(t, second, http.MethodDelete, "/dnszone/1", "")
			if waited := time.Since(start); err != nil || status != http.StatusUnauthorized || waited != 10*time.Second {
				t.Errorf("deleted token: %d %s %v after %v, want 401 after 10s", status, answer, err, waited)
			}
		})
		synctest.Wait()
		for _, r := range []struct {
			method, path string
			status       int
		}{
			{http.MethodGet, "/health", http.StatusOK},
			{http.MethodGet, "/ready", http.StatusOK},
			{http.MethodDelete, "/admin/api/tokens/3", http.StatusNoContent},
		} {
			if status, answer, err := p.do(t, p.admin, r.method, r.path, ""); err != nil || status != r.status {
				t.Errorf("%s %s: %d %s %v", r.method, r.path, status, answer, err)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("health checks and admin API waited for %v", waited)
		}
		wg.Wait()
		if calls.Load() != proxyTurns {
			t.Errorf("bunny.net has %d requests, want %d", calls.Load(), proxyTurns)
		}
	})
}

// TestTurns_NoTimeLeft: a request whose 30 seconds end while it waits for its
// turn after a slow body gets 503. bunny.net does not get it.
func TestTurns_NoTimeLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var changes atomic.Int32
		p := newTimeoutProxy(t, "error", func(_ http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				changes.Add(1)
			}
			<-r.Context().Done()
		})
		const text = `{"error":"The request took too long. Nothing was changed. Try again later."}` + "\n"
		check := func(name, key string, body io.Reader) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://proxy.example/dnszone/1/records", body)
			if err != nil {
				t.Error(err)
				return
			}
			req.Header.Set("AccessKey", key)
			resp, err := p.client.Do(req)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			defer resp.Body.Close()
			answer, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusServiceUnavailable || string(answer) != text || resp.Header.Get("Retry-After") != "10" {
				t.Errorf("%s: %d %s %v", name, resp.StatusCode, answer, err)
			}
		}
		var wg sync.WaitGroup
		slow := func() io.Reader {
			return &hookBody{Reader: strings.NewReader(recordBody), hook: func() { time.Sleep(10 * time.Second) }}
		}
		wg.Go(func() { check("scoped token, slow body", p.scoped, slow()) })
		wg.Go(func() { check("admin token, slow body", p.admin, slow()) })
		time.Sleep(time.Second)
		p.fill(t, &wg, http.StatusGatewayTimeout)
		wg.Wait()
		if changes.Load() != 0 {
			t.Errorf("bunny.net got %d changes", changes.Load())
		}
	})
}

// TestTurns_FailingZone: requests that wait before they try bunny.net again leave
// their place to others.
func TestTurns_FailingZone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/1") {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"Id":2}`)
		})
		var wg sync.WaitGroup
		p.fill(t, &wg, http.StatusBadGateway)
		start := time.Now()
		status, answer, err := p.do(t, p.admin, http.MethodGet, "/dnszone/2", "")
		if waited := time.Since(start); err != nil || status != http.StatusOK || waited != 0 {
			t.Errorf("another zone: %d %s %v after %v", status, answer, err, waited)
		}
		wg.Wait()
	})
}
