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

// TestE2E_RecordNames_Stored measures under which name bunny.net stores a
// record, for a new record and for an update. An admin sends the names,
// because the proxy sends them as they are.
//
// It fails if bunny.net changes a name that the proxy allows for a token with
// a limit to names: the token could then reach another name. What bunny.net
// does with the other names is only logged ("bunny.net stores ..."), because
// the proxy refuses them for such a token. If that differs from recordName in
// internal/testutil/mockbunny, change the mock.
func TestE2E_RecordNames_Stored(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	status, answer := sendRecord(t, "PUT", records, env.AdminToken, map[string]any{"Type": 3, "Name": "update-me", "Value": "update", "Ttl": 300})
	require.Equal(t, http.StatusCreated, status, "%s", answer)
	var update recordItem
	require.NoError(t, json.Unmarshal(answer, &update))
	stored := func(id int64) string {
		t.Helper()
		for _, r := range getRecordPage(t, env.AdminToken, zone.ID, "").Items {
			if r.ID == id {
				return r.Name
			}
		}
		require.Fail(t, "the record is not in the list", "Id %d", id)
		return ""
	}

	for _, tc := range []struct {
		name    string
		allowed bool // for a token with a limit to names
	}{
		{"plain", true}, {"Upper-CASE", true}, {"_under.score", true}, {"a.b.c", true},
		{"*", true}, {"*.wild", true}, {"xn--bcher-kva", true}, {"@", true},
		{"full." + zone.Domain, false}, {"dot.", false}, {"full-dot." + zone.Domain + ".", false},
		{"full-UPPER." + strings.ToUpper(zone.Domain), false}, {zone.Domain, false},
		{" space ", false}, {"in side", false}, {"b\u00fccher", false}, {"a..b", false}, {"mid.*.star", false},
	} {
		check := func(what, got string) {
			t.Helper()
			t.Logf("%s: bunny.net stores %q as %q", what, tc.name, got)
			if want := strings.TrimPrefix(tc.name, "@"); tc.allowed {
				assert.True(t, strings.EqualFold(want, got), "%s: the proxy allows the name %q, but bunny.net stores %q", what, tc.name, got)
			}
		}
		body := map[string]any{"Type": 3, "Name": tc.name, "Value": "stored", "Ttl": 300}
		if status, answer := sendRecord(t, "PUT", records, env.AdminToken, body); status == http.StatusCreated {
			var added recordItem
			require.NoError(t, json.Unmarshal(answer, &added))
			check("add, in the answer", added.Name)
			check("add, in the list", stored(added.ID))
		} else {
			t.Logf("add: bunny.net refuses %q: %d %s", tc.name, status, answer)
		}
		body["Value"] = "update"
		if status, answer := sendRecord(t, "POST", fmt.Sprintf("%s/%d", records, update.ID), env.AdminToken, body); status < 300 {
			check("update", stored(update.ID))
		} else {
			t.Logf("update: bunny.net refuses %q: %d %s", tc.name, status, answer)
		}
	}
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
		assert.Equal(t, http.StatusForbidden, status, "rename to %q: %s", name, answer)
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
