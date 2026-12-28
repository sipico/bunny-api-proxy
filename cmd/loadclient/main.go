// Command loadclient puts load on a proxy that has mockbunny behind it, checks
// every answer, and shows the memory, goroutines and open files of the proxy, and
// who uses the processor.
//
//	loadclient -duration 1m                    as fast as 32 clients can
//	loadclient -duration 1h -rate 500          500 requests per second
//	loadclient -direct -duration 1m            mockbunny alone: is it the limit?
//
// Start mockbunny and the proxy first, both with BUNNY_API_KEY=load-test-key and
// the proxy with a new database, see "Load Test" in ARCHITECTURE.md.
//
// It never puts load on bunny.net: it makes its zones with mockbunny's own test
// API, and stops if the proxy does not have these zones.
//
// Exit codes: 0 all answers were right, 1 some were wrong, 2 it could not run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"
)

// options are the command line flags.
type options struct {
	proxy, mock, metrics, key string
	startFile                 string
	ramp                      stepList
	recovery                  time.Duration
	direct                    bool
	workers, zones, records   int
	rate                      float64
	duration, interval        time.Duration
	proxyPID, mockPID         int
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second Ctrl-C ends it at once
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var o options
	fs := flag.NewFlagSet("loadclient", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.proxy, "proxy", "http://127.0.0.1:8080", "address of the proxy")
	fs.StringVar(&o.mock, "mock", "http://127.0.0.1:8081", "address of mockbunny")
	fs.StringVar(&o.metrics, "metrics", "http://127.0.0.1:9090/metrics", "metrics of the proxy")
	fs.StringVar(&o.key, "key", "load-test-key", "BUNNY_API_KEY of the proxy and mockbunny; never a real key")
	fs.BoolVar(&o.direct, "direct", false, "send the DNS requests to mockbunny, without the proxy")
	fs.IntVar(&o.workers, "workers", 32, "number of clients at the same time")
	fs.IntVar(&o.zones, "zones", 32, "number of zones, from 2 to 1000")
	fs.IntVar(&o.records, "records", 20, "number of A records in each zone, at most 400")
	fs.Float64Var(&o.rate, "rate", 0, "requests per second of all clients together; 0 is as fast as possible")
	fs.DurationVar(&o.duration, "duration", time.Minute, "how long")
	fs.IntVar(&o.proxyPID, "proxy-pid", 0, "process ID of the proxy, to show its use of the processor")
	fs.IntVar(&o.mockPID, "mock-pid", 0, "process ID of mockbunny, to show its use of the processor and its memory")
	fs.DurationVar(&o.interval, "interval", 10*time.Second, "time between two lines of the report")
	fs.StringVar(&o.startFile, "start-file", "", "after the setup, wait until this file exists: to start several load clients at the same time")
	fs.Var(&o.ramp, "steps", "instead of -workers: numbers of clients, for example 64,256,1024, each for the -duration, to find how many the proxy can serve")
	fs.DurationVar(&o.recovery, "recovery", 45*time.Second, "with -steps: how long the proxy gets after each step to answer normally again")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(o.ramp) > 0 {
		o.workers = slices.Max(o.ramp)
	}
	if o.workers < 1 || o.zones < 2 || o.zones > maxZones || o.records < 0 || o.records > maxRecords || o.rate < 0 || o.duration <= 0 || o.interval <= 0 || o.recovery <= 0 {
		_, _ = fmt.Fprintln(stderr, "loadclient: -workers, -duration, -interval and -recovery must be above 0, -rate not below 0, -records from 0 to", maxRecords, "and -zones from 2 to", maxZones) //nolint:errcheck // nothing to do if stderr fails
		return 2
	}
	if o.workers > o.zones*maxPerZone {
		_, _ = fmt.Fprintln(stderr, "loadclient: more than", maxPerZone, "workers per zone") //nolint:errcheck // nothing to do if stderr fails
		return 2
	}

	l := newLoad(o, stdout)
	defer l.client.CloseIdleConnections()
	defer l.leaving.CloseIdleConnections()
	if err := l.setup(ctx); err != nil {
		if w, ok := errors.AsType[*wrongAnswer](err); ok && len(l.ramp) > 0 {
			err = fmt.Errorf("wrong answer in the setup: %s", w.kind) // see stats.add
		}
		_, _ = fmt.Fprintln(stderr, "loadclient:", err) //nolint:errcheck // nothing to do if stderr fails
		return 2
	}
	if err := l.waitForStart(ctx); err != nil {
		_, _ = fmt.Fprintln(stderr, "loadclient:", err) //nolint:errcheck // nothing to do if stderr fails
		return 2
	}
	var err error
	if len(l.ramp) > 0 {
		err = l.findLimit(ctx)
	} else {
		l.drive(ctx)
		err = l.stats.report()
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "loadclient:", err) //nolint:errcheck // nothing to do if stderr fails
		return 1
	}
	return 0
}

