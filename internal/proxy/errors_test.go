package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/middleware"
)

// TestWriteBunnyError_Answers checks what a client gets for each error,
// except a 403: see refused_key_test.go. The
// answers with "%s" must say if something may have changed at bunny.net, the
// others must not.
func TestWriteBunnyError_Answers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		err    error
		status int
		text   string
	}{
		{"token refused by the second check", &auth.RefusedError{Status: http.StatusUnauthorized, Reason: auth.ReasonInvalid, Message: "invalid API key", Log: "token deleted"},
			http.StatusUnauthorized, "invalid API key"},
		{"not found", bunny.ErrNotFound, http.StatusNotFound, "resource not found"},
		{"own key refused", bunny.ErrUnauthorized, http.StatusBadGateway, "upstream authentication failed"},
		{"too many requests", &bunny.RateLimitError{}, http.StatusTooManyRequests,
			"bunny.net limits the number of requests. Wait before you try again."},
		{"no answer in time", context.DeadlineExceeded, http.StatusGatewayTimeout, "bunny.net did not answer in time. %s"},
		{"no answer in time, by the network", &url.Error{Op: "Put", URL: "https://api.bunny.net", Err: os.ErrDeadlineExceeded}, http.StatusGatewayTimeout,
			"bunny.net did not answer in time. %s"},
		{"server error", &bunny.ServerError{StatusCode: 503}, http.StatusBadGateway, "bunny.net returned an error (HTTP 503). %s"},
		{"server error with a text", &bunny.APIError{StatusCode: 500, Message: "secret"}, http.StatusBadGateway,
			"bunny.net returned an error (HTTP 500). %s"},
		{"connection broke", &url.Error{Op: "Put", URL: "https://api.bunny.net", Err: errors.New("connection reset")}, http.StatusBadGateway,
			"could not reach bunny.net or the connection broke. %s"},
		{"redirect", &bunny.UnusableStatusError{StatusCode: 302}, http.StatusBadGateway, "bunny.net returned an unexpected answer (HTTP 302). %s"},
		{"answer too large", &bunny.TooLargeError{StatusCode: 200}, http.StatusBadGateway, "the answer from bunny.net is larger than 32 MiB. %s"},
		{"answer not readable", &bunny.UnreadableAnswerError{StatusCode: 201, Err: errors.New("secret")}, http.StatusBadGateway,
			"the answer from bunny.net (HTTP 201) is not readable. %s"},
		{"400 without a text", &bunny.UnexpectedStatusError{StatusCode: 400}, http.StatusBadRequest, "bunny.net refused the request (HTTP 400)."},
		{"409 without a text", &bunny.UnexpectedStatusError{StatusCode: 409}, http.StatusConflict, "bunny.net refused the request (HTTP 409)."},
		{"413 without a text", &bunny.UnexpectedStatusError{StatusCode: 413}, http.StatusRequestEntityTooLarge, "bunny.net refused the request (HTTP 413)."},
		{"415 without a text", &bunny.UnexpectedStatusError{StatusCode: 415}, http.StatusUnsupportedMediaType, "bunny.net refused the request (HTTP 415)."},
		{"422 without a text", &bunny.UnexpectedStatusError{StatusCode: 422}, http.StatusUnprocessableEntity, "bunny.net refused the request (HTTP 422)."},
		{"408 is not about the client", &bunny.UnexpectedStatusError{StatusCode: 408}, http.StatusBadGateway,
			"bunny.net returned an unexpected answer (HTTP 408). %s"},
		{"refused with a text", &bunny.APIError{StatusCode: 400, Message: "Invalid TTL"}, http.StatusBadRequest, "Invalid TTL"},
		{"error with a status of a success", &bunny.APIError{StatusCode: 200, ErrorKey: "wrong_zone", Message: "secret"}, http.StatusBadGateway,
			"bunny.net returned an unexpected answer (HTTP 200). %s"},
		{"unknown error", errors.New("secret"), http.StatusInternalServerError, "internal server error"},
	} {
		for _, result := range []string{mayHaveBeenApplied, nothingChanged} {
			t.Run(tt.name+"/"+result, func(t *testing.T) {
				t.Parallel()
				w := httptest.NewRecorder()
				r := newTestRequest(http.MethodPut, "/dnszone/1/records", nil, nil)
				writeBunnyError(w, r, fmt.Errorf("cause: %w", tt.err), result)
				checkError(t, w, tt.status, strings.ReplaceAll(tt.text, "%s", result))
			})
		}
	}
}

