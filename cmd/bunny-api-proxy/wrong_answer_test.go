package main

// Defense in depth (issue #548): answers of bunny.net that are readable, but
// not what was asked for. bunny.net has never been seen to send them. A scoped
// token gets nothing from them that it may not see. Through the whole
// production stack, see upstream_timeout_test.go.

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/storage"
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

// TestWrongAnswer_EmptyPage: a page of records that is empty, but says that
// there are more, gives 502. The records before it would look like the whole
// list (issue #561).
func TestWrongAnswer_EmptyPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(100 * time.Millisecond) // so that an endless loop reaches the deadline of the fake clock
			items := `{"Id":10,"Type":3,"Name":"n","Value":"v"}`
			if r.URL.Query().Get("page") != "1" {
				items = ""
			}
			_, _ = io.WriteString(w, `{"Items":[`+items+`],"TotalItems":2000,"HasMoreItems":true}`)
		})
		for _, key := range []string{p.scoped, p.admin} {
			status, body, err := p.do(t, key, http.MethodGet, "/dnszone/1/records", "")
			if err != nil || status != http.StatusBadGateway {
				t.Errorf("admin %t: %d %s (%v), want 502", key == p.admin, status, body, err)
			}
		}
	})
}

// TestWrongAnswer_RecordWithoutType: a record without a type is not an A
// record, although that type is number 0. A token for A records does not see
// it and cannot delete or change it.
func TestWrongAnswer_RecordWithoutType(t *testing.T) {
	for name, field := range map[string]string{"left out": "", "null": `"Type":null,`} {
		t.Run(name, func(t *testing.T) {
			recordProxyWith(t, `{"Id":13,`+field+`"Name":"secret","Value":"secret"},`+upstreamPlainRecord, func(t *testing.T, p *timeoutProxy, written func() []string) {
				tokenA := p.createToken(t, p.admin, `{"name":"a","is_admin":false,"zones":[1],"actions":["list_records","update_record","delete_record"],"record_types":["A"]}`)
				for _, path := range []string{"/dnszone", "/dnszone/1", "/dnszone/1/records"} {
					status, body, err := p.do(t, tokenA, http.MethodGet, path, "")
					if err != nil || status != http.StatusOK || strings.Contains(body, "secret") || len(recordsIn(t, body)) != 1 {
						t.Errorf("GET %s: %d %s (%v), want only the A record", path, status, body, err)
					}
					if status, body, err := p.do(t, p.admin, http.MethodGet, path, ""); err != nil || status != http.StatusOK || len(recordsIn(t, body)) != 2 {
						t.Errorf("GET %s as admin: %d %s (%v), want both records", path, status, body, err)
					}
				}
				for _, method := range []string{http.MethodDelete, http.MethodPost} {
					status, body, err := p.do(t, tokenA, method, "/dnszone/1/records/13", `{"Value":"192.0.2.8"}`)
					if got := written(); err != nil || status != http.StatusNotFound || len(got) != 0 {
						t.Errorf("%s: %d %s (%v), bunny.net got %q, want 404 and no change", method, status, body, err, got)
					}
				}
			})
		})
	}
}

// TestWrongAnswer_SameIDTwice: if two records of a zone have the same ID,
// nobody knows which one a change is for. A scoped token must be allowed to
// use both of them.
func TestWrongAnswer_SameIDTwice(t *testing.T) {
	const txt, mx = `{"Id":13,"Type":3,"Name":"n","Value":"v"}`, `{"Id":13,"Type":4,"Name":"n","Value":"secret"}`
	for name, records := range map[string]string{"allowed one first": txt + "," + mx, "allowed one last": mx + "," + txt} {
		t.Run(name, func(t *testing.T) {
			recordProxyWith(t, records, func(t *testing.T, p *timeoutProxy, written func() []string) {
				for _, method := range []string{http.MethodDelete, http.MethodPost} {
					status, body, err := p.do(t, p.scoped, method, "/dnszone/1/records/13", `{"Value":"x"}`)
					if got := written(); err != nil || status != http.StatusNotFound || len(got) != 0 {
						t.Errorf("%s: %d %s (%v), bunny.net got %q, want 404 and no change", method, status, body, err, got)
					}
				}
			})
		})
	}
}