func newLoad(o options, stdout io.Writer) *load {
	return &load{options: o, stats: newStats(stdout), client: newClient(o.workers + 1), leaving: newClient(1)}
}

// newClient returns a client that keeps up to this many connections.
func newClient(connections int) *http.Client {
	return &http.Client{
		Timeout: 35 * time.Second, // the proxy answers within 30
		Transport: &http.Transport{
			MaxIdleConns:        connections,
			MaxIdleConnsPerHost: connections,
		},
	}
}

// What fits in one page of the lists of zones and records. Each worker has one
// record of a type; half of the page is left for others.
const (
	maxZones   = 1000
	maxPerZone = 500
	maxRecords = 400
)

// load is one run.
type load struct {
	options
	client  *http.Client
	leaving *http.Client // for the clients that leave early
	stats   *stats
	ticket  chan struct{} // one per request with -rate, else nil

	run     string // random, part of all domains of this run
	admin   string // admin token
	limited zone   // mockbunny answers 429
	failing zone   // mockbunny answers 503
	zone    []zone

	// Rounds have a number of their own in all steps of -steps, because a round
	// that failed can leave its records and zones behind.
	firstRound int

	memory float64 // the most that the proxy used since the start of the step, in MB
}

// waitForStart waits until the file of -start-file exists.
func (l *load) waitForStart(ctx context.Context) error {
	if l.startFile == "" {
		return nil
	}
	l.stats.printf("The setup is done, waiting for %s\n", l.startFile)
	for {
		if _, err := os.Stat(l.startFile); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return errors.New("stopped before the start")
		}
	}
}

// drive runs the clients for the duration, and writes a line per interval.
func (l *load) drive(ctx context.Context) {
	start := l.stats.begin()
	end := start.Add(l.duration)
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()

	var wg sync.WaitGroup
	if l.rate > 0 {
		// Enough for 20 ms, because sellTickets does not run exactly on time
		l.ticket = make(chan struct{}, l.workers+int(l.rate/50))
		wg.Go(func() { l.sellTickets(ctx) })
	}
	if !l.direct {
		// What takes seconds and would hold up a client
		wg.Go(func() { repeat(ctx, l.failingReads) })
		wg.Go(func() { repeat(ctx, l.troubles) })
	}
	for id := range l.workers {
		wg.Go(func() {
			for n := l.firstRound; ctx.Err() == nil; n++ {
				l.cycle(ctx, id, n)
			}
		})
	}

	computer := newMachine(l.proxyPID, l.mockPID)
	l.stats.printf("%8s %8s %8s %8s %8s %6s | %s | %s\n", "seconds", "right/s", "p50 ms", "p99 ms", "max ms", "wrong", machineHeader, proxyHeader)
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	line := func() {
		sample, seconds := l.stats.interval()
		l.stats.printf("%8.0f %8.0f %8.1f %8.1f %8.1f %6d | %s | %s\n", time.Since(start).Seconds(),
			float64(sample.count)/seconds, sample.quantile(0.5), sample.quantile(0.99), sample.max, l.stats.wrongCount(), computer.state(), l.proxyState())
	}
	for ctx.Err() == nil {
		select {
		case <-ticker.C:
			if time.Until(end) > l.interval/2 { // else the last line has it
				line()
			}
		case <-ctx.Done():
		}
	}
	wg.Wait()
	line()
}

// sellTickets hands out one ticket per request, at the wanted rate. It catches
// up after a short delay of its own. If the clients are too slow, it does not
// save up requests for later: right/s in the report is then below the rate.
func (l *load) sellTickets(ctx context.Context) {
	start := time.Now()
	for sold := 0.0; ; {
		due := time.Since(start).Seconds() * l.rate
		for ; sold < due; sold++ {
			select {
			case l.ticket <- struct{}{}:
			default: // all clients are busy
			}
		}
		select {
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
}

// errStopped means that the run ended before the request was sent.
var errStopped = errors.New("the run has ended")

// wait returns when the next request may be sent.
func (l *load) wait(ctx context.Context) error {
	if l.ticket != nil {
		select {
		case <-l.ticket:
		case <-ctx.Done():
		}
	}
	if ctx.Err() != nil {
		return errStopped
	}
	return nil
}
