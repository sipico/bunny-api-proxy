//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sipico/bunny-api-proxy/tests/testenv"
)

type recordPage struct {
	CurrentPage  int          `json:"CurrentPage"`
	TotalItems   int          `json:"TotalItems"`
	HasMoreItems bool         `json:"HasMoreItems"`
	Items        []recordItem `json:"Items"`
}

type recordItem struct {
	ID    int64  `json:"Id"`
	Type  int    `json:"Type"`
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

func getJSON(t *testing.T, key, path string, v any) {
	t.Helper()
	resp := proxyRequest(t, "GET", path, key, nil)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(v))
}

func getRecordPage(t *testing.T, key string, zoneID int64, query string) recordPage {
	t.Helper()
	path := fmt.Sprintf("/dnszone/%d/records", zoneID)
	if query != "" {
		path += "?" + query
	}
	var page recordPage
	getJSON(t, key, path, &page)
	return page
}

// TestE2E_ListRecords_PaginatedPerSpec covers GET /dnszone/{id}/records in
// bunny.net's shape: paging, type and search filters, and that a scoped
// token's TotalItems and pages count only the record types it may see.
func TestE2E_ListRecords_PaginatedPerSpec(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	adminKey := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"TXT", "A"})

	// 6 TXT records and 2 A records. The first one with PUT, bunny.net's
	// method for adding a record; the rest with POST (kept for older clients).
	for i := range 6 {
		body, _ := json.Marshal(map[string]any{"Type": 3, "Name": fmt.Sprintf("_acme%d", i), "Value": fmt.Sprintf("v%d", i), "Ttl": 300})
		method := "POST"
		if i == 0 {
			method = "PUT"
		}
		resp := proxyRequest(t, method, fmt.Sprintf("/dnszone/%d/records", zone.ID), adminKey, body)
		resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	}
	for i := range 2 {
		body, _ := json.Marshal(map[string]any{"Type": 0, "Name": fmt.Sprintf("www%d", i), "Value": "192.0.2.1", "Ttl": 300})
		resp := proxyRequest(t, "POST", fmt.Sprintf("/dnszone/%d/records", zone.ID), adminKey, body)
		resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode)
	}

	all := getRecordPage(t, adminKey, zone.ID, "")
	require.Equal(t, 8, all.TotalItems)
	require.Len(t, all.Items, 8)
	require.False(t, all.HasMoreItems)
	require.Equal(t, 1, all.CurrentPage)

	// bunny.net's order: by type, so the A records come first, although they
	// were added last. Within a type it is by name, see
	// TestE2E_UpdateRecord_OtherFieldsLeftOut: here that is the order of creation too.
	names := func(records []recordItem) []string {
		out := make([]string, 0, len(records))
		for _, r := range records {
			out = append(out, r.Name)
		}
		return out
	}
	order := []string{"www0", "www1", "_acme0", "_acme1", "_acme2", "_acme3", "_acme4", "_acme5"}
	require.Equal(t, order, names(all.Items), "record list")

	var single struct {
		Records []recordItem `json:"Records"`
	}
	getJSON(t, adminKey, fmt.Sprintf("/dnszone/%d", zone.ID), &single)
	require.Equal(t, order, names(single.Records), "zone")

	var list struct {
		Items []struct {
			ID      int64        `json:"Id"`
			Records []recordItem `json:"Records"`
		} `json:"Items"`
	}
	getJSON(t, adminKey, "/dnszone", &list)
	require.Len(t, list.Items, 1, "the token has one zone")
	require.Equal(t, order, names(list.Items[0].Records), "zone list")

	p1 := getRecordPage(t, adminKey, zone.ID, "perPage=5")
	require.Len(t, p1.Items, 5)
	require.True(t, p1.HasMoreItems)
	p2 := getRecordPage(t, adminKey, zone.ID, "page=2&perPage=5")
	require.Len(t, p2.Items, 3)
	require.False(t, p2.HasMoreItems)
	require.Equal(t, 2, p2.CurrentPage)

	txt := getRecordPage(t, adminKey, zone.ID, "type=3")
	require.Equal(t, 6, txt.TotalItems)
	search := getRecordPage(t, adminKey, zone.ID, "search=www")
	require.Equal(t, 2, search.TotalItems)

	// A TXT-only token sees only TXT records, and the counts say so.
	txtOnly := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"TXT"})
	scoped := getRecordPage(t, txtOnly, zone.ID, "perPage=5")
	require.Equal(t, 6, scoped.TotalItems, "TotalItems must count only visible records")
	require.True(t, scoped.HasMoreItems)
	for _, r := range scoped.Items {
		require.Equal(t, 3, r.Type, "TXT-only token must not see type %d (%s)", r.Type, r.Name)
	}
	require.Empty(t, getRecordPage(t, txtOnly, zone.ID, "type=0").Items, "TXT-only token asking for A records")

	resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/records?perPage=1", zone.ID), adminKey, nil)
	resp.Body.Close()
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "perPage below bunny.net's minimum of 5")
}

