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
	add := func(recordType int, name, value string) {
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": recordType, "Name": name, "Value": value, "Ttl": 300})
		require.Equal(t, http.StatusCreated, status, "add %q: %s", name, answer)
		name = strings.TrimPrefix(strings.TrimPrefix(name, "@")+"."+zone.Domain+".", ".")
		if recordType == 3 {
			fmt.Fprintf(&export, "%s\tIN\t5m\tTXT\t\"%s\"\t\r\n", strings.ReplaceAll(name, "\u00e9", "?"), value)
		} else {
			fmt.Fprintf(&export, "%s\tIN\t5m\tA\t%s\t\r\n", name, value)
		}
	}
	// The zone is 1-r..., so 1-q and 1-s are around its own name.
	export.WriteString(";TXT records\r\n")
	for _, name := range []string{"1-s", "@", "1-q", "10", "1", "a2", "a10", "a_b", "a-c", "ac", "a.b", "a-b", "ab", "a", "ez", "\u00e9", "e", "_x", "*.x", "*", "*._x"} {
		add(3, name, "v")
	}
	export.WriteString("\r\n;A records\r\n")
	for _, value := range []string{"192.0.2.2", "192.0.2.3", "192.0.2.1"} { // equal names keep the order of creation
		add(0, "same", value)
	}
	export.WriteString("\r\n")

	wantZone := []string{"0 same", "0 same", "0 same", "3 *._x", "3 *", "3 *.x", "3 _x", "3 1", "3 10", "3 1-q", "3 ", "3 1-s",
		"3 a", "3 a.b", "3 a_b", "3 a10", "3 a2", "3 ab", "3 a-b", "3 ac", "3 a-c", "3 e", "3 \u00e9", "3 ez"}
	wantList := []string{"0 same", "0 same", "0 same", "3 *", "3 *.x", "3 *._x", "3 1-q", "3 ", "3 1-s", "3 1", "3 10",
		"3 a-b", "3 a-c", "3 a", "3 a.b", "3 a10", "3 a2", "3 ab", "3 ac", "3 a_b", "3 \u00e9", "3 e", "3 ez", "3 _x"}
	single, inList := recordsInZones(t, env.AdminToken, zone.ID)
	list := getRecordPage(t, env.AdminToken, zone.ID, "").Items
	assert.Equal(t, wantZone, recordNamesOf(single), "zone")
	assert.Equal(t, wantZone, recordNamesOf(inList), "zone list")
	assert.Equal(t, wantList, recordNamesOf(list), "record list")
	for _, answer := range [][]recordItem{single, inList, list} {
		if assert.GreaterOrEqual(t, len(answer), 3) {
			assert.Equal(t, []string{"192.0.2.2", "192.0.2.3", "192.0.2.1"}, []string{answer[0].Value, answer[1].Value, answer[2].Value}, "equal names")
		}
	}

	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/export", zone.ID), env.AdminToken, nil)
	defer resp.Body.Close()
	exported, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, export.String(), string(exported), "export")
}

// TestE2E_RecordOrder_Measure only logs what is not known yet.
func TestE2E_RecordOrder_Measure(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)
	add := func(recordType int, name, value string) (record recordItem) {
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": recordType, "Name": name, "Value": value, "Ttl": 300})
		require.Equal(t, http.StatusCreated, status, "add %q: %s", name, answer)
		require.NoError(t, json.Unmarshal(answer, &record))
		return record
	}
	// The same names in opposite orders of creation: is that what counts?
	names := []string{"co--op", "co-op", "coop", "a-bc", "ab-c", "abc", "abc-d", "ab-cd", "a-b-c", "e-z", "\u00e9z", "ez", "\u00e9-z", "ss", "\u00df", "x-", "x.a-b", "x-a.b"}
	for i, name := range names {
		add(3, name, "v")
		add(0, names[len(names)-1-i], "192.0.2.1")
	}
	single, _ := recordsInZones(t, env.AdminToken, zone.ID)
	t.Logf("MEASURE zone: %q", recordNamesOf(single))
	t.Logf("MEASURE record list: %q", recordNamesOf(getRecordPage(t, env.AdminToken, zone.ID, "").Items))

	status, answer := sendRecord(t, "POST", fmt.Sprintf("/dnszone/%d", zone.ID), env.AdminToken, map[string]any{"LoggingEnabled": false})
	var updated struct{ Records []recordItem }
	assert.NoError(t, json.Unmarshal(answer, &updated))
	t.Logf("MEASURE update of the zone: %d %q", status, recordNamesOf(updated.Records))

	// Does the TTL of a record count for all records with its name?
	first := add(0, "ttl", "192.0.2.1")
	add(0, "ttl", "192.0.2.2")
	add(1, "ttl", "2001:db8::1")
	status, answer = sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, first.ID), env.AdminToken, map[string]any{"Type": 0, "Name": "ttl", "Value": "192.0.2.1", "Ttl": 600})
	t.Logf("MEASURE update of the TTL: %d %s", status, answer)
	add(3, "ttl", "new with 300")
	for _, path := range []string{records + "?search=ttl", fmt.Sprintf("/dnszone/%d", zone.ID)} {
		var got struct {
			Items, Records []struct {
				Type, TTL   int
				Name, Value string
			}
		}
		getJSON(t, env.AdminToken, path, &got)
		for _, r := range append(got.Items, got.Records...) {
			if r.Name == "ttl" {
				t.Logf("MEASURE TTL in %s: %+v", path, r)
			}
		}
	}
}