// TestWrongAnswer_AnotherRecord: the answer to a change is a record that the
// token may not see. It gets 502 and nothing of the record; an admin gets it.
// The change may have been made, so the log says who tried it.
func TestWrongAnswer_AnotherRecord(t *testing.T) {
	const txt = `{"Type":3,"Name":"www","Value":"v"}`
	for name, tc := range map[string]struct {
		body, answer string
		anyName      int // status of the add for a token without a limit to names
		www          int // the same for a token for the names www and @
	}{
		"right record":             {txt, `{"Id":13,"Type":3,"Name":"www","Value":"v"}`, 201, 201},
		"other capitals":           {txt, `{"Id":13,"Type":3,"Name":"WWW","Value":"v"}`, 201, 201},
		"zone itself, name null":   {`{"Type":3,"Name":"@"}`, `{"Id":13,"Type":3,"Name":null}`, 201, 201},
		"zone itself, name empty":  {`{"Type":3}`, `{"Id":13,"Type":3,"Name":""}`, 201, 201},
		"another type":             {txt, `{"Id":13,"Type":4,"Name":"www","Value":"secret"}`, 502, 502},
		"unknown type":             {txt, `{"Id":13,"Type":99,"Name":"www","Value":"secret"}`, 502, 502},
		"no type":                  {txt, `{"Id":13,"Name":"www","Value":"secret"}`, 502, 502},
		"another name":             {txt, `{"Id":13,"Type":3,"Name":"mail","Value":"other"}`, 201, 502},
		"empty, which has no type": {txt, `{}`, 502, 502},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureStdout(t)
			synctest.Test(t, func(t *testing.T) {
				p := newTimeoutProxy(t, "info", func(w http.ResponseWriter, r *http.Request) {
					switch r.Method {
					case http.MethodGet:
						_, _ = io.WriteString(w, `{"Id":1,"Domain":"a.example","Records":[{"Id":13,"Type":3,"Name":"www"}]}`)
						return
					case http.MethodPut:
						w.WriteHeader(http.StatusCreated)
					}
					_, _ = io.WriteString(w, tc.answer)
				})
				if _, err := p.store.CreateTokenWithPermissions(t.Context(), "www", false, auth.HashToken("www"), nil, []*storage.Permission{{ZoneID: 1,
					AllowedActions: []string{"add_record", "update_record"}, RecordTypes: []string{"TXT"}, RecordNames: []string{"www", "@"}}}); err != nil {
					t.Fatal(err)
				}
				for token, want := range map[string]int{p.admin: 201, p.scoped: tc.anyName, "www": tc.www} {
					for path, methods := range map[string][]string{"/dnszone/1/records": {http.MethodPut, http.MethodPost}, "/dnszone/1/records/13": {http.MethodPost}} {
						for _, method := range methods {
							before := len(logs())
							status, body, err := p.do(t, token, method, path, tc.body)
							log := logs()[before:]
							if want == 502 {
								if err != nil || status != want || strings.Contains(body, "secret") || strings.Contains(body, "other") || !strings.Contains(body, "may have been applied") {
									t.Errorf("%s: %s %s: %d %s (%v), want 502 with nothing of the record", token, method, path, status, body, err)
								}
								if !strings.Contains(log, `"msg":"change not confirmed"`) || strings.Contains(log, "secret") {
									t.Errorf("%s: %s %s: the log does not have the change: %s", token, method, path, log)
								}
							} else if err != nil || status >= 300 || !strings.Contains(body, `"Id":`) {
								t.Errorf("%s: %s %s: %d %s (%v), want the record", token, method, path, status, body, err)
							}
						}
					}
				}
			})
		})
	}
}
