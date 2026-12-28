package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMachine(t *testing.T) {
	proc := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(proc, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// state, ten fields, utime, stime, eight fields, vsize, rss in pages
	process := func(name string, user, system, pages int) string {
		return fmt.Sprintf("1 (%s) S%s %d %d%s 9 %d 7 7", name, strings.Repeat(" 5", 10), user, system, strings.Repeat(" 5", 7), pages)
	}
	page := os.Getpagesize()
	megabyte := (1 << 20) / page

	write("stat", "cpu  100 0 100 700 100 0 0 0 50 0\ncpu0 1 2 3\n")
	write("11/stat", process("proxy) (x", 40, 10, 30*megabyte))
	write("22/stat", process("mockbunny", 20, 10, 20*megabyte))
	write("33/stat", process("loadclient", 5, 5, 10*megabyte))
	m := &machine{proc: proc, processes: [3]int{11, 22, 33}}
	last, err := m.read()
	if err != nil {
		t.Fatal(err)
	}
	m.last = last

	// 1000 ticks later: 200 idle, 50 waiting for the disk, 30 stolen
	write("stat", "cpu  600 0 300 900 150 10 10 30 90 0\ncpu0 1 2 3\n")
	write("11/stat", process("proxy) (x", 340, 110, 40*megabyte))
	write("22/stat", process("mockbunny", 170, 10, 25*megabyte))
	write("33/stat", process("loadclient", 55, 55, 15*megabyte))
	if got, want := strings.Fields(m.state()), "75.0 3.0 40.0 15.0 10.0 | 25.0 15.0"; strings.Join(got, " ") != want {
		t.Errorf("got %q, want %q", got, want)
	}

	// Without the proxy, and with a file for mockbunny that cannot be right
	if err := os.Remove(filepath.Join(proc, "11", "stat")); err != nil {
		t.Fatal(err)
	}
	write("22/stat", "22 (mockbunny) S 1 2")
	if got := strings.Fields(m.state()); got[2] != "-" || got[3] != "-" || got[4] == "-" || got[6] != "-" {
		t.Errorf("ended processes: got %q", got)
	}

	for content, want := range map[string]string{"cpu 1 2": "unknown format", "cpu a 2 3 4 5 6 7 8": "invalid syntax"} {
		write("stat", content)
		if got := m.state(); !strings.Contains(got, want) {
			t.Errorf("stat with %q: got %q, want %q", content, got, want)
		}
	}
	m.proc = filepath.Join(proc, "missing")
	if got := m.state(); !strings.Contains(got, "missing") {
		t.Errorf("no /proc: %q", got)
	}
}
