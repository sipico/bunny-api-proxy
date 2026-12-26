package bunny

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// redirecting returns the URL of a server that redirects to another one, and
// the number of requests that this other one received.
func redirecting(t *testing.T) (url string, received *atomic.Int32) {
	t.Helper()
	received = new(atomic.Int32)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received.Add(1)
		_, _ = io.WriteString(w, `{"Id":1}`)
	}))
	t.Cleanup(other.Close)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	return first.URL, received
}

// TestClient_NoRedirects: no HTTP client makes the Client follow a redirect,
// neither the default one nor the caller's.
func TestClient_NoRedirects(t *testing.T) {
	t.Parallel()
	followAll := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	for name, opts := range map[string][]Option{
		"default client":  nil,
		"caller's client": {WithHTTPClient(followAll)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			url, received := redirecting(t)
			c := NewClient("key", append(opts, WithBaseURL(url))...)
			_, readErr := c.GetZone(context.Background(), 1)
			_, writeErr := c.AddRecord(context.Background(), 1, &AddRecordRequest{})
			for _, err := range []error{readErr, writeErr} {
				var redirect *UnusableStatusError
				if !errors.As(err, &redirect) || redirect.StatusCode != http.StatusTemporaryRedirect {
					t.Errorf("error %v, want an *UnusableStatusError with status 307", err)
				}
			}
			if n := received.Load(); n != 0 {
				t.Errorf("the other server received %d requests", n)
			}
		})
	}
	if http.DefaultClient.CheckRedirect != nil || followAll.CheckRedirect(nil, nil) != nil {
		t.Error("the given HTTP client was changed")
	}
}

// TestClient_CompressedAnswerSize: the limit is for the size in memory, not
// for the bytes on the network.
func TestClient_CompressedAnswerSize(t *testing.T) {
	t.Parallel()
	var small bytes.Buffer
	zw := gzip.NewWriter(&small)
	if _, err := zw.Write(make([]byte, MaxResponseSize+1)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(small.Bytes())
	}))
	defer srv.Close()
	_, err := NewClient("key", WithBaseURL(srv.URL)).ExportRecords(context.Background(), 1)
	var tooLarge *TooLargeError
	if !errors.As(err, &tooLarge) {
		t.Errorf("error %v, want a *TooLargeError", err)
	}
}

// TestLoggingTransport_BrokenBody: when the body breaks off, the caller gets
// the status, what was read and the error, at every log level. The body is
// closed when the caller closes it; an open one keeps its connection.
func TestLoggingTransport_BrokenBody(t *testing.T) {
	t.Parallel()
	cause := errors.New("stream error")
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var logs bytes.Buffer
		body := &bodyTracker{Reader: io.MultiReader(strings.NewReader("begin"), brokenReader{cause})}
		lt := &LoggingTransport{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: body}, nil
			}),
			Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level})),
		}
		resp, err := lt.RoundTrip(httptest.NewRequest(http.MethodGet, "https://api.bunny.net/dnszone", nil))
		if err != nil {
			t.Errorf("%v: error %v, want the answer", level, err)
			continue
		}
		read, err := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusTooManyRequests || string(read) != "begin" || !errors.Is(err, cause) {
			t.Errorf("%v: status %d, body %q, error %v", level, resp.StatusCode, read, err)
		}
		_ = resp.Body.Close()
		if !body.closed {
			t.Errorf("%v: the body is not closed", level)
		}
		if want := `"body":"begin (broke off: stream error)"`; strings.Contains(logs.String(), want) != (level == slog.LevelDebug) {
			t.Errorf("%v: log %s, want %s only at debug level", level, logs.String(), want)
		}
	}
}
