package main

// Record-name matrix (issue #537): the authorization matrix covers every
// route with one token that is limited to names. This test covers every kind
// of limit against a zone with many names, for every record operation, and
// every way to write a name that bunny.net could store as another one. Through
// the real stack.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// namesInZone are the names of the TXT records in the zone of the tests. ""
// is the zone itself. Each one also has an A record.
var namesInZone = []string{
	"", "*", "*.dev", "dev", "a.dev", "_dmarc", "_acme-challenge", "_acme-challenge.www", "_acme-challenge.a.b", "_ACME-Challenge.Up",
	"_acme-challenges", "x._acme-challenge", "*._acme-challenge", "www", "www._acme-challenge.www",
	"_acme-challenge.b\u00fccher", "_acme-challenge.with space", "_acme-challenge\u212a",
}

// nameProfile is a kind of limit, with the names of the zone that it allows.
type nameProfile struct {
	limit string // JSON
	names []string
}

var nameProfiles = []nameProfile{
	{`null`, namesInZone},
	{`["_acme-challenge"]`, []string{"_acme-challenge"}},
	{`["_acme-challenge.*"]`, []string{"_acme-challenge.www", "_acme-challenge.a.b", "_ACME-Challenge.Up"}},
	{`["_acme-challenge","_acme-challenge.*"]`, []string{"_acme-challenge", "_acme-challenge.www", "_acme-challenge.a.b", "_ACME-Challenge.Up"}},
	{`["_Acme-CHALLENGE.*"]`, []string{"_acme-challenge.www", "_acme-challenge.a.b", "_ACME-Challenge.Up"}},
	{`["@"]`, []string{""}},
	{`["*"]`, []string{"*"}},
	{`["*.dev"]`, []string{"*.dev"}},
	{`["dev","www"]`, []string{"dev", "www"}},
	{`["dev.*"]`, nil},
	{`["_acme-challengek"]`, nil}, // U+212A is not a k
}

type nameEnv struct {
	*matrixEnv
	zone    int64
	records map[string]int64 // TXT records by name
}

func newNameEnv(t *testing.T, limit string) *nameEnv {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := &nameEnv{matrixEnv: newMatrixEnv(t), records: map[string]int64{}}
	records := make([]mockbunny.Record, 0, 2*len(namesInZone))
	for _, name := range namesInZone {
		records = append(records, mockbunny.Record{Type: txtType, Name: name, Value: "txt"}, mockbunny.Record{Type: aType, Name: name, Value: "192.0.2.7"})
	}
	e.zone = e.mock.AddZoneWithRecords("names.example", records)
	for i, name := range namesInZone {
		e.records[name] = records[2*i].ID
	}
	e.tokens[roleNamed] = e.createToken(t, e.tokens[roleAdmin], fmt.Sprintf(`{"name":"names","is_admin":false,"zones":[%d],
		"actions":["list_records","add_record","update_record","delete_record"],"record_types":["TXT"],"record_names":%s}`, e.zone, limit)).Token
	return e
}

func (e *nameEnv) path(format string, args ...any) string {
	return fmt.Sprintf("/dnszone/%d", e.zone) + fmt.Sprintf(format, args...)
}

// state returns the records of the zone as text, by ID.
func (e *nameEnv) state() map[int64]string {
	state := map[int64]string{}
	for _, r := range e.mock.GetZone(e.zone).Records {
		state[r.ID] = fmt.Sprintf("%d %q %q", r.Type, r.Name, r.Value)
	}
	return state
}

func sortedNames(names []string) []string {
	names = append([]string{}, names...)
	slices.Sort(names)
	return names
}

