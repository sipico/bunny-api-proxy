package main

// A token has at most one permission for a zone (issue #475), through the
// real stack. Databases of older versions can have more: the first one counts.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/storage"
	"github.com/sipico/bunny-api-proxy/internal/testutil/mockbunny"
)

// TestSecondPermission_Refused: nothing is stored and bunny.net is not asked.
// An invalid request gets 400, also when it is for a zone the token has.
func TestSecondPermission_Refused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", func(_ http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request to bunny.net: %s %s", r.Method, r.URL)
		})
		const permissions = "/admin/api/tokens/2/permissions" // of the scoped token, which has zone 1
		for _, tc := range []struct {
			name, path, body string
			want             int
			parts            []string
		}{
			{"second permission", permissions, newPermissionBody(1), http.StatusConflict,
				[]string{`"duplicate_permission"`, "zone 1", "Delete"}},
			{"invalid second permission", permissions, `{"zone_id":1,"allowed_actions":["add_record"],"record_types":["txt"]}`,
				http.StatusBadRequest, []string{"Invalid record type"}},
			{"same zone twice in a new token", "/admin/api/tokens", newTokenBody(7, 8, 7), http.StatusBadRequest,
				[]string{`"invalid_request"`, "Zone 7"}},
		} {
			status, body, err := p.do(t, p.admin, http.MethodPost, tc.path, tc.body)
			if err != nil || status != tc.want {
				t.Errorf("%s: %d %s (%v), want %d", tc.name, status, body, err, tc.want)
			}
			for _, part := range tc.parts {
				if !strings.Contains(body, part) {
					t.Errorf("%s: %q is not in the answer %s", tc.name, part, body)
				}
			}
		}
		if tokens, err := p.store.ListTokens(t.Context()); err != nil || len(tokens) != 2 {
			t.Errorf("%d tokens (%v), want the 2 from before", len(tokens), err)
		}
		if perms, err := p.store.GetPermissionsForToken(t.Context(), 2); err != nil || len(perms) != 1 {
			t.Errorf("%d permissions (%v), want the 1 from before", len(perms), err)
		}
	})
}

// TestSecondPermission_AtTheSameTime: all requests wait for the same check at
// bunny.net, so each one finds no permission before it. Only one may be stored.
func TestSecondPermission_AtTheSameTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newTimeoutProxy(t, "error", answerAfter(time.Second, http.StatusOK, `{"Id":5}`))
		const requests = 5
		statuses := make(chan int, requests)
		for range requests {
			go func() {
				status, _, _ := p.do(t, p.admin, http.MethodPost, "/admin/api/tokens/2/permissions", newPermissionBody(5))
				statuses <- status
			}()
		}
		got := map[int]int{}
		for range requests {
			got[<-statuses]++
		}
		if got[http.StatusCreated] != 1 || got[http.StatusConflict] != requests-1 {
			t.Errorf("answers (status: number) %v, want one 201 and %d times 409", got, requests-1)
		}
		if perms, err := p.store.GetPermissionsForToken(t.Context(), 2); err != nil || len(perms) != 2 {
			t.Errorf("%d permissions (%v), want 2: zone 1 and zone 5", len(perms), err)
		}
	})
}

// TestSecondPermission_DeleteThenAdd: the documented way to change a permission.
func TestSecondPermission_DeleteThenAdd(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	addA := func() int {
		status, _ := e.do(roleScoped, http.MethodPut, fmt.Sprintf("/dnszone/%d/records", e.allowedZone), aBody("www"))
		return status
	}
	readZone := func() int {
		status, _ := e.do(roleScoped, http.MethodGet, fmt.Sprintf("/dnszone/%d", e.allowedZone), "")
		return status
	}
	if status := addA(); status != http.StatusForbidden {
		t.Fatalf("A record with a TXT permission: %d, want 403", status)
	}
	permissions := fmt.Sprintf("/admin/api/tokens/%d/permissions", e.scopedTokenID)
	if status, body := e.do(roleAdmin, http.MethodDelete, fmt.Sprintf("%s/%d", permissions, e.scopedPermID), ""); status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", status, body)
	}
	if status := readZone(); status != http.StatusForbidden {
		t.Errorf("zone without a permission: %d, want 403", status)
	}
	wider := fmt.Sprintf(`{"zone_id":%d,"allowed_actions":["add_record"],"record_types":["TXT","A"]}`, e.allowedZone)
	if status, body := e.do(roleAdmin, http.MethodPost, permissions, wider); status != http.StatusCreated {
		t.Fatalf("add: %d %s", status, body)
	}
	if status := addA(); status != http.StatusCreated {
		t.Errorf("A record after the change: %d, want 201", status)
	}
}

