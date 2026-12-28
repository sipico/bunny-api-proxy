package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// With -steps, the load client looks for the breaking point of the proxy: it
// raises the number of clients in steps, and between them it looks whether the
// proxy recovers. Requests that fail because there are too many are then a
// result and not a mistake.

// stepList is the value of -steps, for example 64,256,1024.
type stepList []int

func (s *stepList) String() string { return fmt.Sprint([]int(*s)) }

func (s *stepList) Set(text string) error {
	*s = nil
	for part := range strings.SplitSeq(text, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 {
			return errors.New("must be numbers above 0 with commas in between")
		}
		*s = append(*s, n)
	}
	return nil
}

// stepResult is one line of the table at the end.
type stepResult struct {
	clients, right, failed int
	unexpected             int     // see stats
	speed                  float64 // right answers per second, without those after the end of the step
	times                  histogram
	memory                 float64       // the most that the proxy used, in MB, as far as it told
	recovered              time.Duration // since the end of the load; below 0 is not at all
}

// findLimit runs all steps, or stops after the first one from which the proxy
// does not recover. It returns an error if an answer was wrong for another reason
// than too much load.
//
// Each step starts at a fixed time, so that several load clients stay together.
func (l *load) findLimit(ctx context.Context) error {
	start, unexpected := time.Now(), 0
	var results []stepResult
	for i, clients := range l.ramp {
		pause(ctx, time.Until(start.Add(time.Duration(i)*(l.duration+l.recovery))))
		if ctx.Err() != nil {
			break
		}
		l.workers, l.memory, l.firstRound = clients, 0, i*1_000_000
		l.stats = newStats(l.stats.out)
		l.stats.printf("\nStep %d: %d clients\n", i+1, clients)
		// Requests that are still waiting after the end are part of the recovery, so
		// drive can take longer than the step.
		end, recovered := time.Now().Add(l.duration), make(chan time.Duration, 1)
		l.stats.end = end
		go func() {
			pause(ctx, time.Until(end))
			recovered <- l.recover(ctx, end)
		}()
		l.drive(ctx)
		result := l.stats.step(clients)
		result.memory = l.memory
		result.recovered = <-recovered
		results = append(results, result)
		unexpected += result.unexpected
		if result.recovered < 0 {
			break
		}
	}

	l.stats.printf("\n%-12s %9s %9s %8s %8s %8s %8s %8s %9s %11s\n", "clients", "right", "right/s", "p50 ms", "p99 ms", "max ms", "failed", "wrong", "memory MB", "recovered s")
	total := 0
	for _, r := range results {
		recovered := "never"
		if r.recovered >= 0 {
			recovered = fmt.Sprintf("%.1f", r.recovered.Seconds())
		}
		l.stats.printf("step %-7d %9d %9.0f %8.1f %8.1f %8.1f %8d %8d %9.0f %11s\n", r.clients, r.right, r.speed,
			r.times.quantile(0.5), r.times.quantile(0.99), r.times.max, r.failed, r.unexpected, r.memory, recovered)
		total += r.right
	}
	switch {
	case l.stats.writeErr != nil:
		return l.stats.writeErr
	case unexpected > 0:
		return fmt.Errorf("%d wrong answers that do not come from too much load", unexpected)
	case total == 0:
		return errors.New("no request was answered")
	}
	return nil
}

// recover waits until the proxy answers normally again, and returns how long that
// took since the end of the load, or -1 if it did not within the recovery time.
func (l *load) recover(ctx context.Context, end time.Time) time.Duration {
	for ctx.Err() == nil && time.Since(end) < l.recovery {
		if l.answers(ctx) {
			return max(time.Since(end), 0)
		}
		pause(ctx, 500*time.Millisecond)
	}
	return -1
}

// answers tells whether the proxy is ready, and gives a zone within 2 seconds.
func (l *load) answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	z := &l.zone[0]
	base := l.proxy
	if l.direct {
		base = l.mock
	} else if l.send(ctx, base, request{method: http.MethodGet, path: "/ready", status: http.StatusOK}) != nil {
		return false
	}
	return l.send(ctx, base, request{method: http.MethodGet, path: zonePath(z), key: z.token, status: http.StatusOK}) == nil
}

// overloaded tells whether a request failed because there were too many: there
// was no answer, or one that says so.
func overloaded(problem error) bool {
	w, ok := errors.AsType[*wrongAnswer](problem)
	if !ok {
		return true
	}
	// The proxy takes at most 15 seconds to receive a request. If it is too busy to
	// receive the one that is too large in that time, it does not see that it is.
	// If it did receive all of it, the limit does not work.
	if w.kind == "status 400 instead of 413" {
		return strings.Contains(w.details, "failed to read request body")
	}
	var status int
	if _, err := fmt.Sscanf(w.kind, "status %d instead of", &status); err != nil {
		return false
	}
	return slices.Contains([]int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout}, status)
}
