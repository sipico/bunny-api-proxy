"""Shows what limits the speed of the workflow "Load test, multiple machines".

    measure-machine.py watch <pid file> <seconds>   a line per interval, until SIGTERM
    measure-machine.py report <directory>           one table of all machines, for the job summary

Each machine runs one program, so what else its processor does is nearly all the
WireGuard tunnel and the network below the program. 100% is all cores together.
"""

import json
import os
import pathlib
import signal
import subprocess
import sys
import time

COLUMNS = ["busy", "program", "tunnel", "stolen", "core", "in", "out"]
NAMES = {"mock": "mockbunny", "proxy": "proxy", "client": "load client"}


def read_state(pid_file):
    """Returns the counters of the kernel: they only go up."""
    state = {"time": time.monotonic(), "cores": []}
    for line in pathlib.Path("/proc/stat").read_text().splitlines():
        name, *fields = line.split()
        if name.startswith("cpu"):
            user, nice, system, idle, iowait, irq, softirq, steal = map(int, fields[:8])
            counters = {"busy": user + nice + system + irq + softirq + steal, "steal": steal, "idle": idle + iowait}
            if name == "cpu":
                state["all"] = counters
            else:
                state["cores"].append(counters)
    state["program"] = None  # not started yet, or ended
    try:
        pid = pathlib.Path(pid_file).read_text().strip()
        fields = pathlib.Path(f"/proc/{pid}/stat").read_text().rpartition(")")[2].split()
        state["program"] = int(fields[11]) + int(fields[12])
    except (OSError, IndexError):
        pass
    for way in ("rx", "tx"):
        state[way] = int(pathlib.Path(f"/sys/class/net/wg0/statistics/{way}_bytes").read_text())
    transfer = subprocess.run(["sudo", "wg", "show", "wg0", "transfer"], capture_output=True, text=True, check=True).stdout
    state["peers"] = {key: (int(received), int(sent)) for key, received, sent in map(str.split, transfer.splitlines())}
    return state


def compare(old, new):
    """Returns COLUMNS for the time between two states: percentages, and Mbit/s."""

    def share(old_counters, new_counters, name):
        total = sum(new_counters[n] - old_counters[n] for n in ("busy", "idle"))
        return 100 * (new_counters[name] - old_counters[name]) / max(total, 1)

    busy, stolen = share(old["all"], new["all"], "busy"), share(old["all"], new["all"], "steal")
    seconds = new["time"] - old["time"]
    program = 0
    if new["program"] is not None:
        ticks = new["program"] - (old["program"] or 0)
        program = 100 * ticks / os.sysconf("SC_CLK_TCK") / seconds / len(new["cores"])
    return {
        "busy": busy,
        "program": program,
        "tunnel": max(busy - stolen - program, 0),
        "stolen": stolen,
        "core": max(share(a, b, "busy") for a, b in zip(old["cores"], new["cores"])),
        "in": (new["rx"] - old["rx"]) * 8 / 1e6 / seconds,
        "out": (new["tx"] - old["tx"]) * 8 / 1e6 / seconds,
        "peers": {  # traffic from and to each other machine
            key: [(new["peers"][key][i] - old["peers"][key][i]) * 8 / 1e6 / seconds for i in (0, 1)] for key in new["peers"]
        },
    }


def watch(pid_file, interval):
    """Writes a line per interval, and the busiest one to busiest.json."""
    peers = json.loads(pathlib.Path(os.environ["RUNNER_TEMP"], "net/peers.json").read_text())
    machines = {peer["key"]: str(peer["machine"]) for peer in peers}
    signal.signal(signal.SIGTERM, lambda *_: sys.exit())
    print("Processor in %, 'core' is the busiest one; traffic of the tunnel in Mbit/s")
    print("%-8s" % "time", *("%8s" % name for name in COLUMNS), flush=True)
    busiest, old = None, read_state(pid_file)
    while True:
        time.sleep(interval)
        new = read_state(pid_file)
        line = compare(old, new)
        print(time.strftime("%H:%M:%S"), *("%8.1f" % line[name] for name in COLUMNS), flush=True)
        if busiest is None or line["busy"] > busiest["busy"]:
            line["peers"] = {machines[key]: traffic for key, traffic in line["peers"].items()}
            busiest = line
            pathlib.Path("busiest.tmp").write_text(json.dumps(busiest))
            os.rename("busiest.tmp", "busiest.json")
        old = new


def read_pairs(path):
    """Reads lines with the number of a machine and values."""
    if not path.exists():
        return {}
    return {line.split()[0]: line.split()[1:] for line in path.read_text().splitlines() if line.strip()}


def report(directory):
    """Reads the artifacts load-test-<attempt>-<machine>-<role>."""
    rows, tunnels, limits = [], [], []
    for path in sorted(pathlib.Path(directory).glob("load-test-*-*-*"), key=lambda path: path.name.split("-")[3]):
        number, role = path.name.split("-")[3:5]
        if not (path / "busiest.json").exists():
            print(f"Machine {number} ({NAMES.get(role, role)}) has no measurements.\n")
            continue
        line = json.loads((path / "busiest.json").read_text())
        name = f"{number}: {NAMES.get(role, role)}"
        rows.append([name] + ["%.0f" % line[column] for column in COLUMNS])
        if line["busy"] > 90:
            limits.append(f"the processor of machine {name} ({line['busy']:.0f}% busy, of which the tunnel {line['tunnel']:.0f}%)")
        speeds = read_pairs(path / "speeds.txt")  # only the machine that gets the load has it
        for other, delay in read_pairs(path / "delays.txt").items() if speeds else ():
            to, back = speeds.get(other, ["?", "?"])
            used_back, used_to = line["peers"].get(other, [0, 0])
            tunnels.append([f"{number} to {other}", delay[0], to, "%.0f" % used_to, back, "%.0f" % used_back])
            if "?" not in (to, back) and (used_to > 0.7 * float(to) or used_back > 0.7 * float(back)):
                limits.append(f"the tunnel between machines {number} and {other}")

    def table(header, lines):
        print("|" + "|".join(header) + "|\n|" + "---|" * len(header))
        for line in lines:
            print("|" + "|".join(line) + "|")
        print()

    print("### What was the limit?\n")
    print("Probably " + " and ".join(limits) + ".\n" if limits else
          "No machine was more than 90% busy. Then it is the waiting: the delay between the machines, "
          "the number of clients, or something in the proxy that does one thing at a time.\n")
    print("The busiest 30 seconds of each machine. 100% is all cores together.\n")
    table(["Machine", "Busy %", "Program %", "Tunnel and network %", "Stolen %", "Busiest core %", "In, Mbit/s", "Out, Mbit/s"], rows)
    print("The tunnel: its speed, measured before the load, and how much of it was used in those 30 seconds, in Mbit/s.\n")
    table(["Machines", "Delay, ms", "Speed", "Used", "Speed back", "Used back"], tunnels)


if __name__ == "__main__":
    if sys.argv[1] == "watch":
        watch(sys.argv[2], float(sys.argv[3]))
    else:
        report(sys.argv[2])
