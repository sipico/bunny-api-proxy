//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

// TestE2E_Measure_ErrorMessages prints what bunny.net answers when a new
// record has the same name as an existing record of another type. It only
// measures and is not meant to be merged.
func TestE2E_Measure_ErrorMessages(t *testing.T) {
	env := testenv.Setup(t)
	resp := proxyRequest(t, "GET", "/dnszone?page=1&perPage=1000", env.AdminToken, nil)
	all, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	t.Logf("MEASURE all zones before the test: %d %s", resp.StatusCode, all)

	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)
	existing := map[string]map[string]any{
		"A":     {"Type": 0, "Value": "192.0.2.77"},
		"AAAA":  {"Type": 1, "Value": "2001:db8::77"},
		"CNAME": {"Type": 2, "Value": "existing-cname.example.net"},
		"TXT":   {"Type": 3, "Value": "existing-txt"},
		"MX":    {"Type": 4, "Value": "existing-mx.example.net", "Priority": 77},
		"SRV":   {"Type": 8, "Value": "existing-srv.example.net", "Priority": 7, "Weight": 7, "Port": 777},
		"CAA":   {"Type": 9, "Value": "existing-caa.example.net", "Flags": 0, "Tag": "issue"},
		"NS":    {"Type": 12, "Value": "existing-ns.example.net"},
	}
	added := map[string]map[string]any{
		"A":     {"Type": 0, "Value": "192.0.2.1"},
		"CNAME": {"Type": 2, "Value": "new.example.com"},
		"TXT":   {"Type": 3, "Value": "new"},
		"NS":    {"Type": 12, "Value": "new-ns.example.com"},
	}
	send := func(key, name string, fields map[string]any) (int, []byte) {
		body := map[string]any{"Name": name, "Ttl": 300}
		for k, v := range fields {
			body[k] = v
		}
		return sendRecord(t, "PUT", records, key, body)
	}
	for newType, fields := range added {
		key := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{newType})
		for oldType, old := range existing {
			if oldType == newType {
				continue
			}
			name := fmt.Sprintf("n%s-%s", newType, oldType)
			if oldType == "SRV" {
				name = "_x._tcp." + name
			}
			status, answer := send(env.AdminToken, name, old)
			if status != 201 {
				t.Logf("MEASURE setup of %s refused: %d %s", oldType, status, answer)
				continue
			}
			status, answer = send(key, name, fields)
			t.Logf("MEASURE %s next to %s: %d %s", newType, oldType, status, answer)
			if oldType == "NS" || oldType == "CNAME" {
				status, answer = send(key, "below."+name, fields)
				t.Logf("MEASURE %s below %s: %d %s", newType, oldType, status, answer)
			}
		}
	}
	// The zone itself.
	if status, answer := send(env.AdminToken, "@", existing["MX"]); status != 201 {
		t.Logf("MEASURE setup of MX for the zone refused: %d %s", status, answer)
	}
	key := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"CNAME"})
	status, answer := send(key, "@", added["CNAME"])
	t.Logf("MEASURE CNAME for the zone next to MX: %d %s", status, answer)
}
