package storage

import (
	"context"
	"sync"
)

// queue lets one caller at a time use something. The others wait, and get their
// turn in the order in which they came.
//
// database/sql has one connection here (see New), and gives it to a random one
// of those that wait for it. With thousands of requests at the same time, a few
// then wait until their deadline while newer ones are served. So every caller
// waits here first.
type queue chan struct{}

func newQueue() queue { return make(queue, 1) }

// wait returns when it is the caller's turn, or with ctx's error when ctx ends
// before that. done ends the turn; calling it again does nothing.
//
// The order is that of Go's channels: a value that is received makes room for
// the goroutine that has waited longest to send one, never for a newer one.
func (q queue) wait(ctx context.Context) (done func(), err error) {
	select {
	case q <- struct{}{}:
		return sync.OnceFunc(func() { <-q }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
