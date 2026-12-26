//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

// TestE2E_RecordFields_Answer: the answer to a new record has all fields that
// bunny.net sends, with null as null. A scoped token gets null for two of
// them, see scopedRecord in internal/proxy. The values were measured with
// cmd/apiprobe.
func TestE2E_RecordFields_Answer(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)
	for name, tc := range map[string]struct {
		key                 string
		linkName, variables any
	}{
		"admin":  {env.AdminToken, "", []any{}},
		"scoped": {createScopedKey(t, env.AdminToken, zone.ID), nil, nil},
	} {
		body := fmt.Appendf(nil, `{"Type":3,"Name":"fields-%s","Value":"v","Ttl":300}`, name)
		resp := proxyRequest(t, "PUT", records, tc.key, body)
		defer resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		var got map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
		delete(got, "Id")
		assert.Equal(t, map[string]any{
			"Type": 3.0, "Name": "fields-" + name, "Value": "v", "Ttl": 300.0,
			"Weight": 0.0, "Priority": 0.0, "Port": 0.0, "Flags": 0.0, "Tag": "", "Disabled": false, "Comment": nil,
			"Accelerated": false, "AcceleratedPullZoneId": 0.0, "AccelerationStatus": 0.0, "AutoSslIssuance": true,
			"LinkName": tc.linkName, "EnviromentalVariables": tc.variables, "IPGeoLocationInfo": nil, "GeolocationInfo": nil,
			"MonitorStatus": 0.0, "MonitorType": 0.0, "GeolocationLatitude": 0.0, "GeolocationLongitude": 0.0,
			"LatencyZone": nil, "SmartRoutingType": 0.0,
		}, got, name)
	}
}

// TestE2E_RecordFields_UnchangedAdminOnly: a scoped token may send the
// admin-only fields with the values that the record has, as bunny.net's
// Terraform provider does. The proxy leaves them out of the update, so
// bunny.net must keep them. An admin first gives AutoSslIssuance another value
// than a new record has. The test uses the values that the record then has,
// whatever bunny.net made of that. The other two fields keep their first value
// here, because other values start something outside the record.
func TestE2E_RecordFields_UnchangedAdminOnly(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	key := createScopedKey(t, env.AdminToken, zone.ID)
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	type adminFields struct {
		Accelerated     bool
		AutoSslIssuance bool
		MonitorType     int
	}
	type record struct {
		ID    int64 `json:"Id"`
		Value string
		adminFields
	}
	send := func(method, path, key, body string) []byte {
		t.Helper()
		resp := proxyRequest(t, method, path, key, []byte(body))
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Less(t, resp.StatusCode, 300, "%s %s: %s", method, body, answer)
		return answer
	}

	var added record
	require.NoError(t, json.Unmarshal(send("PUT", records, key,
		`{"Type":3,"Name":"unchanged","Value":"one","Ttl":300,"Accelerated":false,"MonitorType":0}`), &added))
	read := func() record {
		t.Helper()
		var all []record
		resp := proxyRequest(t, "GET", records, key, nil)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, decodeRecordList(resp.Body, &all))
		for _, rec := range all {
			if rec.ID == added.ID {
				return rec
			}
		}
		require.Fail(t, "the record is not in the list")
		return record{}
	}

	path := fmt.Sprintf("%s/%d", records, added.ID)
	send("POST", path, env.AdminToken, `{"Type":3,"Name":"unchanged","Value":"one","Ttl":300,"AutoSslIssuance":false}`)
	before := read()
	t.Logf("before the update of the scoped token: %+v", before)
	require.False(t, before.AutoSslIssuance, "with the default value, this test would prove nothing")
	send("POST", path, key, fmt.Sprintf(`{"Type":3,"Name":"unchanged","Value":"two","Ttl":300,"Accelerated":%t,"MonitorType":%d,"AutoSslIssuance":%t}`,
		before.Accelerated, before.MonitorType, before.AutoSslIssuance))
	after := read()
	assert.Equal(t, "two", after.Value)
	assert.Equal(t, before.adminFields, after.adminFields, "bunny.net must keep the fields that the proxy left out")
}

// TestE2E_RecordFields_AdminOnly: a scoped token cannot link a record to a
// pull zone of the account.
func TestE2E_RecordFields_AdminOnly(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	key := createScopedKey(t, env.AdminToken, zone.ID)

	resp := proxyRequest(t, "PUT", fmt.Sprintf("/dnszone/%d/records", zone.ID), key,
		[]byte(`{"Type":3,"Name":"linked","Value":"v","Ttl":300,"PullZoneId":1}`))
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(answer), "PullZoneId")
}

// TestE2E_RecordFields_CNAMEOfTheZone: the type of a CNAME record for the zone
// itself, added with a token for CNAME records only. DNS has no such records,
// so bunny.net could store another type (such as Flatten).
//
// If this fails with 502, bunny.net does that, and the proxy's check in
// answerRecord (internal/proxy) refuses a correct answer. The log has the type
// that was stored. Then change that check and internal/testutil/mockbunny.
func TestE2E_RecordFields_CNAMEOfTheZone(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	key := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"CNAME"})
	// "@" is the zone itself. An empty name is refused for a new record.
	status, answer := sendRecord(t, "PUT", fmt.Sprintf("/dnszone/%d/records", zone.ID), key,
		map[string]any{"Type": 2, "Name": "@", "Value": "target.example.com", "Ttl": 300})
	// Read it first, so that the log has the type whatever the answer was.
	stored := getRecordPage(t, env.AdminToken, zone.ID, "").Items
	t.Logf("add a CNAME for the zone itself: %d %s, stored: %+v", status, answer, stored)
	require.Equal(t, http.StatusCreated, status, "%s", answer)
	var added recordItem
	require.NoError(t, json.Unmarshal(answer, &added))
	assert.Equal(t, []recordItem{added}, stored, "the answer and the stored record")
}
