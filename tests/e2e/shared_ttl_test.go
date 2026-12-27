//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

// TestE2E_SharedTTL: bunny.net keeps one TTL for the A and AAAA records with the
// same name (#571), so a token for A records also changes the TTL of an AAAA record,
// see the limits in docs/SECURITY.md. A TXT record has its own TTL. If this fails
// with the real API, bunny.net has changed it: then change the docs and
// internal/testutil/mockbunny/shared_ttl.go.
func TestE2E_SharedTTL(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)
	onlyA := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"A"})
	onlyTXT := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"TXT"})

	type record struct {
		ID    int64 `json:"Id"`
		Type  int
		TTL   int `json:"Ttl"`
		Value string
	}
	add := func(key string, recordType int, value string, ttl any) (added record) {
		status, answer := sendRecord(t, "PUT", records, key, map[string]any{"Type": recordType, "Name": "same", "Value": value, "Ttl": ttl})
		require.Equal(t, http.StatusCreated, status, "%s", answer)
		require.NoError(t, json.Unmarshal(answer, &added))
		return added
	}
	update := func(key string, r record, ttl any) {
		status, answer := sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, r.ID), key, map[string]any{"Type": r.Type, "Name": "same", "Value": r.Value, "Ttl": ttl})
		require.Less(t, status, 300, "%s", answer)
	}
	check := func(step string, aaaa, a, txt int) {
		var page struct{ Items []record }
		getJSON(t, env.AdminToken, records, &page)
		got := map[string]int{}
		for _, r := range page.Items {
			got[r.Value] = r.TTL
		}
		assert.Equal(t, map[string]int{"2001:db8::1": aaaa, "192.0.2.1": a, "text": txt}, got, step)
	}

	add(env.AdminToken, 1, "2001:db8::1", 300)
	a := add(onlyA, 0, "192.0.2.1", 600)
	assert.Equal(t, 300, a.TTL, "the answer has the TTL of the AAAA record")
	txt := add(onlyTXT, 3, "text", 900)
	check("new", 300, 300, 900)
	update(onlyTXT, txt, 1200)
	check("update of the TXT record", 300, 300, 1200)
	update(onlyA, a, 1800)
	check("update of the A record", 1800, 1800, 1200)
	update(onlyA, a, nil)
	check("update of the A record without a TTL", 1800, 1800, 1200)

	// A record without a TTL has 0. That is shared too.
	zero := map[string]any{"Type": 0, "Name": "zero", "Value": "192.0.2.1"}
	for _, ttl := range []any{nil, 600} {
		zero["Ttl"] = ttl
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, zero)
		require.Equal(t, http.StatusCreated, status, "%s", answer)
		var added record
		require.NoError(t, json.Unmarshal(answer, &added))
		assert.Equal(t, 0, added.TTL, "sent TTL %v", ttl)
		zero["Value"] = "192.0.2.2"
	}
}
