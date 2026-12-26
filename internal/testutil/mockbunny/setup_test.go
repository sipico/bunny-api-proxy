package mockbunny

import (
	"net/http"
	"testing"
)

// TestMain switches off the reuse of connections in the default transport,
// which the parallel tests share. httptest.Server.Close closes its idle
// connections, also one on which another test is just getting an answer
// without a body: that test failed with "http: CloseIdleConnections called".
func TestMain(m *testing.M) {
	http.DefaultTransport.(*http.Transport).DisableKeepAlives = true
	m.Run()
}
