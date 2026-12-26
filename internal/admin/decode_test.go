package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDecodeStrict tests which bodies are refused. What it means for a token is
// tested through the real stack in cmd/bunny-api-proxy.
func TestDecodeStrict(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		`{"zone_id":1,"record_names":["a","a"]}`: "",
		`{"ZONE_ID":1}`:                          "",
		`{}`:                                     "",
		`null`:                                   "",
		`{"zone_id":1,"record_name":["a"]}`:      `Unknown field \"record_name\"`,
		`{"zone_id":1,"zone_id":1}`:              `Field \"zone_id\" is there more than once`,
		`{"zone_id":1,"x":1,"zone_id":1}`:        `Unknown field \"x\"`,
		`{"zone_id":"1"}`:                        "Invalid JSON in request body",
		`{"zone_id":1`:                           "Invalid JSON in request body",
		"{\"zone_id\":1}\n":                      "",
		`{"zone_id":1} trailing`:                 "Invalid JSON in request body",
		``:                                       "Invalid JSON in request body",
	} {
		w := httptest.NewRecorder()
		ok := decodeStrict(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &AddPermissionRequest{})
		if ok != (want == "") || !strings.Contains(w.Body.String(), want) || ok != (w.Body.Len() == 0) || !ok && w.Code != http.StatusBadRequest {
			t.Errorf("%s: %v, %d %s, want %q", body, ok, w.Code, w.Body, want)
		}
	}
}
