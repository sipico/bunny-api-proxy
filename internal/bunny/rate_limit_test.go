package bunny

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
)

func TestCheckedRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the clock starts on 1 January 2000
		for given, want := range map[string]string{
			"":      "",
			"0":     "0",
			"30":    "30",
			"0030":  "30",
			"86400": "86400",
			// More than a day, also more than any integer type holds.
			"86401":                   "",
			"9223372037":              "",
			"18446744073709551617":    "",
			"99999999999999999999999": "",
			"-1":                      "",
			"+5":                      "",
			"1.5":                     "",
			"1_0":                     "",
			"0x10":                    "",
			"\u0663\u0660":            "", // digits, but not ASCII
			"30 seconds":              "",
			"soon":                    "",
			// The three date formats of HTTP; the answer has the usual one.
			"Sat, 01 Jan 2000 00:01:00 GMT":    "Sat, 01 Jan 2000 00:01:00 GMT",
			"Saturday, 01-Jan-00 00:01:00 GMT": "Sat, 01 Jan 2000 00:01:00 GMT",
			"Sat Jan  1 00:01:00 2000":         "Sat, 01 Jan 2000 00:01:00 GMT",
			"Fri, 31 Dec 1999 23:59:00 GMT":    "Fri, 31 Dec 1999 23:59:00 GMT", // over already
			"Mon, 03 Jan 2000 00:00:00 GMT":    "",                              // more than a day
			"Fri, 31 Dec 9999 23:59:59 GMT":    "",
			"Sat, 32 Jan 2000 00:01:00 GMT":    "",
			"2000-01-01T00:01:00Z":             "",
		} {
			if got := checkedRetryAfter(given); got != want {
				t.Errorf("checkedRetryAfter(%q) = %q, want %q", given, got, want)
			}
		}
	})
}

// TestRateLimitError: a 429 is a *RateLimitError, whatever its body, and is
// not taken for a refused key.
func TestRateLimitError(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "<html>", `{"ErrorKey":"x","Message":"slow down"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
		}))
		_, err := NewClient("key", WithBaseURL(srv.URL)).GetZone(t.Context(), 1)
		srv.Close()
		var limited *RateLimitError
		if !errors.As(err, &limited) || limited.RetryAfter != "7" || errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) {
			t.Errorf("body %q: got %T %v", body, err, err)
		} else if err.Error() != "bunny: too many requests (status 429)" {
			t.Errorf("text %q", err)
		}
	}
}
