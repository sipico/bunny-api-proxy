package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// machine shows who uses the processor: the proxy, mockbunny, the load client,
// or something else. It reads a few small files in /proc for each line of the
// report, which only Linux has.
type machine struct {
	proc      string // "/proc"
	processes [3]int // IDs of the proxy, mockbunny and the load client; 0 is unknown
	last      usage
}

// usage is the processor time since the start, in ticks of all cores together,
// and the memory in bytes.
type usage struct {
	total, idle, stolen int64
	process             [3]processUsage
}

type processUsage struct{ ticks, memory int64 }

const machineHeader = "CPU %: all stolen  proxy   mock client | mock: MB client: MB"

func newMachine(proxy, mock int) *machine {
	m := &machine{proc: "/proc", processes: [3]int{proxy, mock, os.Getpid()}}
	m.last, _ = m.read() //nolint:errcheck // state gives the same error
	return m
}

// state returns the columns of machineHeader for the time since the last call,
// or why there are none. 100% is all cores together.
func (m *machine) state() string {
	now, err := m.read()
	if err != nil {
		return err.Error()
	}
	last := m.last
	m.last = now
	percent := func(ticks int64) float64 { return 100 * float64(ticks) / float64(max(now.total-last.total, 1)) }
	var cpu, memory [3]string
	for i, p := range now.process {
		cpu[i], memory[i] = "-", "-"
		if p.memory > 0 {
			cpu[i] = fmt.Sprintf("%.1f", percent(p.ticks-last.process[i].ticks))
			memory[i] = fmt.Sprintf("%.1f", float64(p.memory)/(1<<20))
		}
	}
	return fmt.Sprintf("%10.1f %6.1f %6s %6s %6s | %8s %10s", percent(now.total-last.total-(now.idle-last.idle)),
		percent(now.stolen-last.stolen), cpu[0], cpu[1], cpu[2], memory[1], memory[2])
}

func (m *machine) read() (usage, error) {
	var u usage
	content, err := os.ReadFile(filepath.Join(m.proc, "stat"))
	if err != nil {
		return u, err
	}
	// cpu user nice system idle iowait irq softirq steal, then parts of user and nice
	line, _, _ := strings.Cut(string(content), "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 {
		return u, errors.New("unknown format of " + m.proc + "/stat")
	}
	for i, field := range fields[1:9] {
		ticks, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return u, err
		}
		u.total += ticks
		switch i {
		case 3, 4:
			u.idle += ticks
		case 7:
			u.stolen = ticks
		}
	}
	for i, id := range m.processes {
		u.process[i] = m.readProcess(id)
	}
	return u, nil
}

// readProcess returns zeros if there is no such process, or not anymore: the
// report goes on without it.
func (m *machine) readProcess(id int) processUsage {
	content, err := os.ReadFile(filepath.Join(m.proc, strconv.Itoa(id), "stat"))
	if err != nil {
		return processUsage{}
	}
	// ID (name) state ...: the name can have spaces and parentheses.
	text := string(content)
	fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])
	if len(fields) < 22 {
		return processUsage{}
	}
	number := func(i int) int64 {
		n, _ := strconv.ParseInt(fields[i], 10, 64) //nolint:errcheck // 0 is shown as unknown
		return n
	}
	return processUsage{ticks: number(11) + number(12), memory: number(21) * int64(os.Getpagesize())}
}
