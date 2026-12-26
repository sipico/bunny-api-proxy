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