// TestSecondPermission_ExistingRows: a database with several permissions for
// a zone works as before. The first one counts, also for what the token sees;
// the startup log says so once per zone. After the first one is deleted, the
// second one counts.
func TestSecondPermission_ExistingRows(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	mock := mockbunny.New()
	t.Cleanup(mock.Close)
	records := []mockbunny.Record{
		{Type: txtType, Name: "txt", Value: "v"},
		{Type: aType, Name: "a", Value: "192.0.2.7"},
	}
	zone := mock.AddZoneWithRecords("twice.example", records)
	once := mock.AddZone("once.example")

	path := filepath.Join(t.TempDir(), "proxy.db")
	seed, err := storage.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.CreateToken(t.Context(), "admin", true, auth.HashToken("admin")); err != nil {
		t.Fatal(err)
	}
	token, err := seed.CreateToken(t.Context(), "acme-name", false, auth.HashToken("scoped"))
	if err != nil {
		t.Fatal(err)
	}
	// A second token with two permissions for each of many zones.
	many, err := seed.CreateToken(t.Context(), "many", false, auth.HashToken("many"))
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
	// Written with the highest ID first: the ID decides, not the order of writing.
	for _, row := range []struct {
		id, zone int64
		types    string
	}{{13, zone, `["AAAA"]`}, {12, zone, `["A"]`}, {11, once, `["TXT"]`}, {10, zone, `["TXT"]`}} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO permissions (id, token_id, zone_id, allowed_actions, record_types)
			VALUES (?, ?, ?, '["list_records","add_record"]', ?)`, row.id, token.ID, row.zone, row.types); err != nil {
			t.Fatal(err)
		}
	}
	const manyZones = 20
	for i := range 2 * manyZones {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO permissions (id, token_id, zone_id, allowed_actions, record_types)
			VALUES (?, ?, ?, '["add_record"]', '["TXT"]')`, 100+i, many.ID, 5000-i%manyZones); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	logs := captureStdout(t)
	c, err := initializeComponents(&config.Config{LogLevel: "info", DatabasePath: path, BunnyAPIURL: mock.URL(), BunnyAPIKey: matrixMasterKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.store.Close() })

	var warnings []string
	for line := range strings.Lines(logs()) {
		if strings.Contains(line, `"level":"WARN"`) {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1+manyZones {
		t.Fatalf("want %d warnings for the second token and one for the first, got %q", manyZones, warnings)
	}
	// Always in the same order: newest token first, then by the permission that counts.
	for i, line := range warnings[:manyZones] {
		if want := fmt.Sprintf(`"zone_id":%d,"permission_id":%d,`, 5000-i, 100+i); !strings.Contains(line, want) {
			t.Errorf("warning %d: %s is not in the log line %s", i+1, want, line)
		}
	}
	warnings = warnings[manyZones:]
	for _, part := range []string{fmt.Sprintf(`"token_id":%d`, token.ID), fmt.Sprintf(`"zone_id":%d`, zone),
		`"permission_id":10`, `"ignored_permission_ids":[12,13]`} {
		if !strings.Contains(warnings[0], part) {
			t.Errorf("%s is not in the log line %s", part, warnings[0])
		}
	}
	for _, private := range []string{"acme-name", auth.HashToken("scoped")} {
		if strings.Contains(warnings[0], private) {
			t.Errorf("%s is in the log line %s", private, warnings[0])
		}
	}

	do := func(key, method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("AccessKey", key)
		w := httptest.NewRecorder()
		c.mainRouter.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	// wantOnly checks that the token may use records of one type only.
	wantOnly := func(name string) {
		t.Helper()
		recordsPath := fmt.Sprintf("/dnszone/%d/records", zone)
		for recordName, body := range map[string]string{"txt": txtBody("new"), "a": aBody("new")} {
			want := http.StatusForbidden
			if recordName == name {
				want = http.StatusCreated
			}
			if status, answer := do("scoped", http.MethodPut, recordsPath, body); status != want {
				t.Errorf("only %q records allowed: adding %q gave %d %s, want %d", name, recordName, status, answer, want)
			}
		}
		var list struct{ Items []struct{ Name string } }
		status, answer := do("scoped", http.MethodGet, recordsPath, "")
		if err := json.Unmarshal([]byte(answer), &list); status != http.StatusOK || err != nil || len(list.Items) != 2 {
			t.Fatalf("records: %d %s (%v), want %q and new", status, answer, err, name)
		}
		for _, r := range list.Items {
			if r.Name != name && r.Name != "new" {
				t.Errorf("only %q records allowed, but the token sees %q", name, r.Name)
			}
		}
	}
	status, answer := do("scoped", http.MethodGet, "/dnszone", "")
	if l := parseZoneList(t, []byte(answer)); status != http.StatusOK || len(l.Items) != 2 || l.TotalItems != 2 {
		t.Errorf("list of zones: %d %s, want each zone once", status, answer)
	}
	wantOnly("txt")
	permissions := fmt.Sprintf("/admin/api/tokens/%d/permissions", token.ID)
	if status, body := do("admin", http.MethodPost, permissions, newPermissionBody(zone)); status != http.StatusConflict {
		t.Errorf("one more permission: %d %s, want 409", status, body)
	}
	if status, body := do("admin", http.MethodDelete, permissions+"/10", ""); status != http.StatusNoContent {
		t.Fatalf("delete the first permission: %d %s", status, body)
	}
	wantOnly("a")
}
