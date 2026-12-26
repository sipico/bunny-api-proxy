package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// TestNewHandler_LongTexts: texts and errors are cut off, except bodies, query
// parameters and stacks.
func TestNewHandler_LongTexts(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", maxValue+1)
	short := long[:maxValue]
	marked := short + "[cut off after 500 bytes]"
	var nilError *json.SyntaxError // its Error method panics
	var logs bytes.Buffer
	slog.New(NewHandler(&logs, slog.LevelInfo, "")).With("caller", long).Info("message",
		"text", long, "limit", short, "error", errors.New(long), "nil_error", nilError,
		"number", 7, "body", long, "query_params", long, "stack", long)

	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("%v: %s", err, logs.String())
	}
	for name, want := range map[string]any{"msg": "message", "level": "INFO", "caller": marked, "text": marked, "limit": short,
		"error": marked, "nil_error": "<nil>", "number": 7.0, "body": long, "query_params": long, "stack": long} {
		if line[name] != want {
			t.Errorf("%s = %v, want %v", name, line[name], want)
		}
	}
}

// TestWith: attributes that are added later are also in the lines of the
// middleware further out, but not in those of another request.
func TestWith(t *testing.T) {
	t.Parallel()
	log := func(ctx context.Context) string {
		var logs bytes.Buffer
		FromContext(ctx, slog.New(slog.NewTextHandler(&logs, nil))).Info("m")
		_, attrs, _ := strings.Cut(strings.TrimSpace(logs.String()), "msg=m")
		return attrs
	}
	outer := With(t.Context(), "request_id", "r1")
	inner := With(outer, "token_id", 1)
	other := With(t.Context(), "request_id", "r2")
	for _, tc := range []struct {
		ctx  context.Context
		want string
	}{{t.Context(), ""}, {outer, " request_id=r1 token_id=1"}, {inner, " request_id=r1 token_id=1"}, {other, " request_id=r2"}} {
		if got := log(tc.ctx); got != tc.want {
			t.Errorf("attributes %q, want %q", got, tc.want)
		}
	}
}

// TestNewHandler_HidesKey: also in headers and bodies, and no part of a key
// is left where a text is cut off.
func TestNewHandler_HidesKey(t *testing.T) {
	t.Parallel()
	const key = "0123456789-the-key"
	var logs bytes.Buffer
	slog.New(NewHandler(&logs, slog.LevelInfo, key)).Info("m", "body", "a "+key, "headers", map[string]string{"X": key},
		"cut", strings.Repeat("x", maxValue-5)+key)
	if got := logs.String(); strings.Contains(got, "01234") || strings.Count(got, redacted) != 2 || !json.Valid(logs.Bytes()) {
		t.Errorf("log: %s", got)
	}
}
