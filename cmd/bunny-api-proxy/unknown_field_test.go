package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestAdminAPI_UnknownField: a misspelled or repeated field must not give a
// token more access than was asked for, above all with record_names. The
// answer names the field, and nothing is stored.
func TestAdminAPI_UnknownField(t *testing.T) {
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	list := "/admin/api/tokens"
	one := fmt.Sprintf("/admin/api/tokens/%d", e.scopedTokenID)
	stored := func() string {
		_, all := e.do(roleAdmin, http.MethodGet, list, "")
		_, token := e.do(roleAdmin, http.MethodGet, one, "")
		return string(all) + string(token)
	}
	before := stored()

	for _, request := range []struct{ path, fields string }{
		{list, fmt.Sprintf(`"name":"new","zones":[%d],"actions":["list_records"],"record_types":["TXT"]`, e.otherZone)},
		{one + "/permissions", fmt.Sprintf(`"zone_id":%d,"allowed_actions":["list_records"],"record_types":["TXT"]`, e.otherZone)},
	} {
		for _, tc := range []struct{ fields, field string }{
			{`"record_name":["a"]`, "record_name"},
			{`"recordNames":["a"]`, "recordNames"},
			{`"record_names ":["a"]`, "record_names "},
			{`"record_names":["a"],"record_names":null`, "record_names"},
			{`"record_names":["a"],"Record_Names":null`, "Record_Names"},
			{`"record_names":["a"],"record_name\u017f":null`, "record_nameſ"}, // encoding/json reads this s too
			{`"record_types":["A"]`, "record_types"},
		} {
			status, body := e.do(roleAdmin, http.MethodPost, request.path, "{"+request.fields+","+tc.fields+"}")
			if status != http.StatusBadRequest || !strings.Contains(string(body), `\"`+tc.field+`\"`) {
				t.Errorf("POST %s with %s: %d %s, want 400 with the name of the field", request.path, tc.fields, status, body)
			}
		}
		// Also a second value after a complete one: it could be the limit.
		for _, body := range []string{"", "{", "[]", "{" + request.fields + `,"record_names":"a"}`,
			"{" + request.fields + `}{"record_names":["a"]}`, "{" + request.fields + "} trailing", "{" + request.fields + "}}"} {
			if status, answer := e.do(roleAdmin, http.MethodPost, request.path, body); status != http.StatusBadRequest || !strings.Contains(string(answer), "Invalid JSON in request body") {
				t.Errorf("POST %s with %s: %d %s", request.path, body, status, answer)
			}
		}
	}
	if after := stored(); after != before {
		t.Errorf("stored before: %s\nafter: %s", before, after)
	}
}
