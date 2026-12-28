package middleware

import (
	"context"
	"errors"
	"math"
	"runtime/debug"
	"sync"
)

const (
	// memoryPerAnswer is the part of GOMEMLIMIT for each answer of bunny.net that
	// ReadAnswer allows: its text of at most 1 MB, and what is made of it.
	memoryPerAnswer = 8 << 20
	// memoryPerLargeAnswer is the part of GOMEMLIMIT for each request that
	// LargeAnswer allows: the records of the largest answer need about this.
	memoryPerLargeAnswer = 80 << 20
	// maxLargeAnswers is how many of these requests there are without a limit.
	maxLargeAnswers = 64
)

// ErrLargeAnswers means that the time of a request was over before it could read
// its answer of bunny.net, because of others with large answers.
var ErrLargeAnswers = errors.New("no time left: too many large answers of bunny.net at the same time")

// answersAtOnce returns the places for ReadAnswer and LargeAnswer: as many as fit in
// GOMEMLIMIT, but at least one.
func answersAtOnce() (reading, large chan struct{}) {
	limit := debug.SetMemoryLimit(-1) // only reads it
	if limit == math.MaxInt64 {
		limit = maxLargeAnswers * memoryPerLargeAnswer
	}
	return make(chan struct{}, max(1, limit/memoryPerAnswer)), make(chan struct{}, min(maxLargeAnswers, max(1, limit/memoryPerLargeAnswer)))
}

// answerPlaces are the places of one request among those with large answers.
type answerPlaces struct {
	reading, large chan struct{} // of all requests

	mu       sync.Mutex    // a list of zones reads several at the same time
	hasLarge chan struct{} // closed as soon as the request has a place in large
}

func newAnswerPlaces(reading, large chan struct{}) answerPlaces {
	return answerPlaces{reading: reading, large: large, hasLarge: make(chan struct{})}
}

// ReadAnswer waits until the request of ctx may read more than the start of an
// answer of bunny.net. Call done as soon as the text is not needed any more. It
// returns ErrLargeAnswers if the time of the request is over, and context.Canceled
// if its client has gone. A ctx without a turn does not wait.
func ReadAnswer(ctx context.Context) (done func(), err error) {
	t, ok := ctx.Value(turnKey{}).(*turn)
	if !ok {
		return func() {}, nil
	}
	select {
	case t.answers.reading <- struct{}{}:
		return func() { <-t.answers.reading }, nil
	case <-t.answers.hasLarge: // others may wait for this request, so it must go on
		return func() {}, nil
	case <-ctx.Done():
		return nil, noAnswer(ctx)
	}
}

// LargeAnswer waits until the request of ctx may have answers above 1 MB in
// memory, which it then may until its end. The errors are those of ReadAnswer.
func LargeAnswer(ctx context.Context) error {
	t, ok := ctx.Value(turnKey{}).(*turn)
	if !ok {
		return nil
	}
	places := &t.answers
	places.mu.Lock()
	defer places.mu.Unlock()
	select {
	case <-places.hasLarge:
		return nil
	default:
	}
	select {
	case places.large <- struct{}{}:
		close(places.hasLarge)
		return nil
	case <-ctx.Done():
		return noAnswer(ctx)
	}
}

// noAnswer returns the error for a request that has ended.
func noAnswer(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrLargeAnswers
	}
	return ctx.Err()
}

// done is for the end of the request. Nothing else uses its places any more then.
func (p *answerPlaces) done() {
	select {
	case <-p.hasLarge:
		<-p.large
	default:
	}
}
