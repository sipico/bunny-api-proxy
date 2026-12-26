package proxy

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/sipico/bunny-api-proxy/internal/bunny"
)

// TestIsRefused: only an answer that says no means that nothing was changed.
// The whole path is tested by TestRequestLog_ChangeNotConfirmed in
// cmd/bunny-api-proxy.
func TestIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("delete: %w", bunny.ErrNotFound), true},
		{bunny.ErrUnauthorized, true},
		{&bunny.RateLimitError{}, true},
		{&bunny.APIError{StatusCode: 403}, true},
		{&bunny.APIError{StatusCode: 400, Message: "m"}, true},
		{&bunny.UnexpectedStatusError{StatusCode: 422}, true},
		{&bunny.APIError{StatusCode: 408}, false},
		{&bunny.UnexpectedStatusError{StatusCode: 499}, false},
		{&bunny.APIError{StatusCode: 500}, false},
		{&bunny.ServerError{StatusCode: 502}, false},
		{&bunny.UnusableStatusError{StatusCode: 302}, false},
		{&bunny.UnreadableAnswerError{StatusCode: 201}, false},
		{&url.Error{Err: errors.New("connection reset")}, false},
	} {
		if got := isRefused(tc.err); got != tc.want {
			t.Errorf("isRefused(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
