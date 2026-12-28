package proxy

import (
	"math"
	"runtime/debug"
	"testing"
)

// TestAtOnce: with little memory, fewer requests work at the same time.
func TestAtOnce(t *testing.T) { // not parallel: it changes the memory limit
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	for limit, want := range map[int64]int{math.MaxInt64: 256, 4000 << 20: 256, 200 << 20: 200, 100 << 20: 100, 1000: 1} {
		debug.SetMemoryLimit(limit)
		got := atOnce()
		debug.SetMemoryLimit(before)
		if got != want {
			t.Errorf("limit %d: %d, want %d", limit, got, want)
		}
	}
}
