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

// TestE2E_CNAMEConflict: bunny.net refuses a CNAME next to another record with
// the same name, and the reverse. The client gets its status and text, and the
// record is not stored. For the zone itself nothing is refused.
//
// If this fails, bunny.net has changed what it does. Then change cnameConflict
// in internal/testutil/mockbunny, and the limits in docs/SECURITY.md.
func TestE2E_CNAMEConflict(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	key := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"A", "CNAME", "TXT"})
	records := fmt.Sprintf("/dnszone/%d/records", zone.ID)

	const refused = `{"error":"The record with the same name already exists.\r"}`
	record := func(recordType int, name, value string) map[string]any {
		return map[string]any{"Type": recordType, "Name": name, "Value": value, "Ttl": 300}
	}
	disabled := func(r map[string]any) map[string]any {
		r["Disabled"] = true
		return r
	}
	a := func(name string) map[string]any { return record(0, name, "192.0.2.1") }
	cname := func(name string) map[string]any { return record(2, name, "target.example.com") }
	txt := func(name string) map[string]any { return record(3, name, "text") }

	for _, tc := range []struct {
		name            string
		existing, added map[string]any
		refused         bool
	}{
		{"CNAME next to TXT", txt("one"), cname("one"), true},
		{"TXT next to CNAME", cname("two"), txt("two"), true},
		{"TXT below CNAME", cname("three"), txt("below.three"), false},
		{"second CNAME, same value", cname("four"), cname("four"), false},
		{"second CNAME, other value", cname("five"), record(2, "five", "other.example.com"), false},
		{"CNAME next to TXT, capitals", txt("six"), cname("SIX"), true},
		{"TXT next to CNAME, capitals", cname("SEVEN"), txt("seven"), true},
		{"CNAME next to disabled TXT", disabled(txt("eight")), cname("eight"), true},
		{"disabled CNAME next to TXT", txt("nine"), disabled(cname("nine")), true},
		{"TXT next to disabled CNAME", disabled(cname("ten")), txt("ten"), true},
		{"disabled TXT next to CNAME", cname("eleven"), disabled(txt("eleven")), true},
		{"zone itself, CNAME next to A", a("@"), cname("@"), false},
		{"zone itself, CNAME next to TXT", txt("@"), cname("@"), false},
		{"zone itself, A next to CNAME", cname("@"), a("@"), false},
		{"zone itself, TXT next to CNAME", cname("@"), txt("@"), false},
		{"zone itself, second CNAME", cname("@"), record(2, "@", "other.example.com"), false},
	} {
		// Always from an empty zone, so that no case changes another one.
		for _, r := range getRecordPage(t, env.AdminToken, zone.ID, "").Items {
			resp := proxyRequest(t, "DELETE", fmt.Sprintf("%s/%d", records, r.ID), env.AdminToken, nil)
			resp.Body.Close()
			require.Equal(t, http.StatusNoContent, resp.StatusCode, "%s: delete %+v", tc.name, r)
		}

		status, answer := sendRecord(t, "PUT", records, key, tc.existing)
		require.Equal(t, http.StatusCreated, status, "%s, first record: %s", tc.name, answer)
		var first, second recordItem
		require.NoError(t, json.Unmarshal(answer, &first))
		want := []recordItem{first}
		status, answer = sendRecord(t, "PUT", records, key, tc.added)
		if tc.refused {
			assert.Equal(t, http.StatusBadRequest, status, tc.name)
			assert.JSONEq(t, refused, string(answer), tc.name)
		} else {
			assert.Equal(t, http.StatusCreated, status, "%s: %s", tc.name, answer)
			require.NoError(t, json.Unmarshal(answer, &second))
			want = append(want, second)
		}
		assert.ElementsMatch(t, want, getRecordPage(t, env.AdminToken, zone.ID, "").Items, tc.name)
	}
}
