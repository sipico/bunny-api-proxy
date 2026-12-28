package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

const (
	// smallBody is the length up to which the body of a request is read before the
	// request waits. The records of ACME clients have a few hundred bytes.
	smallBody = 4 << 10
	// largeBodies is how many larger bodies the proxy has at the same time.
	largeBodies = 64
	// bodyTimeout is the time to receive a larger body, from the moment that it has
	// one of these places: the ReadTimeout of the server can be over by then.
	bodyTimeout = 15 * time.Second
)

// turnKey is the context key of the *turn of a request.
type turnKey struct{}

// turn is the place of one request among those that may work.
type turn struct {
	places  chan struct{}
	held    atomic.Bool
	answers answerPlaces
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
	case <-t.answers.hasLarge: // all others may wait for this request, so it must go on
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
// A small body is read before the wait: only after the end of the body does the
// server notice that a client has gone, and a request without a client must not
// change anything later. A larger one is only for clients with a token, so it is
// read at the turn of the request, see largeBody.
//
// A request has no place while it waits for the rest of a large body, or before it
// tries bunny.net again (see WaitWithoutTurn): slow clients and a failing zone
// must not stop the others. A list of zones meanwhile goes on with its other
// zones, so with a failing zone more than n requests can work.
func Turns(n int, logger *slog.Logger) func(http.Handler) http.Handler {
	places := make(chan struct{}, n)
	bodies := make(chan struct{}, largeBodies)
	answers, large := answersAtOnce()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			isLarge, err := readSmallBody(r)
			if BodyLate(err) {
				LogBodyError(r, logger, err)
				AnswerBodyLate(w)
				return
			}
			t := &turn{places: places, answers: newAnswerPlaces(answers, large)}
			if err := t.take(r.Context()); err != nil {
				if !ClientGone(w, r, logger, err) {
					logNoTurn(r, logger)
					text, _ := OutOfTime(w, err)
					writeError(w, http.StatusServiceUnavailable, text)
				}
				return
			}
			defer t.release()
			defer t.answers.done()
			r = r.WithContext(context.WithValue(r.Context(), turnKey{}, t))
			if isLarge {
				body := &largeBody{ReadCloser: r.Body, server: http.NewResponseController(w), request: r, logger: logger, turn: t, places: bodies}
				defer body.done()
				r.Body = body
			}
			next.ServeHTTP(w, r)
		})
	}
}

// AnswerBodyLate answers a request whose body did not arrive in time, in the
// format of the DNS API.
func AnswerBodyLate(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, BodyNotRead)
}

// writeError writes an error in the format of the DNS API.
func writeError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":"`+text+`"}`+"\n") //nolint:errcheck // the client may be gone
}

func logNoTurn(r *http.Request, logger *slog.Logger) {
	logging.FromContext(r.Context(), logger).Warn("no time left: too many requests at the same time",
		"method", r.Method, "path", r.URL.Path)
}

// body is a request body of which the proxy has read the start.
type body struct {
	io.Reader
	io.Closer
}

// readSmallBody reads the body of r if it has at most smallBody bytes, and reports
// whether it is larger. The handler can read all of it, and gets the same error if
// there was one.
func readSmallBody(r *http.Request) (isLarge bool, err error) {
	if r.Body == nil || r.Body == http.NoBody {
		return false, nil
	}
	if r.ContentLength > smallBody {
		return true, nil
	}
	start, err := io.ReadAll(io.LimitReader(r.Body, smallBody+1)) // the client may not say the length
	if err != nil {
		r.Body = body{io.MultiReader(bytes.NewReader(start), failingReader{err}), r.Body}
		return false, err
	}
	if isLarge = len(start) > smallBody; isLarge {
		r.Body = body{io.MultiReader(bytes.NewReader(start), r.Body), r.Body}
	} else {
		r.Body = body{bytes.NewReader(start), r.Body}
	}
	return isLarge, nil
}

// largeBody is a request body that is read without the place of its request. At
// the end of the body, the request waits for a place again.
type largeBody struct {
	io.ReadCloser
	server  *http.ResponseController
	request *http.Request
	logger  *slog.Logger
	turn    *turn
	places  chan struct{} // for the large bodies
	inPlace bool
	ended   error // of the last Read, also for all later ones
}

// Read implements io.Reader.
func (b *largeBody) Read(p []byte) (int, error) {
	if b.ended != nil {
		return 0, b.ended
	}
	b.turn.release()
	ctx := b.request.Context()
	if !b.inPlace {
		select {
		case b.places <- struct{}{}:
			b.inPlace = true
			_ = b.server.SetReadDeadline(time.Now().Add(bodyTimeout)) //nolint:errcheck // then the server's own deadline counts
		case <-ctx.Done():
			return 0, b.end(ctx.Err())
		}
	}
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		if late := b.turn.take(ctx); late != nil {
			return n, b.end(late)
		}
	}
	b.ended = err
	return n, err
}

// end is for a request that has ended before it was its turn.
func (b *largeBody) end(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		logNoTurn(b.request, b.logger)
	}
	b.ended = err
	return err
}

// done gives up the place among the large bodies. That is only at the end of the
// request, because the proxy keeps the body in memory until then.
func (b *largeBody) done() {
	if b.inPlace {
		<-b.places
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