func TestAuthzRecordNames_Visibility(t *testing.T) {
	type list struct {
		TotalItems   int
		HasMoreItems bool
		Items        []struct {
			ID      int64 `json:"Id"`
			Name    *string
			Records []struct{ Name string }
		}
		Records []struct{ Name string }
	}
	for _, p := range nameProfiles {
		t.Run(p.limit, func(t *testing.T) {
			e := newNameEnv(t, p.limit)
			get := func(path string) list {
				t.Helper()
				status, body := e.do(roleNamed, http.MethodGet, path, "")
				var l list
				if err := json.Unmarshal(body, &l); err != nil || status != http.StatusOK {
					t.Fatalf("GET %s: %d %s", path, status, body)
				}
				return l
			}
			check := func(what string, got []struct{ Name string }, want []string) {
				t.Helper()
				names := make([]string, 0, len(got))
				for _, r := range got {
					names = append(names, r.Name)
				}
				if got, want := sortedNames(names), sortedNames(want); !slices.Equal(got, want) {
					t.Errorf("%s shows %q, want %q", what, got, want)
				}
			}
			checkList := func(path string, want []string) {
				t.Helper()
				l := get(path)
				if l.TotalItems != len(want) || l.HasMoreItems != (len(want) > len(l.Items)) {
					t.Errorf("GET %s: TotalItems %d, HasMoreItems %v; the token may see %d records", path, l.TotalItems, l.HasMoreItems, len(want))
				}
				if !l.HasMoreItems {
					var records []struct{ Name string }
					for _, item := range l.Items {
						records = append(records, struct{ Name string }{*item.Name})
					}
					check("GET "+path, records, want)
				}
			}

			if l := get("/dnszone"); len(l.Items) != 1 || l.Items[0].ID != e.zone {
				t.Errorf("GET /dnszone: %+v, want zone %d", l, e.zone)
			} else {
				check("GET /dnszone", l.Items[0].Records, p.names)
			}
			check("GET /dnszone/{id}", get(e.path("")).Records, p.names)
			checkList(e.path("/records"), p.names)
			checkList(e.path("/records?type=3"), p.names)
			checkList(e.path("/records?perPage=5"), p.names)
			checkList(e.path("/records?type=0"), nil)
			for _, search := range []string{"dmarc", "acme", "*", "dev"} {
				var want []string
				for _, name := range p.names {
					if strings.Contains(strings.ToLower(name), search) {
						want = append(want, name)
					}
				}
				checkList(e.path("/records?search=%s", url.QueryEscape(search)), want)
			}
		})
	}
}

// TestAuthzRecordNames_Changes: a record can be added, changed and deleted
// exactly when its name is allowed, and cannot get another name. What is
// refused changes nothing.
func TestAuthzRecordNames_Changes(t *testing.T) {
	for _, p := range nameProfiles[1:] {
		// A new environment is slow: one for all names of a profile. The
		// refused ones first, because the allowed ones delete their record.
		e := newNameEnv(t, p.limit)
		refused := slices.DeleteFunc(slices.Clone(namesInZone), func(name string) bool { return slices.Contains(p.names, name) })
		for _, name := range append(refused, p.names...) {
			t.Run(fmt.Sprintf("%s/%q", p.limit, name), func(t *testing.T) {
				allowed := slices.Contains(p.names, name)
				before := e.state()
				do := func(what, method, path, body string, ok bool, refused int) {
					t.Helper()
					status, resp := e.do(roleNamed, method, path, body)
					if ok && (status < 200 || status > 299) && !strings.Contains(string(resp), "Name is required") {
						t.Errorf("%s: %d %s, want it allowed", what, status, resp)
					}
					if !ok && status != refused {
						t.Errorf("%s: %d %s, want %d", what, status, resp, refused)
					}
					if after := e.state(); !ok && fmt.Sprint(after) != fmt.Sprint(before) {
						t.Errorf("%s: refused, but the zone is now %v", what, after)
					}
				}
				own := "" // a record that the token may use
				if len(p.names) > 0 {
					own = e.path("/records/%d", e.records[p.names[0]])
				}
				record := e.path("/records/%d", e.records[name])

				// Refused first, so that the zone is still the one from before.
				if !allowed {
					if own != "" {
						do("update its own record with another name", http.MethodPost, own, txtBody(name), false, http.StatusForbidden)
						do("update its own record with only another name", http.MethodPost, own, fmt.Sprintf(`{"Name":%q}`, name), false, http.StatusForbidden)
						do("update with an allowed name", http.MethodPost, record, txtBody(p.names[0]), false, http.StatusNotFound)
					}
				}
				for _, method := range []string{http.MethodPut, http.MethodPost} {
					do(method+" add", method, e.path("/records"), txtBody(name), allowed, http.StatusForbidden)
				}
				do("update", http.MethodPost, record, txtBody(name), allowed, http.StatusForbidden)
				do("update without a name", http.MethodPost, record, `{"Value":"new"}`, allowed, http.StatusNotFound)
				do("update with name null", http.MethodPost, record, `{"Name":null,"Value":"new"}`, allowed, http.StatusNotFound)
				do("delete", http.MethodDelete, record, "", allowed, http.StatusNotFound)
			})
		}
	}
}

