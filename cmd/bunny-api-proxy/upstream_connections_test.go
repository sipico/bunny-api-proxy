package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/config"
)

// TestUpstreamConnections_Reused sends several rounds of simultaneous calls to
// a fake bunny.net. The first round needs a connection per call, the next ones
// must use the same connections again (issue #586).
func TestUpstreamConnections_Reused(t *testing.T) {
	const calls, rounds = 40, 3

	var opened atomic.Int64
	var mu sync.Mutex
	waiting, all := 0, make(chan struct{})
	bunnyNet := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Answer only when all calls of the round are here, each on its own
		// connection.
		mu.Lock()
		round := all
		if waiting++; waiting == calls {
			close(all)
			waiting, all = 0, make(chan struct{})
		}
		mu.Unlock()
		select {
		case <-round:
			_, _ = fmt.Fprint(w, `{"Id":1,"Domain":"example.com","Records":[]}`)
		case <-time.After(10 * time.Second):
			http.Error(w, "the other calls did not come", http.StatusBadRequest)
		}
	}))
	bunnyNet.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	bunnyNet.Start()
	t.Cleanup(bunnyNet.Close)

	components, err := initializeComponents(&config.Config{
		LogLevel:     "error",
		DatabasePath: filepath.Join(t.TempDir(), "proxy.db"),
		BunnyAPIURL:  bunnyNet.URL,
		BunnyAPIKey:  "connections-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = components.store.Close() })

	for round := range rounds {
		var wg sync.WaitGroup
		for range calls {
			wg.Go(func() {
				if _, err := components.bunnyClient.GetZone(t.Context(), 1); err != nil {
					t.Errorf("round %d: %v", round+1, err)
				}
			})
		}
		wg.Wait()
	}
	if got := opened.Load(); got != calls {
		t.Errorf("%d connections for %d rounds of %d calls at once, want %d", got, rounds, calls, calls)
	}
}
