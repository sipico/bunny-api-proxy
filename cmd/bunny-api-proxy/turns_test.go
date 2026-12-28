package main

import (
	"context"
	"io"
	"net/http"
	"runtime/debug"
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
// turn after a slow body, small or large, gets 503. bunny.net does not get it.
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
		slow := func(spaces int) io.Reader {
			return &hookBody{Reader: strings.NewReader(recordBody + strings.Repeat(" ", spaces)), hook: func() { time.Sleep(10 * time.Second) }}
		}
		wg.Go(func() { check("scoped token, slow body", p.scoped, slow(0)) })
		wg.Go(func() { check("scoped token, slow large body", p.scoped, slow(5000)) })
		wg.Go(func() { check("admin token, slow body", p.admin, slow(0)) })
		wg.Go(func() { check("admin token, slow large body", p.admin, slow(5000)) })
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

// TestTurns_Change: a change that has waited for its turn longer than the server
// waits for a body is made, once. If its client leaves the queue, it is not made.
func TestTurns_Change(t *testing.T) {
	for name, spaces := range map[string]int{"small body": 0, "large body": 5000} {
		t.Run(name, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				var changes atomic.Int32
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						time.Sleep(20 * time.Second)
						_, _ = io.WriteString(w, `{"Id":1}`)
						return
					}
					changes.Add(1)
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"Id":5,"Type":3}`)
				})
				var wg sync.WaitGroup
				p.fill(t, &wg, http.StatusOK)
				body := recordBody + strings.Repeat(" ", spaces)
				wg.Go(func() {
					if status, answer, err := p.do(t, p.scoped, http.MethodPut, "/dnszone/1/records", body); err != nil || status != http.StatusCreated {
						t.Errorf("change: %d %s %v", status, answer, err)
					}
				})
				if spaces == 0 { // the server does not notice it earlier with a large body
					ctx, leave := context.WithTimeout(t.Context(), 5*time.Second)
					defer leave()
					req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://proxy.example/dnszone/1/records", strings.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("AccessKey", p.admin)
					if resp, err := p.client.Do(req); err == nil {
						_ = resp.Body.Close()
						t.Errorf("client that leaves: status %d", resp.StatusCode)
					}
				}
				wg.Wait()
				if changes.Load() != 1 {
					t.Errorf("bunny.net got %d changes, want 1", changes.Load())
				}
			})
			if n := strings.Count(logs(), `"status":499`); n != 1 && spaces == 0 {
				t.Errorf("%d requests with status 499 in the log, want 1", n)
			}
		})
	}
}

// TestLargeAnswers: with little memory, one request at a time has a zone above
// 1 MB. The others wait, or get 503 if their time is over, and small requests go
// on.
func TestLargeAnswers(t *testing.T) {
	before := debug.SetMemoryLimit(100 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/2") {
				_, _ = io.WriteString(w, `{"Id":2}`)
				return
			}
			_, _ = io.WriteString(w, `{"New":"`+strings.Repeat("x", 1<<20))
			_ = http.NewResponseController(w).Flush()
			select {
			case <-time.After(time.Until(start.Add(28 * time.Second))):
				_, _ = io.WriteString(w, `","Id":1}`)
			case <-r.Context().Done():
			}
		})
		var wg sync.WaitGroup
		var refused atomic.Int32
		for i := range 20 {
			wg.Go(func() {
				time.Sleep(time.Duration(i%2) * time.Second) // half of them has more time
				status, header, answer, err := p.doWithHeader(t, p.admin, http.MethodGet, "/dnszone/1", "")
				switch {
				case err == nil && status == http.StatusOK:
				case err == nil && status == http.StatusServiceUnavailable && header.Get("Retry-After") == "10" &&
					strings.Contains(answer, "Too many requests for large zones at the same time. Nothing was changed."):
					refused.Add(1)
				default:
					t.Errorf("large zone: %d %.200s %v", status, answer, err)
				}
			})
		}
		time.Sleep(5 * time.Second)
		before := time.Now()
		if status, answer, err := p.do(t, p.admin, http.MethodGet, "/dnszone/2", ""); err != nil || status != http.StatusOK || time.Since(before) >= time.Second {
			t.Errorf("small zone: %d %s %v after %v", status, answer, err, time.Since(before))
		}
		wg.Wait()
		if refused.Load() != 0 {
			t.Errorf("%d requests refused, although the first one was done in time", refused.Load())
		}

		start = time.Now().Add(time.Hour) // the zone never comes
		status, _, _, err := p.doWithHeader(t, p.admin, http.MethodGet, "/dnszone/1", "")
		if err != nil || status != http.StatusGatewayTimeout {
			t.Errorf("without the end of the zone: %d %v", status, err)
		}
		for range 2 {
			wg.Go(func() {
				if status, _, _, err := p.doWithHeader(t, p.admin, http.MethodGet, "/dnszone/1", ""); err == nil && status == http.StatusServiceUnavailable {
					refused.Add(1)
				}
			})
		}
		wg.Wait()
		if refused.Load() != 1 {
			t.Errorf("%d of 2 refused because the other one has the only place, want 1", refused.Load())
		}
	})
}

// TestLargeAnswers_RecordChanges: with little memory, a scoped token can add,
// change and delete a record of a large zone while others wait for large zones.
// The proxy reads the zone for that, but keeps almost nothing of it.
func TestLargeAnswers_RecordChanges(t *testing.T) {
	before := debug.SetMemoryLimit(100 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	synctest.Test(t, func(t *testing.T) {
		const record = `{"Id":10,"Type":3,"Name":"_acme-challenge","Value":"old","Ttl":300}`
		start := time.Now()
		zone := `{"Id":1,"Domain":"example.com","Records":[` + strings.Repeat(`{"Id":9,"Type":3,"Name":"x","Value":"`+strings.Repeat("x", 1000)+`"},`, 2000) + record + `]}`
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPut:
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, record)
			case r.Method != http.MethodGet:
				w.WriteHeader(http.StatusNoContent)
			case time.Since(start) < time.Second: // for the others: does not end
				_, _ = io.WriteString(w, zone[:len(zone)-1])
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			default:
				_, _ = io.WriteString(w, zone)
			}
		})
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { _, _, _ = p.do(t, p.admin, http.MethodGet, "/dnszone/1", "") })
		}
		time.Sleep(time.Second)
		changes := time.Now()
		for _, r := range []struct {
			method, path, body string
			status             int
		}{
			{http.MethodPut, "/dnszone/1/records", recordBody, http.StatusCreated},
			{http.MethodPost, "/dnszone/1/records/10", `{"Value":"new"}`, http.StatusNoContent},
			{http.MethodDelete, "/dnszone/1/records/10", "", http.StatusNoContent},
		} {
			if status, answer, err := p.do(t, p.scoped, r.method, r.path, r.body); err != nil || status != r.status {
				t.Errorf("%s %s: %d %s %v, want %d", r.method, r.path, status, answer, err, r.status)
			}
		}
		if waited := time.Since(changes); waited >= time.Second {
			t.Errorf("the changes waited %v for the large zones", waited)
		}
		wg.Wait()
	})
}