// TestAuthzRecordNames_Spelling: however a request writes a name, no record
// gets a name that the token may not use. mockbunny changes names as far as
// bunny.net could, see its recordName.
func TestAuthzRecordNames_Spelling(t *testing.T) {
	long := strings.Repeat("a", 64)
	names := []string{ // JSON
		`"_acme-challenge.names.example"`, `"_acme-challenge.names.example."`, `"_acme-challenge.NAMES.Example"`,
		`"names.example"`, `"names.example."`, `"example.names.example"`, `"_acme-challenge.names.example.names.example"`,
		`"@.names.example"`, `"_acme-challenge."`, `"_acme-challenge.."`, `"._acme-challenge"`, `"_acme-challenge.@"`, `"@."`, `"."`,
		`" _acme-challenge"`, `"_acme-challenge "`, `"_acme-challenge\t"`, `"_acme-challenge\n"`, `"_acme-challenge\u0000"`, `"_acme-challenge\u00a0"`,
		`"_acme-challenge.\u200b"`, `" @ "`, `""`, `" "`, `"\ud800"`, "\"_acme-challenge.\xff\"", `"_acme-challenge\u3002www"`,
		`"_acme-challenge\\.www"`, `"_acme-challenge.*"`, `"_acme-challenge.*.www"`, `"**"`, `"*www"`, `"*."`, `"*.*"`,
		`"_acme-challenge.` + long + `"`, `"_acme-challenge` + strings.Repeat(".abc", 70) + `"`, `"_acme-challenge.www/../_dmarc"`,
		`"example.www"`, `"example"`, `"_dmarc"`, `null`,
	}
	limits := map[string]func(stored string) bool{
		`["_acme-challenge.*"]`:   func(s string) bool { return strings.HasPrefix(s, "_acme-challenge.") },
		`["_acme-challenge"]`:     func(s string) bool { return s == "_acme-challenge" },
		`["names.*","example.*"]`: func(s string) bool { return strings.HasPrefix(s, "names.") || strings.HasPrefix(s, "example.") },
		`["names.example","_acme-challenge.names.example"]`: func(s string) bool {
			return s == "names.example" || s == "_acme-challenge.names.example"
		},
		`["@"]`: func(s string) bool { return s == "" },
		`["*"]`: func(s string) bool { return s == "*" },
	}
	for limit, allowed := range limits {
		t.Run(limit, func(t *testing.T) {
			e := newNameEnv(t, limit)
			// Two records that the token may use, whatever the limit.
			before := e.state()
			var own int64
			for id, r := range before {
				var name string
				if _, err := fmt.Sscanf(r, "3 %q", &name); err == nil && allowed(name) && (own == 0 || id < own) {
					own = id
				}
			}
			for _, name := range names {
				for _, body := range []string{
					`{"Type":3,"Name":` + name + `,"Value":"changed"}`,
					`{"Type":3,"Name":"_acme-challenge","name":` + name + `,"Value":"changed"}`, // the last one counts
					`{"Type":3,"Name":` + name + `,"NAME":"_acme-challenge","Value":"changed"}`,
					`{"Type":3,"Name":"_dmarc","Name":` + name + `,"Value":"changed"}`,
				} {
					requests := [][2]string{{http.MethodPut, e.path("/records")}, {http.MethodPost, e.path("/records")}}
					if own != 0 {
						requests = append(requests, [2]string{http.MethodPost, e.path("/records/%d", own)})
					}
					for _, r := range requests {
						status, resp := e.do(roleNamed, r[0], r[1], body)
						if status >= 500 || strings.Contains(string(resp), "_dmarc") {
							t.Errorf("%s %s %s: %d %s", r[0], r[1], body, status, resp)
						}
					}
				}
			}
			for _, r := range e.mock.GetZone(e.zone).Records {
				if r.Value == "changed" && !allowed(strings.ToLower(r.Name)) {
					t.Errorf("the token could make a record with the name %q", r.Name)
				}
			}
			after := e.state()
			for id, was := range before {
				if id != own && after[id] != was {
					t.Errorf("record %d was %s and is now %q", id, was, after[id])
				}
			}
		})
	}
}

