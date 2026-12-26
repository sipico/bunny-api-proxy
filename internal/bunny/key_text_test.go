package bunny

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestClient_KeyInErrorText: the client's own key is replaced in every text of
// an error. Without a key, or with a very short one, the text stays as it is.
func TestClient_KeyInErrorText(t *testing.T) {
	t.Parallel()
	const uuids = "0a1b2c3d-1111-2222-3333-0123456789ab4c5d6e7f-4444-5555-6666-0123456789ab"
	for _, tc := range []struct{ name, key, text, want string }{
		{"key of an account", uuids, "x" + strings.ToUpper(uuids) + "y", "x[REDACTED]y"},
		{"only a part", uuids, uuids[:36], uuids[:36]},
		{"no key", "", "a text", "a text"},
		{"15 characters", "0123456789abcde", "0123456789abcde", "0123456789abcde"},
		{"16 characters", "0123456789abcdef", "0123456789abcdef", "[REDACTED]"},
		{"only spaces", "  ", "a  text", "a  text"},
		{"spaces around it are not sent", " k.e*y$1-23456789 ", "a k.e*y$1-23456789, kxey", "a [REDACTED], kxey"},
		{"not UTF-8", "k\xffy-0123456789abc", "a text", "a text"},
	} {
		for status, body := range map[int]string{
			http.StatusBadRequest:          `{"ErrorKey":"TEXT","Field":"TEXT","Message":"TEXT"}`,
			http.StatusForbidden:           `{"ErrorKey":"TEXT","Field":"TEXT","Message":"TEXT"}`,
			http.StatusInternalServerError: `{"ErrorKey":"TEXT","Field":"TEXT","Message":"TEXT"}`,
			http.StatusConflict:            `{"ErrorKey":"TEXT"}`,
		} {
			client := NewClient(tc.key, WithHTTPClient(&http.Client{Transport: &mockRoundTripper{response: &http.Response{
				StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(strings.ReplaceAll(body, "TEXT", tc.text))),
			}}}))
			_, err := client.GetZone(t.Context(), 1)
			var got []string
			if apiErr, ok := errors.AsType[*APIError](err); ok {
				got = []string{apiErr.ErrorKey, apiErr.Field, apiErr.Message}
			} else if unexpected, ok := errors.AsType[*UnexpectedStatusError](err); ok {
				got = []string{unexpected.ErrorKey}
			}
			if want := strings.Count(body, "TEXT"); len(got) != want {
				t.Fatalf("%s, HTTP %d: error %v with texts %q, want %d", tc.name, status, err, got, want)
			}
			for _, text := range got {
				if text != tc.want {
					t.Errorf("%s, HTTP %d: text %q, want %q", tc.name, status, text, tc.want)
				}
			}
		}
	}
}
