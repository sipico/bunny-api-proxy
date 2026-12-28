package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// histogram counts durations in buckets that are 5% wide, from 10 µs. Its size
// does not depend on the number of requests.
type histogram struct {
	bucket [350]int
	count  int
	max    float64 // milliseconds
}

const (
	firstBucket = 0.01 // milliseconds
	bucketWidth = 1.05
)

func (h *histogram) add(d time.Duration) {
	ms := float64(d) / float64(time.Millisecond)
	i := int(math.Log(max(ms/firstBucket, 1)) / math.Log(bucketWidth))
	h.bucket[min(i, len(h.bucket)-1)]++
	h.count++
	h.max = max(h.max, ms)
}

// quantile returns the time in milliseconds within which this part (0 to 1) of
// the requests was answered.
func (h *histogram) quantile(part float64) float64 {
	left := part * float64(h.count)
	for i, n := range h.bucket[:len(h.bucket)-1] { // the last one has no upper limit
		left -= float64(n)
		if n > 0 && left <= 0 {
			return min(firstBucket*math.Pow(bucketWidth, float64(i+1)), h.max)
		}
	}
	return h.max
}

// wrongAnswer says what is wrong with an answer. There are only a few kinds,
// for example "status 502 instead of 200"; the details can be anything.
type wrongAnswer struct{ kind, details string }

func (w *wrongAnswer) Error() string { return w.kind + ": " + w.details }

// stats collects the results of all clients, and writes the report. The times
// are those of the right answers: an error can come much faster.
type stats struct {
	mu       sync.Mutex
	out      io.Writer
	writeErr error // the first
	steps    map[string]*histogram
	recent   histogram // since the last call of interval
	all      histogram // like recent, since the start
	start    time.Time
	since    time.Time
	wrong    int
	problems map[string]int // number of wrong answers per step and kind

	// Only with -steps, else 0. Requests that fail because of too much load are then
	// no mistakes.
	end        time.Time // of the step
	inTime     int       // right answers before the end
	unexpected int       // wrong answers for another reason than too much load, not in wrong
}

func newStats(out io.Writer) *stats {
	return &stats{out: out, steps: map[string]*histogram{}, problems: map[string]int{}}
}

// begin starts the clock of the report: after the setup, which takes a while
// with many zones.
func (s *stats) begin() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.start = time.Now()
	s.since = s.start
	return s.start
}

func (s *stats) printf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.printfLocked(format, args...)
}

func (s *stats) printfLocked(format string, args ...any) {
	if _, err := fmt.Fprintf(s.out, format, args...); err != nil && s.writeErr == nil {
		s.writeErr = err
	}
}

// add counts a request, and what was wrong with its answer, if anything. A slow
// one takes seconds by design, so it is not in the times per interval. add
// shows the first problem of each kind at once: a long run may be ended before
// its report.
func (s *stats) add(step string, d time.Duration, problem error, slow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := !s.end.IsZero()
	if problem != nil && limit && !overloaded(problem) {
		// Not the details: the log of a run on GitHub is public, and the proxy may
		// have given an answer that it should not.
		if s.unexpected++; s.unexpected == 1 {
			s.printfLocked("WRONG after %.0f s, and not because of too much load. The details are not shown here.\n", time.Since(s.start).Seconds())
		}
		return
	}
	if problem != nil {
		kind := "no answer"
		if w, ok := errors.AsType[*wrongAnswer](problem); ok {
			kind = w.kind
			if limit {
				problem = errors.New(kind)
			}
		}
		s.wrong++
		s.problems[step+": "+kind]++
		if s.problems[step+": "+kind] == 1 {
			s.printfLocked("WRONG after %.0f s: %s: %v\n", time.Since(s.start).Seconds(), step, problem)
		}
		return
	}
	h := s.steps[step]
	if h == nil {
		h = &histogram{}
		s.steps[step] = h
	}
	h.add(d)
	if limit && time.Now().Before(s.end) {
		s.inTime++
	}
	if !slow {
		s.recent.add(d)
		s.all.add(d)
	}
}

// interval returns the right answers since its last call, and that time in
// seconds.
func (s *stats) interval() (h histogram, seconds float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, s.recent = s.recent, histogram{}
	seconds = time.Since(s.since).Seconds()
	s.since = time.Now()
	return h, seconds
}

func (s *stats) wrongCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wrong
}

// step returns the result of a step of -steps with this number of clients.
func (s *stats) step(clients int) stepResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := stepResult{clients: clients, failed: s.wrong, unexpected: s.unexpected, times: s.all,
		speed: float64(s.inTime) / s.end.Sub(s.start).Seconds()}
	for _, h := range s.steps {
		result.right += h.count
	}
	for _, problem := range slices.Sorted(maps.Keys(s.problems)) {
		s.printfLocked("%10d  %s\n", s.problems[problem], problem)
	}
	return result
}

// report writes the totals per step. It returns an error if an answer was
// wrong, or if there was none at all.
func (s *stats) report() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := s.wrong
	s.printfLocked("\n%-28s %10s %8s %8s %8s\n", "step", "right", "p50 ms", "p99 ms", "max ms")
	for _, step := range slices.Sorted(maps.Keys(s.steps)) {
		h := s.steps[step]
		total += h.count
		s.printfLocked("%-28s %10d %8.1f %8.1f %8.1f\n", step, h.count, h.quantile(0.5), h.quantile(0.99), h.max)
	}
	s.printfLocked("\n%d requests, %d wrong answers\n", total, s.wrong)
	for _, problem := range slices.Sorted(maps.Keys(s.problems)) {
		s.printfLocked("%10d  %s\n", s.problems[problem], problem)
	}
	if s.writeErr != nil {
		return s.writeErr
	}
	if total == 0 {
		return errors.New("no request was sent")
	}
	if s.wrong > 0 {
		return fmt.Errorf("%d wrong answers", s.wrong)
	}
	return nil
}

// proxyColumns are the metrics of the proxy in every line of the report.
var proxyColumns = []struct {
	metric string
	scale  float64
	format string
}{
	{"process_resident_memory_bytes", 1 << 20, "%9.1f"},
	{"go_memstats_heap_inuse_bytes", 1 << 20, "%9.1f"},
	{"go_goroutines", 1, "%10.0f"},
	{"process_open_fds", 1, "%6.0f"},
	{"process_cpu_seconds_total", 1, "%9.1f"},
}

const proxyHeader = "proxy: MB    heap MB goroutines  files     CPU s"

// proxyState returns proxyColumns with their current values, or why there are
// none. With -direct there is no proxy to ask.
func (l *load) proxyState() string {
	if l.direct {
		return "-"
	}
	// Not the context of the run: the last line comes after its end.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.metrics, http.NoBody)
	if err != nil {
		return err.Error()
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close() //nolint:errcheck // only read
	values := map[string]float64{}
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		name, text, _ := strings.Cut(lines.Text(), " ")
		if value, err := strconv.ParseFloat(text, 64); err == nil {
			values[name] = value
		}
	}
	if err := lines.Err(); err != nil {
		return err.Error()
	}
	l.memory = max(l.memory, values["process_resident_memory_bytes"]/(1<<20))
	columns := make([]string, len(proxyColumns))
	for i, c := range proxyColumns {
		value, ok := values[c.metric]
		if !ok {
			return "no " + c.metric + " in " + l.metrics
		}
		columns[i] = fmt.Sprintf(c.format, value/c.scale)
	}
	return strings.Join(columns, " ")
}
