package main

// Defense in depth (issue #548): answers of bunny.net that are readable, but
// not what was asked for. bunny.net has never been seen to send them. A scoped
// token gets nothing from them that it may not see. Through the whole
// production stack, see upstream_timeout_test.go.

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
)

// TestWrongAnswer_AnotherZone: GET /dnszone/{zoneID} gives 502 when the answer
// is not that zone, for an admin too: nobody should work on the wrong zone.
func TestWrongAnswer_AnotherZone(t *testing.T) {
	const rest = `"Domain":"secret.example","SoaEmail":"secret@secret.example","Records":[{"Id":10,"Type":3,"Name":"secret","Value":"secret"}]}`
	for name, answer := range map[string]string{
		"another ID": `{"Id":2,` + rest,
		"no ID":      `{` + rest,
		"ID null":    `{"Id":null,` + rest,
		"empty":      `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "error", answerAfter(0, http.StatusOK, answer))
				for _, tc := range [][2]string{{p.scoped, "/dnszone/1"}, {p.admin, "/dnszone/1"}, {p.scoped, "/dnszone"}} {
					status, body, err := p.do(t, tc[0], http.MethodGet, tc[1], "")
					if err != nil || status != http.StatusBadGateway || strings.Contains(body, "secret") {
						t.Errorf("GET %s (admin %t): %d %s (%v), want 502 with nothing of the zone", tc[1], tc[0] == p.admin, status, body, err)
					}
				}
			})
		})
	}
}