// TestRecordNames_AdminAPI: a limit is stored as given and is in every answer
// that shows a permission. Without a limit the answers are as before. A list
// that is empty or has an invalid name is refused, and nothing is stored.
func TestRecordNames_AdminAPI(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	token := func(zone int64, names string) string {
		return fmt.Sprintf(`{"name":"new","zones":[%d],"actions":["list_records"],"record_types":["TXT"]%s}`, zone, names)
	}
	permission := func(zone int64, names string) string {
		return fmt.Sprintf(`{"zone_id":%d,"allowed_actions":["list_records"],"record_types":["TXT"]%s}`, zone, names)
	}
	permissions := fmt.Sprintf("/admin/api/tokens/%d/permissions", e.scopedTokenID)

	for names, want := range map[string]string{
		"": "", `,"record_names":null`: "",
		`,"record_names":["_ACME-challenge","_acme-challenge.*","@","*","*.dev","xn--bcher-kva"]`: `["_ACME-challenge","_acme-challenge.*","@","*","*.dev","xn--bcher-kva"]`,
	} {
		shown := func(what string, body []byte) {
			t.Helper()
			if want == "" && strings.Contains(strings.ToLower(string(body)), "names") {
				t.Errorf("%s: %s, want nothing about names", what, body)
			}
			if want != "" && !strings.Contains(string(body), `"record_names":`+want) {
				t.Errorf("%s: %s, want %s", what, body, want)
			}
		}
		status, body := e.do(roleAdmin, http.MethodPost, "/admin/api/tokens", token(e.otherZone, names))
		var created struct {
			ID    int64
			Token string
		}
		if err := json.Unmarshal(body, &created); err != nil || status != http.StatusCreated {
			t.Fatalf("create token: %d %s", status, body)
		}
		shown("new token", body)
		e.tokens["new"] = created.Token
		_, body = e.do("new", http.MethodGet, "/admin/api/whoami", "")
		shown("whoami", body)
		_, body = e.do(roleAdmin, http.MethodGet, fmt.Sprintf("/admin/api/tokens/%d", created.ID), "")
		shown("token", body)

		status, body = e.do(roleAdmin, http.MethodPost, fmt.Sprintf("/admin/api/tokens/%d/permissions", created.ID), permission(e.allowedZone, names))
		if status != http.StatusCreated {
			t.Errorf("add permission: %d %s", status, body)
		}
		shown("new permission", body)
		_, body = e.do("new", http.MethodGet, "/admin/api/whoami", "")
		if want != "" && strings.Count(string(body), want) != 2 {
			t.Errorf("whoami: %s, want both limits", body)
		}
	}

	tokens := func() string {
		_, body := e.do(roleAdmin, http.MethodGet, "/admin/api/tokens", "")
		return string(body)
	}
	before := tokens()
	for names, message := range map[string]string{
		`[]`:                    "record_names must not be empty",
		`[""]`:                  `Invalid record name: ""`,
		`[null]`:                `Invalid record name: ""`,
		`["www",".*"]`:          `Invalid record name: ".*"`,
		`["*.*"]`:               `Invalid record name: "*.*"`,
		`["a.*.b"]`:             `Invalid record name: "a.*.b"`,
		`["a b"]`:               `Invalid record name: "a b"`,
		`["www."]`:              `Invalid record name: "www."`,
		`["b\u00fccher"]`:       `Invalid record name: "bücher"`,
		`"www"`:                 "Invalid JSON in request body",
		`["www",1]`:             "Invalid JSON in request body",
		`["^_acme\\..*$"]`:      `Invalid record name: "^_acme\\..*$"`,
		`["@"],"is_admin":true`: "record_names is only supported for scoped tokens",
	} {
		names = `,"record_names":` + names
		for path, body := range map[string]string{"/admin/api/tokens": token(e.otherZone, names), permissions: permission(e.otherZone, names)} {
			if strings.Contains(names, "is_admin") && path == permissions {
				continue
			}
			status, answer := e.do(roleAdmin, http.MethodPost, path, body)
			var got struct{ Message, Hint string }
			if err := json.Unmarshal(answer, &got); err != nil || status != http.StatusBadRequest || got.Message != message {
				t.Errorf("POST %s %s: %d %s, want 400 %s", path, body, status, answer, message)
			}
			if got.Hint == "" && !strings.Contains(message, "JSON") {
				t.Errorf("POST %s %s: %s, want a hint", path, body, answer)
			}
		}
	}
	if after := tokens(); after != before {
		t.Errorf("a refused request stored a token: %s", after)
	}
	if _, body := e.do(roleAdmin, http.MethodGet, fmt.Sprintf("/admin/api/tokens/%d", e.scopedTokenID), ""); strings.Count(string(body), `"zone_id"`) != 1 {
		t.Errorf("a refused request stored a permission: %s", body)
	}
}