// TestE2E_ListRecords_Search: for a scoped token the proxy searches itself, for
// an admin bunny.net does. Both must find the same, in the same order. With mockbunny this
// compares the proxy with the mock, and with the real API it is a measurement:
// the log has what bunny.net found.
func TestE2E_ListRecords_Search(t *testing.T) {
	env := testenv.Setup(t)
	zone := env.CreateTestZones(t, 1)[0]
	scopedKey := createScopedKeyWithRecordTypes(t, env.AdminToken, zone.ID, []string{"A", "TXT", "MX", "SRV", "CAA"})

	for _, record := range []map[string]any{
		{"Type": 0, "Name": "www0", "Value": "192.0.2.1", "Ttl": 300},
		{"Type": 0, "Name": "@", "Value": "192.0.2.2", "Ttl": 300},
		{"Type": 0, "Name": "Upper-Name", "Value": "198.51.100.3", "Ttl": 300, "Disabled": true},
		{"Type": 3, "Name": "_acme-challenge.sub", "Value": "Mixed VALUE 100%", "Ttl": 4500},
		{"Type": 3, "Name": "note", "Value": "v", "Comment": "remark", "Ttl": 300},
		{"Type": 4, "Name": "mail", "Value": "mx.example.com", "Priority": 77, "Ttl": 300},
		{"Type": 8, "Name": "_sip._tcp", "Value": "sip.example.com", "Priority": 11, "Weight": 22, "Port": 5061, "Ttl": 300},
		{"Type": 9, "Name": "caa", "Value": "letsencrypt.org", "Tag": "issuewild", "Flags": 128, "Ttl": 300},
	} {
		body, err := json.Marshal(record)
		require.NoError(t, err)
		resp := proxyRequest(t, "PUT", fmt.Sprintf("/dnszone/%d/records", zone.ID), env.AdminToken, body)
		answer, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusCreated, resp.StatusCode, "%v: %s", record, answer)
	}

	// Only measured: the zone has its records in another order than the list.
	var single struct{ Records []recordItem }
	getJSON(t, env.AdminToken, fmt.Sprintf("/dnszone/%d", zone.ID), &single)
	t.Logf("order in the zone: %+v", single.Records)

	search := func(key, text string) (status int, names []string, body string) {
		resp := proxyRequest(t, "GET", fmt.Sprintf("/dnszone/%d/records?search=%s", zone.ID, url.QueryEscape(text)), key, nil)
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, nil, string(answer)
		}
		var page recordPage
		assert.NoError(t, json.Unmarshal(answer, &page), "search for %q", text)
		names = []string{}
		for _, r := range page.Items {
			names = append(names, r.Name)
		}
		return resp.StatusCode, names, ""
	}
	texts := []string{
		"www0", "WWW0", "ww0", "acme-chal", "challenge.sub", "upper-name", "_", "*", "@", "%", ".", "-", // names
		zone.Domain, strings.ToUpper(zone.Domain), "www0." + zone.Domain, "sub." + zone.Domain, "." + zone.Domain, zone.Domain + ".", // full names
		"192.0.2", "mixed value", "VALUE", "100%", "Mixed  VALUE", "e.com", "example.com.", "letsencrypt", // values
		"remark", "issuewild", "128", "77", "22", "5061", "11 22", "4500", "300", "TXT", "true", // other fields
		" ", "   ", "\t", " www0", "www0 ", " value", "www0 192", "www0,192", // white space
	}
	for _, text := range texts {
		wantStatus, want, body := search(env.AdminToken, text)
		status, got, _ := search(scopedKey, text)
		t.Logf("search for %q: bunny.net %d %q %s", text, wantStatus, want, body)
		assert.Equal(t, wantStatus, status, "search for %q", text)
		assert.Equal(t, want, got, "search for %q", text)
	}
}
