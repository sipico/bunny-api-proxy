//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
	"github.com/stretchr/testify/require"
)

// TestE2E_TokenCleanup verifies that createScopedKey deletes its token when
// the test that called it ends, also when that test made several.
func TestE2E_TokenCleanup(t *testing.T) {
	env := testenv.Setup(t)
	zones := env.CreateTestZones(t, 2)

	tokens := map[string]int64{} // token to ID
	t.Run("test that creates tokens", func(t *testing.T) {
		for _, zone := range zones {
			token := createScopedKey(t, env.AdminToken, zone.ID)
			resp := proxyRequest(t, "GET", "/admin/api/whoami", token, nil)
			defer resp.Body.Close()
			var whoami struct {
				ID int64 `json:"token_id"`
			}
			require.Equal(t, http.StatusOK, resp.StatusCode, "new token should work")
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&whoami))
			tokens[token] = whoami.ID
		}
	})
	require.Len(t, tokens, 2, "each token should be unique")

	for token, id := range tokens {
		resp := proxyRequest(t, "GET", "/dnszone", token, nil)
		defer resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "token %d should not work after the clean-up", id)

		details := proxyRequest(t, "GET", fmt.Sprintf("/admin/api/tokens/%d", id), env.AdminToken, nil)
		defer details.Body.Close()
		require.Equal(t, http.StatusNotFound, details.StatusCode, "token %d should be deleted", id)
	}
}
