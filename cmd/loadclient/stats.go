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

// maxExamples is how many different wrong answers the report shows.
const maxExamples = 10

// stats collects the results of all clients.
type stats struct {
	mu       sync.Mutex
	steps    map[string]*histogram
	recent   histogram // since the last call of interval
	since    time.Time
	wrong    int
	examples []string
}

func newStats() *stats {
	return &stats{steps: map[string]*histogram{}, since: time.Now()}
}

// add counts a request, and what was wrong with its answer, if anything.
func (s *stats) add(step string, d time.Duration, problem error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.steps[step]
	if h == nil {
		h = &histogram{}
		s.steps[step] = h
	}
	h.add(d)
	s.recent.add(d)
	if problem != nil {
		s.wrong++
		if len(s.examples) < maxExamples {
			s.examples = append(s.examples, step+": "+problem.Error())
		}
	}
}

// interval returns the requests since its last call, and that time in seconds.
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

// report writes the totals per step. It returns an error if an answer was
// wrong, or if there was none at all.
func (s *stats) report(out io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	total := 0
	fmt.Fprintf(&b, "\n%-28s %10s %8s %8s %8s\n", "step", "requests", "p50 ms", "p99 ms", "max ms")
	for _, step := range slices.Sorted(maps.Keys(s.steps)) {
		h := s.steps[step]
		total += h.count
		fmt.Fprintf(&b, "%-28s %10d %8.1f %8.1f %8.1f\n", step, h.count, h.quantile(0.5), h.quantile(0.99), h.max)
	}
	fmt.Fprintf(&b, "\n%d requests, %d wrong answers\n", total, s.wrong)
	for _, example := range s.examples {
		fmt.Fprintf(&b, "  %s\n", example)
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return err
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
