//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

// TestE2E_RecordOrder logs the order of the records in every answer that has
// them all (#568).
func TestE2E_RecordOrder(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	add := func(recordType int, name, value string) (record recordItem) {
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": recordType, "Name": name, "Value": value, "Ttl": 300})
		if status != http.StatusCreated {
			t.Logf("add %q: %d %s", name, status, answer)
			return
		}
		require.NoError(t, json.Unmarshal(answer, &record))
		return record
	}
	show := func(when string) {
		var single struct{ Records []recordItem }
		getJSON(t, env.AdminToken, fmt.Sprintf("/dnszone/%d", zone.ID), &single)
		var zones struct {
			Items []struct {
				ID      int64 `json:"Id"`
				Records []recordItem
			}
		}
		getJSON(t, env.AdminToken, "/dnszone", &zones)
		short := func(list []recordItem) (out []string) {
			for _, r := range list {
				out = append(out, fmt.Sprintf("%d %s %s", r.Type, r.Name, r.Value))
			}
			return out
		}
		t.Logf("%s, zone: %q", when, short(single.Records))
		for _, z := range zones.Items {
			if z.ID == zone.ID {
				t.Logf("%s, zone list: %q", when, short(z.Records))
			}
		}
		t.Logf("%s, record list: %q", when, short(getRecordPage(t, env.AdminToken, zone.ID, "").Items))
		resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/export", zone.ID), env.AdminToken, nil)
		defer resp.Body.Close()
		export, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		t.Logf("%s, export: %q", when, export)
	}

	// Around the name of the zone (1-r...), hyphens, underscores, dots, digits
	// and letters that are not ASCII.
	for _, name := range []string{
		"x", "@", "2", "1-s", "1-q", "10", "1", "0", "9", "1-r", "a2", "a10", "a1", "a",
		"cop", "coo", "co", "coop", "co-op", "co_op", "co.op", "co0p", "co--op", "co*op", "xa", "x_", "x-", "-x", "_x", "__x", "_-x", "_1", "_",
		"st", "ss", "\u00df", "f", "ez", "\u00e9", "e", "o", "nz", "\u00f1", "n", "*.x", "*", "*._x", "a-b", "ab", "a_b", "a.b", "a.c", "a-c", "ac",
	} {
		add(3, name, "v")
	}
	// Equal names. The values are not in the order of creation.
	first := add(0, "same", "192.0.2.2")
	add(0, "same", "192.0.2.3")
	add(0, "same", "192.0.2.1")
	add(1, "same", "2001:db8::1")
	add(0, "@", "192.0.2.9")
	add(0, "@", "192.0.2.8")
	show("new")

	status, answer := sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, first.ID), env.AdminToken,
		map[string]any{"Type": 0, "Name": "same", "Value": "192.0.2.7", "Ttl": 600, "Disabled": true})
	require.Less(t, status, 300, "%s", answer)
	show("after an update")
}
