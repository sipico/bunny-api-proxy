package mockbunny

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// TestListZones_Search: like the real API (measured on 2026-12-25), search is
// a case-insensitive "contains" on the domain.
func TestListZones_Search(t *testing.T) {
	e := newScopedEnv(t) // zones one.example and two.example
	for search, want := range map[string]int{
		"one.example": 1, "ONE.Example": 1, "one.exa": 1, "ne.ex": 1, ".example": 2, "www.one.example": 0,
	} {
		_, body := e.do(t, "", http.MethodGet, "/dnszone?search="+url.QueryEscape(search), "")
		var list ListZonesResponse
		if err := json.Unmarshal([]byte(body), &list); err != nil || list.TotalItems != want || len(list.Items) != want {
			t.Errorf("search %q: %d zones (%v), want %d", search, list.TotalItems, err, want)
		}
	}
}
