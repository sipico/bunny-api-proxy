package middleware

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/sipico/bunny-api-proxy/internal/logging"
)

const (
	// databaseCheckTimeout is the time that the database has to answer.
	databaseCheckTimeout = 5 * time.Second
	// databaseSlow is much longer than the database needs. If a client waited
	// that long before it gave up, the database is the problem.
	databaseSlow = 500 * time.Millisecond
)

// DatabaseCheck checks for a readiness endpoint whether the database answers.
// It logs when the database becomes unavailable and when it works again, not
// every check in between. The zero value is ready to use.
type DatabaseCheck struct {
	mu          sync.Mutex
	started     uint64 // number of checks that have started
	latest      uint64 // the latest check whose result counted
	unavailable bool
}

// Ping checks the database for r. The error is for the log, which has it
// already, and not for the answer: anyone can ask.
func (c *DatabaseCheck) Ping(r *http.Request, logger *slog.Logger, db interface{ Ping(context.Context) error }) error {
	ctx, cancel := context.WithTimeout(r.Context(), databaseCheckTimeout)
	defer cancel()

	check, begin := c.start(), time.Now()
	err := db.Ping(ctx)
	wait := time.Since(begin)
	if err != nil && ctx.Err() != nil {
		if wait < databaseSlow && errors.Is(r.Context().Err(), context.Canceled) {
			return err // the client left at once: that says nothing about the database
		}
		err = fmt.Errorf("no answer after %v: %w", wait.Round(100*time.Millisecond), err)
	}
	c.finish(logging.FromContext(r.Context(), logger), check, err)
	return err
}

// start returns the number of a new check.
func (c *DatabaseCheck) start() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started++
	return c.started
}

// finish takes the result of a check. It is ignored if one that started later
// has already finished: it would bring back an older state.
func (c *DatabaseCheck) finish(logger *slog.Logger, check uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if check < c.latest {
		return
	}
	c.latest = check
	if c.unavailable == (err != nil) {
		return
	}
	c.unavailable = err != nil
	if c.unavailable {
		logger.Error("database unavailable", "error", err)
	} else {
		logger.Info("database available again")
	}
}
