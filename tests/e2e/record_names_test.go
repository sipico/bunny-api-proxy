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

// sendRecord adds or updates a record and returns the status and the answer.
func sendRecord(t *testing.T, method, path, key string, body map[string]any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	resp := proxyRequest(t, method, path, key, raw)
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, answer
}

// TestE2E_RecordNames_Stored: under which name bunny.net stores a new record,
// and that an update never changes the name, although it is answered as a
// success and changes the value. An admin sends the names, because the proxy
// sends them as they are.
//
// If this fails, bunny.net has changed what it does. Then change recordName in
// internal/testutil/mockbunny and docs/API.md, and check above all the names
// with allowed: a token with a limit to names may send them, so bunny.net must
// store them as they are.
func TestE2E_RecordNames_Stored(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": 3, "Name": "update-me", "Value": "first", "Ttl": 300})
	require.Equal(t, http.StatusCreated, status, "%s", answer)
	var update recordItem
	require.NoError(t, json.Unmarshal(answer, &update))

	added := map[int64]string{} // record ID to the name it must have
	for i, tc := range []struct {
		name, stored string // stored "refused": 400
		allowed      bool   // a token with a limit to names may send it, and bunny.net stores it; false if refused
	}{
		{"plain", "plain", true}, {"_under.score", "_under.score", true}, {"a.b.c", "a.b.c", true},
		{"Upper-CASE", "upper-case", true}, // the same name for DNS and for the proxy
		{"*", "*", true}, {"*.wild", "*.wild", true}, {"xn--bcher-kva", "xn--bcher-kva", true}, {"@", "", true},
		{"full." + zone.Domain, "full", false}, {"dot.", "dot", false}, {"full-dot." + zone.Domain + ".", "full-dot", false},
		{"full-UPPER." + strings.ToUpper(zone.Domain), "full-upper", false}, {zone.Domain, "", false},
		{" space ", "space", false}, {"in side", "inside", false}, {"b\u00fccher", "b\u00fccher", false},
		{"mid.*.star", "mid.*.star", false}, {"a..b", "refused", false},
		// A part may not be only "_", or start with "-" after any "_" (#570).
		{"-x", "refused", false}, {"_", "refused", false}, {"_-x", "refused", false}, {"-", "refused", false}, {"__", "refused", false},
		{"__-x", "refused", false}, {"a.-b", "refused", false}, {"a._", "refused", false}, {"a._-b", "refused", false},
		{"-a.b", "refused", false}, {"_.a", "refused", false},
		// The same with spaces, which are removed before that check, and with the name of the zone.
		{" -x", "refused", false}, {"_ ", "refused", false}, {"-x." + zone.Domain, "refused", false}, {"_." + zone.Domain + ".", "refused", false},
		{"x-", "x-", true}, {"x_", "x_", true}, {"x-_", "x-_", true}, {"__x", "__x", true}, {"a.b-", "a.b-", true}, {"a-.b", "a-.b", true},
		{"*-x", "*-x", false}, {"_*", "_*", false},
	} {
		if tc.allowed {
			require.True(t, strings.EqualFold(strings.TrimPrefix(tc.name, "@"), tc.stored), "%q: the proxy must refuse this name", tc.name)
		}
		body := map[string]any{"Type": 3, "Name": tc.name, "Value": "new", "Ttl": 300}
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, body)
		t.Logf("add %q: %d %s", tc.name, status, answer)
		if tc.stored == "refused" {
			assert.Equal(t, http.StatusBadRequest, status, "add %q", tc.name)
			assert.Contains(t, string(answer), "The domain name is not valid", "add %q", tc.name)
		} else if assert.Equal(t, http.StatusCreated, status, "add %q", tc.name) {
			var record recordItem
			require.NoError(t, json.Unmarshal(answer, &record))
			assert.Equal(t, tc.stored, record.Name, "add %q, in the answer", tc.name)
			added[record.ID] = tc.stored
		}

		// The new value shows that the list already has the update in it.
		value := fmt.Sprintf("update %d", i)
		status, answer = sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, update.ID), env.AdminToken,
			map[string]any{"Type": 3, "Name": tc.name, "Value": value, "Ttl": 300})
		assert.Less(t, status, 300, "update with %q: %s", tc.name, answer)
		var now recordItem
		for _, r := range getRecordPage(t, env.AdminToken, zone.ID, "").Items {
			if r.ID == update.ID {
				now = r
			}
		}
		t.Logf("update with %q: %d, now %+v", tc.name, status, now)
		assert.Equal(t, value, now.Value, "update with %q changes the value", tc.name)
		assert.Equal(t, "update-me", now.Name, "update with %q does not change the name", tc.name)
	}

	// The type of the record makes no difference.
	for recordType, value := range map[int]string{0: "192.0.2.1", 2: "example.com", 4: "example.com"} {
		status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": recordType, "Name": "_-x", "Value": value, "Ttl": 300})
		assert.Equal(t, http.StatusBadRequest, status, "type %d: %s", recordType, answer)
		assert.Contains(t, string(answer), "The domain name is not valid", "type %d", recordType)
	}

	listed := map[int64]string{}
	for _, r := range getRecordPage(t, env.AdminToken, zone.ID, "").Items {
		if r.ID != update.ID {
			listed[r.ID] = r.Name
		}
	}
	assert.Equal(t, added, listed, "the names in the list")
}

