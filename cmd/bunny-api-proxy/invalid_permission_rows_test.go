package main

// Permissions that the API and the storage refuse, but that somebody could
// have written into the database with another program: for zone 0, without
// record types, without actions (issue #486) or with a limit to names that
// cannot be read (issue #537). Through the real stack: such
// a permission allows nothing that is not written in it.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// permissionRow is a row of the permissions table. The zone is the number of
// a zone of this test (1 or 2), or 0 for a row with zone ID 0.
type permissionRow struct {
	zone           int
	actions, types string // JSON, as stored
	names          any    // the same, or nil for NULL: no limit
}

// tokenAnswers is what a token gets: for the reads the status, or the names
// of the zones and records it sees; for the changes the status.
type tokenAnswers struct {
	listZones, readZone1, listRecords1, readZone2, readZone0         string
	addTXT, addA, updateTXT, updateA, deleteTXT, deleteA, deleteTXT2 int
	addUnknown, updateUnknown, deleteUnknown                         int // record type 99
}

// answersForRows starts a proxy with a scoped token that has these
// permissions, and returns what the token gets.
func answersForRows(t *testing.T, rows []permissionRow) tokenAnswers {
	t.Helper()
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	zones, txt, a, unknown := []int64{0}, []int64{0}, []int64{0}, []int64{0}
	for n := 1; n <= 2; n++ {
		records := []mockbunny.Record{
			{Type: txtType, Name: fmt.Sprintf("txt%d", n), Value: "v"},
			{Type: aType, Name: fmt.Sprintf("a%d", n), Value: "192.0.2.7"},
			{Type: 99, Name: fmt.Sprintf("unknown%d", n), Value: "v"},
		}
		zones = append(zones, mock.AddZoneWithRecords(fmt.Sprintf("zone%d.example", n), records))
		txt, a, unknown = append(txt, records[0].ID), append(a, records[1].ID), append(unknown, records[2].ID)
	}

	path := filepath.Join(t.TempDir(), "proxy.db")
	seed, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.CreateToken(t.Context(), "admin", true, auth.HashToken("admin")); err != nil {
		t.Fatal(err)
	}
	token, err := seed.CreateToken(t.Context(), "scoped", false, auth.HashToken("scoped"))
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO permissions (token_id, zone_id, allowed_actions, record_types, record_names)
			VALUES (?, ?, ?, ?, ?)`, token.ID, zones[row.zone], row.actions, row.types, row.names); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	c, err := initializeComponents(&config.Config{LogLevel: "error", DatabasePath: path, BunnyAPIURL: mock.URL(), BunnyAPIKey: matrixMasterKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })

	do := func(method, path, body string) (int, []byte) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("AccessKey", "scoped")
		w := httptest.NewRecorder()
		c.mainRouter.ServeHTTP(w, req)
		return w.Code, w.Body.Bytes()
	}
	read := func(path string) string {
		status, body := do(http.MethodGet, path, "")
		if status != http.StatusOK {
			return fmt.Sprint(status)
		}
		var v any
		if err := json.Unmarshal(body, &v); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, body)
		}
		names := domainsAndNames(v)
		slices.Sort(names)
		return strings.Join(names, " ")
	}
	change := func(method, path, body string) int {
		status, _ := do(method, path, body)
		return status
	}
	zone := func(n int) string { return fmt.Sprintf("/dnszone/%d", zones[n]) }
	record := func(n int, id int64) string { return fmt.Sprintf("%s/records/%d", zone(n), id) }

	// The fields are evaluated from top to bottom: reads first, deletes last.
	return tokenAnswers{
		listZones:    read("/dnszone"),
		readZone1:    read(zone(1)),
		listRecords1: read(zone(1) + "/records"),
		readZone2:    read(zone(2)),
		readZone0:    read(zone(0)),
		addTXT:       change(http.MethodPut, zone(1)+"/records", txtBody("new")),
		addA:         change(http.MethodPut, zone(1)+"/records", aBody("new")),
		updateTXT:    change(http.MethodPost, record(1, txt[1]), `{"Value":"w"}`),
		updateA:      change(http.MethodPost, record(1, a[1]), `{"Value":"192.0.2.8"}`),
		deleteTXT:    change(http.MethodDelete, record(1, txt[1]), ""),
		deleteA:      change(http.MethodDelete, record(1, a[1]), ""),
		deleteTXT2:   change(http.MethodDelete, record(2, txt[2]), ""),

		addUnknown:    change(http.MethodPut, zone(1)+"/records", `{"Type":99,"Name":"new","Value":"v"}`),
		updateUnknown: change(http.MethodPost, record(1, unknown[1]), `{"Value":"w"}`),
		deleteUnknown: change(http.MethodDelete, record(1, unknown[1]), ""),
	}
}

// domainsAndNames returns the values of all Domain and Name fields in v.
func domainsAndNames(v any) []string {
	var found []string
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			found = append(found, domainsAndNames(item)...)
		}
	case map[string]any:
		for key, value := range v {
			if s, ok := value.(string); ok && (key == "Domain" || key == "Name") {
				found = append(found, s)
			}
			found = append(found, domainsAndNames(value)...)
		}
	}
	return found
}

func TestInvalidPermissionRows(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	const (
		all = `["list_records","add_record","update_record","delete_record"]`
		txt = `["TXT"]`
	)
	// Without a permission a token only gets an empty list of zones.
	nothing := tokenAnswers{"", "403", "403", "403", "403", 403, 403, 403, 403, 403, 403, 403, 403, 403, 403}
	// TXT records in zone 1, with every action.
	normal := tokenAnswers{"txt1 zone1.example", "txt1 zone1.example", "txt1", "403", "403", 201, 403, 204, 404, 204, 404, 403, 403, 404, 404}

	// The zone, but no record in it. A change that names no record name gets
	// as far as the search for the record.
	noNames := tokenAnswers{"zone1.example", "zone1.example", "", "403", "403", 403, 403, 404, 404, 404, 404, 403, 403, 404, 404}

	for _, tc := range []struct {
		name string
		rows []permissionRow
		want tokenAnswers
	}{
		{"valid row", []permissionRow{{1, all, txt, nil}}, normal},
		{"no row", nil, nothing},
		// Was: GET /dnszone listed every zone of the account, with the
		// records of these types, or of all types without one.
		{"zone 0", []permissionRow{{0, all, txt, nil}}, nothing},
		{"zone 0 without types", []permissionRow{{0, all, `[]`, nil}}, nothing},
		{"zone 0 next to a valid row", []permissionRow{{0, all, `["A"]`, nil}, {1, all, txt, nil}}, normal},
		// Was: the token saw all records of the zone and could delete them.
		{"no types", []permissionRow{{1, all, `[]`, nil}},
			tokenAnswers{"zone1.example", "zone1.example", "", "403", "403", 403, 403, 403, 403, 404, 404, 403, 403, 403, 404}},
		{"types null", []permissionRow{{1, all, `null`, nil}},
			tokenAnswers{"zone1.example", "zone1.example", "", "403", "403", 403, 403, 403, 403, 404, 404, 403, 403, 403, 404}},
		// Accepted by versions up to 2026.11.1. Was: the token saw, changed
		// and deleted records of a type that the proxy does not know, whose
		// name is empty too.
		{"empty type", []permissionRow{{1, all, `[""]`, nil}},
			tokenAnswers{"zone1.example", "zone1.example", "", "403", "403", 403, 403, 403, 403, 404, 404, 403, 403, 403, 404}},
		{"empty type next to a valid one", []permissionRow{{1, all, `["","TXT"]`, nil}}, normal},
		// As before: every permission lets the token read the zone itself.
		{"no actions", []permissionRow{{1, `[]`, txt, nil}},
			tokenAnswers{"txt1 zone1.example", "txt1 zone1.example", "403", "403", "403", 403, 403, 403, 403, 403, 403, 403, 403, 403, 403}},
		{"no actions and no types", []permissionRow{{1, `[]`, `[]`, nil}},
			tokenAnswers{"zone1.example", "zone1.example", "403", "403", "403", 403, 403, 403, 403, 403, 403, 403, 403, 403, 403}},
		{"names empty", []permissionRow{{1, all, txt, `[]`}}, noNames},
		{"names null", []permissionRow{{1, all, txt, `null`}}, noNames},
		{"names empty text", []permissionRow{{1, all, txt, ``}}, noNames},
		{"names broken", []permissionRow{{1, all, txt, `["txt1","new"`}}, noNames},
		{"names with a number", []permissionRow{{1, all, txt, `["txt1","new",1]`}}, noNames},
		{"names as one text", []permissionRow{{1, all, txt, `"txt1"`}}, noNames},
		{"names that the API refuses", []permissionRow{{1, all, txt, `["","*.*",".*","txt1 "," new","*new"]`}}, noNames},
		{"valid names", []permissionRow{{1, all, txt, `["txt1","new"]`}}, normal},
		{"valid names next to others", []permissionRow{{1, all, txt, `["","txt1","new"]`}}, normal},
		{"names do not open other types", []permissionRow{{1, all, txt, `["txt1","new","a1","unknown1"]`}}, normal},
		{"names of a second permission do not count", []permissionRow{{1, all, txt, `["other"]`}, {1, all, txt, nil}}, noNames},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answersForRows(t, tc.rows); got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// TestInvalidPermissionValuesAreRefused: the admin API stores no permission
// with an empty or unknown value, wherever it is in the list.
func TestInvalidPermissionValuesAreRefused(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	const list, txt = `["list_records"]`, `["TXT"]`
	for _, tc := range []struct{ actions, types, message string }{
		{list, `[""]`, `Invalid record type: ""`},
		{list, `["","TXT"]`, `Invalid record type: ""`},
		{list, `["TXT",""]`, `Invalid record type: ""`},
		{list, `["","SPF"]`, `Invalid record type: ""`},
		{list, `["TXT","TXXT"]`, `Invalid record type: "TXXT"`},
		{`[""]`, txt, `Invalid action: ""`},
		{`["list_records",""]`, txt, `Invalid action: ""`},
		{`["","create_zone"]`, txt, `Invalid action: ""`},
	} {
		for path, body := range map[string]string{
			"/admin/api/tokens": fmt.Sprintf(`{"name":"new","zones":[%d],"actions":%s,"record_types":%s}`, e.otherZone, tc.actions, tc.types),
			fmt.Sprintf("/admin/api/tokens/%d/permissions", e.scopedTokenID): fmt.Sprintf(
				`{"zone_id":%d,"allowed_actions":%s,"record_types":%s}`, e.otherZone, tc.actions, tc.types),
		} {
			status, answer := e.do(roleAdmin, http.MethodPost, path, body)
			var got struct{ Message string }
			if err := json.Unmarshal(answer, &got); err != nil || status != http.StatusBadRequest || got.Message != tc.message {
				t.Errorf("POST %s %s: %d %s, want 400 %s", path, body, status, answer, tc.message)
			}
		}
	}
}
