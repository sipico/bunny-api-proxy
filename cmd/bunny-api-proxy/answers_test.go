package main

import (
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
		for i := range 21 {
			wg.Go(func() {
				time.Sleep(time.Duration(i%2) * time.Second) // half of them has more time
				reader := []struct{ key, path string }{{p.admin, "/dnszone/1"}, {p.scoped, "/dnszone/1"}, {p.scoped, "/dnszone"}}[i%3]
				status, header, answer, err := p.doWithHeader(t, reader.key, http.MethodGet, reader.path, "")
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
		for _, reader := range []struct{ key, path string }{{p.admin, "/dnszone/1"}, {p.scoped, "/dnszone/1"}, {p.scoped, "/dnszone"}} {
			refused.Store(0)
			for range 2 {
				wg.Go(func() {
					if status, _, _, err := p.doWithHeader(t, reader.key, http.MethodGet, reader.path, ""); err == nil && status == http.StatusServiceUnavailable {
						refused.Add(1)
					}
				})
			}
			wg.Wait()
			if refused.Load() != 1 {
				t.Errorf("%s: %d of 2 refused because the other one has the only place, want 1", reader.path, refused.Load())
			}
		}
	})
}

// TestLargeAnswers_Retry: a list with a large zone tries another zone again. For
// that it gives up its turn, and must go on although all turns are meanwhile taken
// by requests that wait for the list.
func TestLargeAnswers_Retry(t *testing.T) {
	before := debug.SetMemoryLimit(100 << 20) // 100 turns
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	synctest.Test(t, func(t *testing.T) {
		var tries atomic.Int32
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case !strings.HasSuffix(r.URL.Path, "/2"):
				_, _ = io.WriteString(w, `{"New":"`+strings.Repeat("x", 1<<20)+`","Id":1}`)
			case tries.Add(1) == 1:
				time.Sleep(100 * time.Millisecond)
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_, _ = io.WriteString(w, `{"Id":2}`)
			}
		})
		two := p.storeToken(t, "two", 1, 2)
		get := func(key, path string) {
			start := time.Now()
			status, answer, err := p.do(t, key, http.MethodGet, path, "")
			if took := time.Since(start); err != nil || status != http.StatusOK || took > 5*time.Second {
				t.Errorf("%s: %d %.200s %v after %v", path, status, answer, err, took)
			}
		}
		var wg sync.WaitGroup
		wg.Go(func() { get(two, "/dnszone") })
		time.Sleep(50 * time.Millisecond)
		for range 110 {
			wg.Go(func() { get(p.admin, "/dnszone/1") })
		}
		wg.Wait()
		if tries.Load() != 2 {
			t.Errorf("%d tries for zone 2, want 2", tries.Load())
		}
	})
}

// TestBunnyTransport_Buffer: what the proxy keeps of an answer that waits.
func TestBunnyTransport_Buffer(t *testing.T) {
	t.Parallel()
	transport, ok := bunnyTransport().(*http.Transport)
	if !ok || transport.HTTP2 == nil || transport.HTTP2.MaxReceiveBufferPerStream != 256<<10 {
		t.Errorf("%+v, want 256 KB for each answer over HTTP/2", transport)
	}
}

// TestLargeAnswers_RecordChanges: with little memory, a scoped token can add,
// change, delete and search a record of a large zone while others wait for large zones.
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
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/records"):
				_, _ = io.WriteString(w, `{"Items":[`+record+`]}`)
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
			{http.MethodGet, "/dnszone/1/records?search=acme", "", http.StatusOK},
		} {
			if status, answer, err := p.do(t, p.scoped, r.method, r.path, r.body); err != nil || status != r.status {
				t.Errorf("%s %s: %d %s %v, want %d", r.method, r.path, status, answer, err, r.status)
			}
		}
		if waited := time.Since(changes); waited >= time.Second {
			t.Errorf("the requests waited %v for the large zones", waited)
		}
		wg.Wait()
	})
}
