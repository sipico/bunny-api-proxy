package middleware

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

const (
	// smallBody is the length up to which a request body needs no place among
	// the large ones. The records of ACME clients have a few hundred bytes.
	smallBody = 4 << 10
	// largeBodies is how many larger bodies the proxy has at the same time.
	largeBodies = 64
	// memoryPerLargeAnswer is what a request with large answers of bunny.net
	// counts for: the records of the largest one need about this.
	memoryPerLargeAnswer = 80 << 20
	// maxLargeAnswers is how many of these requests there are without a memory
	// limit.
	maxLargeAnswers = 64
)

// turnKey is the context key of the *turn of a request.
type turnKey struct{}

// turn is the place of one request among those that may work.
type turn struct {
	places chan struct{}
	held   atomic.Bool

	large    chan struct{} // for the requests with large answers of bunny.net
	largeMu  sync.Mutex    // a list of zones reads several at the same time
	hasLarge bool
}

// take waits for a place, or until ctx ends. If a place is free it does not look
// at ctx: the handlers know best what to answer if the request has ended.
func (t *turn) take(ctx context.Context) error {
	select {
	case t.places <- struct{}{}:
		t.held.Store(true)
		return nil
	default:
	}
	select {
	case t.places <- struct{}{}: // Go serves those that wait in their order
		t.held.Store(true)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// release gives the place up, and reports whether the request had one. Only the
// caller that gets true may take a place again: a request that reads several
// zones at the same time can wait for more than one of them.
func (t *turn) release() bool {
	if !t.held.CompareAndSwap(true, false) {
		return false
	}
	<-t.places
	return true
}

// Turns returns middleware that lets at most n requests work at the same time.
// The others wait, in the order in which they came. If the time of a request (see
// Deadline) is over before its turn, it gets 503 and has changed nothing. A
// request that waits needs much less memory than one that has asked bunny.net
// for something.
//
// Use it before the authentication: the token is then checked when it is the
// turn of the request, not before the wait.
//
// A request has no place while it waits for its client (the rest of the body),
// or before it tries bunny.net again (see WaitWithoutTurn): slow clients and a
// failing zone must not stop the others.
func Turns(n int, logger *slog.Logger) func(http.Handler) http.Handler {
	places := make(chan struct{}, n)
	bodies := make(chan struct{}, largeBodies)
	answers := make(chan struct{}, largeAnswers())
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t := &turn{places: places, large: answers}
			if err := t.take(r.Context()); err != nil {
				noTurn(w, r, logger, err)
				return
			}
			defer t.release()
			defer t.largeDone()
			r = r.WithContext(context.WithValue(r.Context(), turnKey{}, t))
			if r.Body != nil && r.Body != http.NoBody {
				body := &turnBody{ReadCloser: r.Body, ctx: r.Context(), turn: t}
				if r.ContentLength < 0 || r.ContentLength > smallBody {
					body.large = bodies
				}
				defer body.done()
				r.Body = body
			}
			next.ServeHTTP(w, r)
		})
	}
}

// noTurn answers a request that ended before its turn.
func noTurn(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	if ClientGone(w, r, logger, err) {
		return
	}
	logging.FromContext(r.Context(), logger).Warn("no time left: too many requests at the same time",
		"method", r.Method, "path", r.URL.Path)
	text, _ := OutOfTime(w, err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, `{"error":"`+text+`"}`+"\n") //nolint:errcheck // the client is gone
}

// turnBody is a request body that is read without the place of its request. At
// the end of the body, the request waits for a place again.
type turnBody struct {
	io.ReadCloser
	ctx     context.Context // of the request
	turn    *turn
	large   chan struct{} // nil for a small body
	inLarge bool
	ended   error // of the last Read, also for all later ones
}

// Read implements io.Reader.
func (b *turnBody) Read(p []byte) (int, error) {
	if b.ended != nil {
		return 0, b.ended
	}
	b.turn.release()
	if b.large != nil && !b.inLarge {
		select {
		case b.large <- struct{}{}:
			b.inLarge = true
		case <-b.ctx.Done():
			b.ended = b.ctx.Err()
			return 0, b.ended
		}
	}
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		if late := b.turn.take(b.ctx); late != nil {
			err = late
		}
	}
	b.ended = err
	return n, err
}

// done gives up the place among the large bodies. That is only at the end of the
// request, because the proxy keeps the body in memory until then.
func (b *turnBody) done() {
	if b.inLarge {
		<-b.large
	}
}

// WaitWithoutTurn waits for d. Meanwhile, the place of the request of ctx is for
// others; then it waits for a place again. It returns the error of ctx if that
// ends earlier. A ctx without a turn is fine: not all calls to bunny.net belong
// to a request that has one.
func WaitWithoutTurn(ctx context.Context, d time.Duration) error {
	t, hasTurn := ctx.Value(turnKey{}).(*turn)
	released := hasTurn && t.release()
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return ctx.Err()
	}
	if released {
		return t.take(ctx)
	}
	return nil
}

// largeAnswers returns how many requests may have large answers of bunny.net at
// the same time: as many as fit in GOMEMLIMIT, but at least one.
func largeAnswers() int {
	limit := debug.SetMemoryLimit(-1) // only reads it
	if limit == math.MaxInt64 {
		return maxLargeAnswers
	}
	return min(maxLargeAnswers, max(1, int(limit/memoryPerLargeAnswer)))
}

// LargeAnswer waits until the request of ctx may have large answers of bunny.net
// in memory, which it then may until its end. Meanwhile, its place is for others,
// so that small requests go on. It returns the error of ctx if that ends earlier.
// A ctx without a turn does not wait.
func LargeAnswer(ctx context.Context) error {
	t, ok := ctx.Value(turnKey{}).(*turn)
	if !ok {
		return nil
	}
	t.largeMu.Lock()
	defer t.largeMu.Unlock()
	if t.hasLarge {
		return nil
	}
	select {
	case t.large <- struct{}{}:
		t.hasLarge = true
		return nil
	default:
	}
	released := t.release()
	select {
	case t.large <- struct{}{}:
		t.hasLarge = true
	case <-ctx.Done():
		return ctx.Err()
	}
	if released {
		return t.take(ctx)
	}
	return nil
}

// largeDone is for the end of the request. Nothing else uses t any more then.
func (t *turn) largeDone() {
	if t.hasLarge {
		<-t.large
	}
}
