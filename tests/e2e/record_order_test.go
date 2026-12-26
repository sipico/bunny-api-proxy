//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

// recordNamesOf returns the type and name of the records, in their order.
func recordNamesOf(records []recordItem) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, fmt.Sprintf("%d %s", r.Type, r.Name))
	}
	return out
}

// recordsInZones returns the records of a zone as in GET /dnszone/{id} and as in
// GET /dnszone.
func recordsInZones(t *testing.T, key string, zoneID int64) (single, inList []recordItem) {
	t.Helper()
	var zone struct{ Records []recordItem }
	getJSON(t, key, fmt.Sprintf("/dnszone/%d", zoneID), &zone)
	var zones struct {
		Items []struct {
			ID      int64 `json:"Id"`
			Records []recordItem
		}
	}
	getJSON(t, key, "/dnszone", &zones)
	for _, z := range zones.Items {
		if z.ID == zoneID {
			inList = z.Records
		}
	}
	return zone.Records, inList
}

// TestE2E_RecordOrder: the zone, the record list and the export each have their
// own order (#568). The proxy passes it on. If this fails with the real API,
// bunny.net has changed it: then change internal/testutil/mockbunny/order.go.
func TestE2E_RecordOrder(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	var export strings.Builder
	add := func(recordType int, name, value string) (record recordItem) {
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": recordType, "Name": name, "Value": value, "Ttl": 300})
		require.Equal(t, http.StatusCreated, status, "add %q: %s", name, answer)
		require.NoError(t, json.Unmarshal(answer, &record))
		name = strings.TrimPrefix(strings.TrimPrefix(name, "@")+"."+zone.Domain+".", ".")
		if recordType == 3 {
			fmt.Fprintf(&export, "%s\tIN\t5m\tTXT\t\"%s\"\t\r\n", strings.NewReplacer("é", "?", "ß", "?").Replace(name), value)
		} else {
			fmt.Fprintf(&export, "%s\tIN\t5m\tA\t%s\t\r\n", name, value)
		}
		return record
	}
	// The domain is 1-<id>..., so 1-0 and 1-zz are around the name of the zone itself.
	export.WriteString(";TXT records\r\n")
	for _, name := range []string{"1-zz", "@", "1-0", "10", "1", "a2", "a10", "a_b", "a-c", "ac", "a.b", "a-b", "ab", "a", "a-b-c", "a-bc", "ab-c", "abc",
		"é-z", "éz", "e-z", "ez", "é", "e", "ß", "ss", "_x", "*.x", "*", "*._x"} {
		add(3, name, "v")
	}
	export.WriteString("\r\n;A records\r\n")
	first := add(0, "same", "192.0.2.2") // equal names keep the order of creation
	add(0, "same", "192.0.2.3")
	add(0, "same", "192.0.2.1")
	export.WriteString("\r\n")

	// An update changes no order, and a disabled record stays in the export.
	status, answer := sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, first.ID), env.AdminToken,
		map[string]any{"Type": 0, "Name": "same", "Value": "192.0.2.9", "Ttl": 300, "Disabled": true})
	require.Less(t, status, 300, "%s", answer)
	wantExport := strings.Replace(export.String(), "192.0.2.2", "192.0.2.9", 1)

	wantZone := []string{"0 same", "0 same", "0 same", "3 *._x", "3 *", "3 *.x", "3 _x", "3 1", "3 10", "3 1-0", "3 ", "3 1-zz",
		"3 a", "3 a.b", "3 a_b", "3 a10", "3 a2", "3 ab", "3 a-b", "3 abc", "3 ab-c", "3 a-bc", "3 a-b-c", "3 ac", "3 a-c",
		"3 e", "3 é", "3 ez", "3 e-z", "3 éz", "3 é-z", "3 ß", "3 ss"}
	wantList := []string{"0 same", "0 same", "0 same", "3 *", "3 *.x", "3 *._x", "3 1-0", "3 ", "3 1-zz", "3 1", "3 10",
		"3 a-b-c", "3 a-b", "3 a-bc", "3 a-c", "3 a", "3 a.b", "3 a10", "3 a2", "3 ab-c", "3 ab", "3 abc", "3 ac", "3 a_b",
		"3 é-z", "3 e-z", "3 é", "3 e", "3 éz", "3 ez", "3 ß", "3 ss", "3 _x"}
	single, inList := recordsInZones(t, env.AdminToken, zone.ID)
	list := getRecordPage(t, env.AdminToken, zone.ID, "").Items
	assert.Equal(t, wantZone, recordNamesOf(single), "zone")
	assert.Equal(t, wantZone, recordNamesOf(inList), "zone list")
	assert.Equal(t, wantList, recordNamesOf(list), "record list")
	for _, answer := range [][]recordItem{single, inList, list} {
		if assert.GreaterOrEqual(t, len(answer), 3) {
			assert.Equal(t, []string{"192.0.2.9", "192.0.2.3", "192.0.2.1"}, []string{answer[0].Value, answer[1].Value, answer[2].Value}, "equal names")
		}
	}

	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/export", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()
	exported, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, wantExport, string(exported), "export")
}