// TestWriteBunnyError_Recheck: the second check of the token comes before a
// change is sent. Only a delete can have been sent before, because it is
// repeated after an error.
func TestWriteBunnyError_Recheck(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, method string
		err          error
		status       int
		text         string
	}{
		{"add", http.MethodPut, auth.ErrRecheck, http.StatusInternalServerError, "internal error. " + nothingChanged},
		{"add, no time left", http.MethodPut, errors.Join(auth.ErrRecheck, context.DeadlineExceeded),
			http.StatusGatewayTimeout, "the request took too long. " + nothingChanged},
		{"delete", http.MethodDelete, auth.ErrRecheck, http.StatusInternalServerError, "internal error. " + mayHaveBeenApplied},
		{"delete, no time left", http.MethodDelete, errors.Join(auth.ErrRecheck, context.DeadlineExceeded),
			http.StatusGatewayTimeout, "the request took too long. " + mayHaveBeenApplied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			handleBunnyError(w, newTestRequest(tt.method, "/dnszone/1/records/2", nil, nil), tt.err)
			checkError(t, w, tt.status, tt.text)
		})
	}
}

// TestWriteBunnyError_RetryAfter: the client learns how long to wait, if
// bunny.net says so.
func TestWriteBunnyError_RetryAfter(t *testing.T) {
	t.Parallel()
	for _, wait := range []string{"30", ""} {
		w := httptest.NewRecorder()
		handleBunnyError(w, newTestRequest(http.MethodGet, "/dnszone", nil, nil), &bunny.RateLimitError{RetryAfter: wait})
		got, sent := w.Header()["Retry-After"]
		if sent != (wait != "") || sent && got[0] != wait {
			t.Errorf("Retry-After = %v, want %q", got, wait)
		}
	}
}

// TestWriteBodyError: a body that is too large has its own status.
func TestWriteBodyError(t *testing.T) {
	t.Parallel()
	r := newTestRequest(http.MethodPut, "/", nil, nil)
	w := httptest.NewRecorder()
	writeBodyError(w, r, fmt.Errorf("read: %w", &http.MaxBytesError{Limit: 1 << 20}))
	checkError(t, w, http.StatusRequestEntityTooLarge, "the request body is larger than 1048576 bytes")
	w = httptest.NewRecorder()
	writeBodyError(w, r, errors.New("secret"))
	checkError(t, w, http.StatusBadRequest, "invalid request body")
	ctx, leave := context.WithCancel(t.Context())
	leave()
	w = httptest.NewRecorder()
	writeBodyError(w, r.WithContext(ctx), ctx.Err())
	if w.Code != middleware.StatusClientClosedRequest {
		t.Errorf("client gone: status %d", w.Code)
	}
	w = httptest.NewRecorder()
	writeBodyError(w, r, context.DeadlineExceeded)
	checkError(t, w, http.StatusServiceUnavailable, "The request took too long. Nothing was changed. Try again later.")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no time left: no Retry-After")
	}
}

// checkError checks the status and the whole body of an error answer.
func checkError(t *testing.T, w *httptest.ResponseRecorder, status int, text string) {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("answer %q: %v", w.Body, err)
	}
	if w.Code != status || len(body) != 1 || body["error"] != text {
		t.Errorf("answer %d %v, want %d %q", w.Code, body, status, text)
	}
}
