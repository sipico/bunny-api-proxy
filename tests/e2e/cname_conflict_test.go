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
// record is not stored.
//
// The cases without want are not measured yet. They are only logged: search the
// log of the job for MEASURE. If a case with want fails, bunny.net has changed
// what it does: then change cnameConflict in internal/testutil/mockbunny.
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
		want            int // 0: not measured, only logged
	}{
		{"CNAME next to TXT", txt("one"), cname("one"), http.StatusBadRequest},
		{"TXT next to CNAME", cname("two"), txt("two"), http.StatusBadRequest},
		{"TXT below CNAME", cname("three"), txt("below.three"), http.StatusCreated},

		{"second CNAME, same value", cname("four"), cname("four"), 0},
		{"second CNAME, other value", cname("five"), record(2, "five", "other.example.com"), 0},
		{"CNAME next to TXT, capitals", txt("six"), cname("SIX"), 0},
		{"TXT next to CNAME, capitals", cname("SEVEN"), txt("seven"), 0},
		{"CNAME next to disabled TXT", disabled(txt("eight")), cname("eight"), 0},
		{"disabled CNAME next to TXT", txt("nine"), disabled(cname("nine")), 0},
		{"TXT next to disabled CNAME", disabled(cname("ten")), txt("ten"), 0},
		{"disabled TXT next to CNAME", cname("eleven"), disabled(txt("eleven")), 0},
		{"zone itself, CNAME next to A", a("@"), cname("@"), 0},
		{"zone itself, CNAME next to TXT", txt("@"), cname("@"), 0},
		{"zone itself, A next to CNAME", cname("@"), a("@"), 0},
		{"zone itself, TXT next to CNAME", cname("@"), txt("@"), 0},
		{"zone itself, second CNAME", cname("@"), record(2, "@", "other.example.com"), 0},
	} {
		// Always from an empty zone, so that no case changes another one.
		for _, r := range getRecordPage(t, env.AdminToken, zone.ID, "").Items {
			resp := proxyRequest(t, "DELETE", fmt.Sprintf("%s/%d", records, r.ID), env.AdminToken, nil)
			resp.Body.Close()
			require.Equal(t, http.StatusNoContent, resp.StatusCode, "%s: delete %+v", tc.name, r)
		}

		status, answer := sendRecord(t, "PUT", records, key, tc.existing)
		if status != http.StatusCreated {
			t.Logf("MEASURE %s: the first record is refused: %d %s", tc.name, status, answer)
			assert.Zero(t, tc.want, "%s: the first record is refused: %d %s", tc.name, status, answer)
			continue
		}
		var first recordItem
		require.NoError(t, json.Unmarshal(answer, &first))
		status, answer = sendRecord(t, "PUT", records, key, tc.added)
		stored := getRecordPage(t, env.AdminToken, zone.ID, "").Items
		t.Logf("MEASURE %s: %d %s, stored: %+v", tc.name, status, answer, stored)

		switch tc.want {
		case http.StatusCreated:
			assert.Equal(t, http.StatusCreated, status, "%s: %s", tc.name, answer)
			assert.Len(t, stored, 2, tc.name)
		case http.StatusBadRequest:
			assert.Equal(t, http.StatusBadRequest, status, tc.name)
			assert.JSONEq(t, refused, string(answer), tc.name)
			assert.Equal(t, []recordItem{first}, stored, tc.name)
		}
	}
}