// TestE2E_RecordNames_Limit: a token for ACME challenges can add and delete
// them, and can neither see, change nor delete another TXT record.
func TestE2E_RecordNames_Limit(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)
	record := func(id int64) string { return fmt.Sprintf("%s/%d", records, id) }

	status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": 3, "Name": "_dmarc", "Value": "v=DMARC1; p=none", "Ttl": 300})
	require.Equal(t, http.StatusCreated, status, "%s", answer)
	var dmarc recordItem
	require.NoError(t, json.Unmarshal(answer, &dmarc))

	status, answer = sendRecord(t, "POST", "/admin/api/tokens", env.AdminToken, map[string]any{
		"name": "e2e-names", "zones": []int64{zone.ID}, "record_types": []string{"TXT"},
		"actions":      []string{"list_records", "add_record", "update_record", "delete_record"},
		"record_names": []string{"_acme-challenge", "_acme-challenge.*"},
	})
	require.Equal(t, http.StatusCreated, status, "%s", answer)
	var token struct {
		ID    int64
		Token string
	}
	require.NoError(t, json.Unmarshal(answer, &token))
	t.Cleanup(func() { deleteTokenViaAdmin(t, env.AdminToken, token.ID) })

	challenge := func(name string) map[string]any {
		return map[string]any{"Type": 3, "Name": name, "Value": "challenge", "Ttl": 300}
	}
	own := make([]recordItem, 0, 2)
	for _, name := range []string{"_acme-challenge", "_acme-challenge.www"} {
		status, answer := sendRecord(t, "PUT", records, token.Token, challenge(name))
		require.Equal(t, http.StatusCreated, status, "%s", answer)
		var added recordItem
		require.NoError(t, json.Unmarshal(answer, &added))
		own = append(own, added)
	}
	for _, name := range []string{"_dmarc", "@", "", "www", "_acme-challenge." + zone.Domain, "_acme-challenge.", "_acme-challenge.*"} {
		status, answer := sendRecord(t, "PUT", records, token.Token, challenge(name))
		assert.Equal(t, http.StatusForbidden, status, "add %q: %s", name, answer)
		status, answer = sendRecord(t, "POST", record(own[0].ID), token.Token, challenge(name))
		assert.Equal(t, http.StatusForbidden, status, "update with name %q: %s", name, answer)
	}
	status, _ = sendRecord(t, "POST", record(dmarc.ID), token.Token, map[string]any{"Value": "taken over"})
	assert.Equal(t, http.StatusNotFound, status, "update of another name")
	resp := proxyRequest(t, "DELETE", record(dmarc.ID), token.Token, nil)
	resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "delete of another name")

	page := getRecordPage(t, token.Token, zone.ID, "")
	assert.Equal(t, 2, page.TotalItems)
	assert.Len(t, page.Items, 2)
	assert.Empty(t, getRecordPage(t, token.Token, zone.ID, "search=dmarc").Items)
	var single struct{ Records []recordItem }
	getJSON(t, token.Token, fmt.Sprintf("/dnszone/%d", zone.ID), &single)
	assert.ElementsMatch(t, page.Items, single.Records)
	var list struct {
		Items []struct{ Records []recordItem }
	}
	getJSON(t, token.Token, "/dnszone", &list)
	require.Len(t, list.Items, 1)
	assert.ElementsMatch(t, page.Items, list.Items[0].Records)

	// An update without a name keeps it, as the proxy expects.
	status, answer = sendRecord(t, "POST", record(own[1].ID), token.Token, map[string]any{"Type": 3, "Value": "renewed", "Ttl": 300})
	require.Less(t, status, 300, "%s", answer)
	for _, r := range own {
		resp := proxyRequest(t, "DELETE", record(r.ID), token.Token, nil)
		resp.Body.Close()
		assert.Equal(t, http.StatusNoContent, resp.StatusCode, "delete %s", r.Name)
	}
	left := getRecordPage(t, env.AdminToken, zone.ID, "").Items
	assert.Equal(t, []recordItem{dmarc}, left, "only the record of the admin is left, unchanged")
}
