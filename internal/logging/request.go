package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// maxValue is how many bytes of a text are logged at most. Much of what is
// logged comes from clients, also from those without a token, or from
// bunny.net.
const maxValue = 500

// NewHandler returns the handler for the proxy's log: one JSON object per
// line. JSON escapes line breaks and control characters, so a value cannot
// break or forge a line. Long texts are cut off, see maxValue. The exceptions
// are bodies and query parameters, which are only logged at debug level and
// with a valid token, and the stack of a panic.
//
// key is the proxy's bunny.net key. It is replaced wherever it appears in a
// line, for example if bunny.net repeats a request in its answer.
func NewHandler(w io.Writer, level slog.Leveler, key string) slog.Handler {
	hide := strings.NewReplacer()
	if len(key) >= minKey {
		hide = strings.NewReplacer(key, redacted)
	}
	return slog.NewJSONHandler(redactingWriter{w, hide}, &slog.HandlerOptions{Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr { return cutOff(a, hide) }})
}

// minKey is the length from which a key is replaced in the log. bunny.net's
// are longer; replacing a short one from a test would damage the lines.
const minKey = 16

// redactingWriter hides the key in complete lines, also in headers.
type redactingWriter struct {
	io.Writer
	hide *strings.Replacer
}

// Write implements io.Writer.
func (w redactingWriter) Write(line []byte) (int, error) {
	if _, err := w.hide.WriteString(w.Writer, string(line)); err != nil {
		return 0, err
	}
	return len(line), nil
}

// cutOff shortens a long text. It hides the key first, or a part of it could
// be left at the end.
func cutOff(a slog.Attr, hide *strings.Replacer) slog.Attr {
	switch a.Key {
	case "body", "query_params", "stack":
		return a
	}
	if err, ok := a.Value.Any().(error); ok {
		a.Value = slog.StringValue(fmt.Sprint(err)) // unlike err.Error(), safe for a nil pointer
	}
	if a.Value.Kind() == slog.KindString {
		if s := a.Value.String(); len(s) > maxValue {
			if s = hide.Replace(s); len(s) > maxValue {
				s = s[:maxValue] + fmt.Sprintf("[cut off after %d bytes]", maxValue)
			}
			a.Value = slog.StringValue(s)
		}
	}
	return a
}

type attrsKey struct{}

// With adds attributes, given as for slog.Logger.With, to all following log
// lines of the request that ctx belongs to. Those of the middleware further
// out get them too, which does not see the returned context: the summary of a
// request has the token that is only known after the authentication. Not for
// use by several goroutines at the same time.
func With(ctx context.Context, attrs ...any) context.Context {
	if all, ok := ctx.Value(attrsKey{}).(*[]any); ok {
		*all = append(*all, attrs...)
		return ctx
	}
	return context.WithValue(ctx, attrsKey{}, &attrs)
}

// FromContext returns logger with the attributes of the request that ctx
// belongs to: its request ID, and who made it.
func FromContext(ctx context.Context, logger *slog.Logger) *slog.Logger {
	if all, ok := ctx.Value(attrsKey{}).(*[]any); ok {
		return logger.With(*all...)
	}
	return logger
}
