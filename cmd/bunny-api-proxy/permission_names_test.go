package main

// The JSON names in the answers of the admin API about permissions, through the
// complete router. They are compared as text: Go ignores upper and lower case
// when it reads JSON into a struct, so such a test does not see a wrong name.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

// permissionAnswers returns the answers about the scoped token of the matrix,
// by request. The last one adds a permission.
func permissionAnswers(t *testing.T) (e *matrixEnv, answers map[string]string) {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e = newMatrixEnv(t)
	answers = map[string]string{}
	token := fmt.Sprintf("/admin/api/tokens/%d", e.scopedTokenID)
	for _, req := range []struct {
		name, role, method, path, body string
		status                         int
	}{
		{"GET whoami", roleScoped, http.MethodGet, "/admin/api/whoami", "", http.StatusOK},
		{"GET token", roleAdmin, http.MethodGet, token, "", http.StatusOK},
		{"POST permissions", roleAdmin, http.MethodPost, token + "/permissions",
			fmt.Sprintf(`{"zone_id":%d,"allowed_actions":["list_records"],"record_types":["A"]}`, e.otherZone), http.StatusCreated},
	} {
		status, body := e.do(req.role, req.method, req.path, req.body)
		if status != req.status {
			t.Fatalf("%s: %d %s, want %d", req.name, status, body, req.status)
		}
		answers[req.name] = strings.TrimSpace(string(body))
	}
	return e, answers
}

func TestPermissionNames_Answers(t *testing.T) {
	e, answers := permissionAnswers(t)
	permission := fmt.Sprintf(`{"id":%d,"zone_id":%d,"allowed_actions":["list_records","add_record","update_record","delete_record"],"record_types":["TXT"]}`,
		e.scopedPermID, e.allowedZone)
	for name, want := range map[string]string{
		"GET whoami":       `"permissions":[` + permission + `]`,
		"GET token":        `"permissions":[` + permission + `]`,
		"POST permissions": fmt.Sprintf(`,"zone_id":%d,"allowed_actions":["list_records"],"record_types":["A"]}`, e.otherZone),
	} {
		if !strings.Contains(answers[name], want) {
			t.Errorf("%s: %s\nwant in it: %s", name, answers[name], want)
		}
	}
}

// TestPermissionNames_Docs: the examples in the documentation have the same
// names as the real answers.
func TestPermissionNames_Docs(t *testing.T) {
	_, answers := permissionAnswers(t)
	for _, tc := range []struct{ file, before, answer string }{
		{"docs/API.md", "**Example Response (Scoped Token):**\n", "GET whoami"},
		{"docs/API.md", "#### GET /admin/api/tokens/{id}\n", "GET token"},
		{"README.md", "Response for scoped token:\n", "GET whoami"},
		{"README.md", "#### GET /admin/api/tokens/{id}\n", "GET token"},
		{"README.md", "#### POST /admin/api/tokens/{id}/permissions\n", "POST permissions"},
	} {
		file, err := os.ReadFile("../../" + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		_, section, found := strings.Cut(string(file), tc.before)
		section, _, _ = strings.Cut(section, "\n#### ")
		_, example, _ := strings.Cut(section, "```json\n")
		example, _, _ = strings.Cut(example, "```")
		if !found || example == "" {
			t.Errorf("%s has no example after %q", tc.file, tc.before)
			continue
		}
		if got, want := jsonNames(t, example), jsonNames(t, answers[tc.answer]); !slices.Equal(got, want) {
			t.Errorf("%s, example of %s has the names %v, the answer %v", tc.file, tc.answer, got, want)
		}
	}
}

// jsonNames returns all names in a JSON text, sorted, nested ones as "a.b".
func jsonNames(t *testing.T, text string) []string {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	names := map[string]bool{}
	var collect func(prefix string, value any)
	collect = func(prefix string, value any) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				collect(prefix, item)
			}
		case map[string]any:
			for name, item := range v {
				names[prefix+name] = true
				collect(prefix+name+".", item)
			}
		}
	}
	collect("", value)
	return slices.Sorted(maps.Keys(names))
}
