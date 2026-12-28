"""Shows what limits the speed of the workflow "Load test, multiple machines".

    measure-machine.py watch <pid file> <seconds>   a line per interval, until SIGTERM
    measure-machine.py report <directory>           one table of all machines, for the job summary

Each machine runs one program, so what else its processor does is nearly all the
WireGuard tunnel and the network below the program. 100% is all cores together.
"""

import itertools
import json
import os
import pathlib
import re
import signal
import statistics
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


def read_client(path):
    """Returns the mean requests per second and median answer time in ms, from the
    lines of the load client: seconds, right/s, p50 ms, and more, then a |."""
    lines = re.findall(r"^ *\d+ +(\d+) +([\d.]+) .*\|", path.read_text(), re.MULTILINE) if path.exists() else []
    if not lines:
        return None
    return statistics.mean(float(rate) for rate, _ in lines), statistics.median(float(p50) for _, p50 in lines)


STEP = ["clients", "right", "speed", "p50", "p99", "max", "failed", "wrong", "memory", "recovered"]


def read_steps(path):
    """Returns the lines "step ..." at the end of a load client with -steps."""
    lines = re.findall(r"^step (\d.*)$", path.read_text(), re.MULTILINE) if path.exists() else []
    return [{name: float("inf") if value == "never" else float(value) for name, value in zip(STEP, line.split())} for line in lines]


def add_up(all_steps):
    """Makes one list of steps from those of each client machine."""
    result = []
    for lines in itertools.zip_longest(*all_steps):
        lines = [line for line in lines if line]  # a client machine stops when the proxy does not recover
        step = {name: max(line[name] for line in lines) for name in STEP}
        for name in ("clients", "right", "speed", "failed", "wrong"):
            step[name] = sum(line[name] for line in lines)
        step["machines"] = len(lines)
        step["percent"] = 100 * step["failed"] / max(step["right"] + step["failed"], 1)
        result.append(step)
    return result


def conclude_steps(steps, target, machines, no_memory):
    """Says in words what the breaking point of the target is, with this number of client machines."""
    best = max(steps, key=lambda step: step["speed"])
    text = [f"The most right answers per second were {best['speed']:.0f}, with {best['clients']:.0f} clients."]
    if wrong := sum(step["wrong"] for step in steps):
        text.insert(0, f"THERE WERE {wrong:.0f} WRONG ANSWERS THAT DO NOT COME FROM TOO MUCH LOAD.")
    if any(step["machines"] < machines for step in steps):
        text.append("Not all client machines did all steps, so there were fewer clients than planned.")
    if bad := next((step for step in steps if step["failed"] > 0), None):
        if bad is not steps[0]:
            last = steps[steps.index(bad) - 1]
            text.append(f"With up to {last['clients']:.0f} clients, no request failed.")
        if not (no_memory and bad is steps[-1]):  # else most of it is from after the end
            text.append(f"With {bad['clients']:.0f} clients, {bad['percent']:.1f}% of the requests failed.")
    else:
        text.append(f"No request failed, up to {steps[-1]['clients']:.0f} clients: the breaking point is higher.")
    if no_memory:
        text.append(f"With {steps[-1]['clients']:.0f} clients, {target} was stopped for lack of memory.")
    elif stuck := next((step for step in steps if step["recovered"] == float("inf")), None):
        text.append(f"After {stuck['clients']:.0f} clients, {target} did not answer normally again in time.")
    else:
        text.append(f"After each step, {target} answered normally again within {max(step['recovered'] for step in steps):.1f} seconds.")
    return " ".join(text)


def conclude(machines, limits, clients, delays, missing):
    """Says in words what limited the speed.

    machines are (busy %, name), clients are (requests per second, median ms) per
    number of the machine, and delays are those from the machine with the load.
    """
    if not machines or not clients:
        return "There are not enough measurements to say it."
    text = []
    if missing:
        text.append("Incomplete, because there are no measurements of " + " and ".join(missing) + ".")
    busy, name = max(machines)
    text.append(f"All clients together got {sum(rate for rate, _ in clients.values()):.0f} right answers per second. "
                f"The busiest machine was {name}, {busy:.0f}% busy.")
    if limits:
        return " ".join([*text, "The limit was probably " + " and ".join(limits) + "."])
    # Of the client for which the network explains the least
    to_mock = delays.get("mock", 0)
    number = max(clients, key=lambda n: clients[n][1] / (delays.get(n, 0) + to_mock + 1))
    p50, network = clients[number][1], delays.get(number, 0) + to_mock
    text.append(f"Half of the answers to client machine {number} took more than {p50:.0f} ms, with {network:.0f} ms delay in the network.")
    if float(os.environ.get("RATE") or 0) > 0:
        text.append(f"The input rate allows {os.environ['RATE']} requests per second for each client machine: if they got that, it was the limit.")
    elif p50 > 3 * network + 20:
        text.append("So requests probably wait in a line at the machine that gets the load, or at mockbunny behind it, although "
                    "no processor is full: look for something that does one thing at a time.")
    elif network > p50 / 2:
        text.append("So most of the time is the network: with more clients at the same time, there may be more requests per second.")
    else:
        text.append("That is no clear limit: try more clients at the same time.")
    return " ".join(text)


def report(directory):
    """Reads the artifacts load-test-<attempt>-<machine>-<role>."""
    rows, tunnels, machines, limits, missing = [], [], [], [], []
    clients, delays, mock, all_steps = {}, {}, None, []
    group = ""  # group.txt of the proxy
    target = "mockbunny" if os.environ.get("DIRECT") == "true" else "the proxy"
    machines_wanted = int(os.environ.get("CLIENTS") or 1)
    for path in sorted(pathlib.Path(directory).glob("load-test-*-*-*"), key=lambda path: path.name.split("-")[3]):
        number, role = path.name.split("-")[3:5]
        name = f"{number}: {NAMES.get(role, role)}"
        if role == "client" and (client := read_client(path / "result.txt")):
            clients[number] = client
            all_steps.append(read_steps(path / "result.txt"))
        if role == "proxy":
            if (path / "group.txt").exists():
                group = (path / "group.txt").read_text()
            if (held := re.search(r"held it back in (\d+)%", group)) and int(held[1]) > 50:
                limits.append("the part of the processor that the proxy got")
        if role == "mock":
            mock = number
        if not (path / "busiest.json").exists():
            missing.append(name)
            continue
        line = json.loads((path / "busiest.json").read_text())
        machines.append((line["busy"], name))
        rows.append([name] + ["%.0f" % line[column] for column in COLUMNS])
        if line["busy"] > 85:  # the mean of 30 seconds, so it was full for a part of them
            limits.append(f"the processor of machine {name} (of which the tunnel {line['tunnel']:.0f}%)")
        speeds = read_pairs(path / "speeds.txt")  # only the machine that gets the load has it
        if not speeds:
            continue
        for other, (delay, *_) in read_pairs(path / "delays.txt").items():
            delays[other] = float(delay)
            to, back = speeds.get(other, ["?", "?"])
            used_back, used_to = line["peers"].get(other, [0, 0])
            tunnels.append([f"{number} to {other}", delay, to, "%.0f" % used_to, back, "%.0f" % used_back])
            if "?" not in (to, back) and (used_to > 0.7 * float(to) or used_back > 0.7 * float(back)):
                limits.append(f"the tunnel between machines {number} and {other}")
        fastest = [max(float(speed[way]) for speed in speeds.values()) for way in (0, 1)]
        if line["out"] > 0.7 * fastest[0] or line["in"] > 0.7 * fastest[1]:
            limits.append(f"the network of machine {name}")
    delays["mock"] = delays.get(mock, 0)

    def table(header, lines):
        print("|" + "|".join(header) + "|\n|" + "---|" * len(header))
        for line in lines:
            print("|" + "|".join(line) + "|")
        print()

    if steps := add_up(all_steps):
        print(f"### Breaking point of {target}\n")
        print(conclude_steps(steps, target, machines_wanted, "LACK OF MEMORY" in group) + "\n")
        print(group.replace("\n", "\n\n"))
        table(["Clients", "Right answers per second", "Half of them within, ms", "99% within, ms", "Slowest, ms", "Failed", "Failed %", "Wrong for another reason",
               "Memory of the proxy, MB", "Normal again after, s"],
              [["%.0f" % step[name] for name in ("clients", "speed", "p50", "p99", "max", "failed")] + ["%.1f" % step["percent"], "%.0f" % step["wrong"], "%.0f" % step["memory"],
               "never" if step["recovered"] == float("inf") else "%.1f" % step["recovered"]] for step in steps])
        print("The times are of the slowest client machine. Memory is that of the program, as far as it could still tell.\n")

    print("### What was the limit?\n")
    if "LACK OF MEMORY" in group:
        print("The proxy ended during the load. After that, the clients only tried to connect, so the numbers below say little.\n")
    else:
        print(conclude(machines, limits, clients, delays, missing) + "\n")
    print("The busiest 30 seconds of each machine. 100% is all cores together.\n")
    table(["Machine", "Busy %", "Program %", "Tunnel and network %", "Stolen %", "Busiest core %", "In, Mbit/s", "Out, Mbit/s"], rows)
    print("The tunnel: its speed, measured before the load, and how much of it was used in those 30 seconds, in Mbit/s.\n")
    table(["Machines", "Delay, ms", "Speed", "Used", "Speed back", "Used back"], tunnels)
    print("What the clients got.\n")
    table(["Client machine", "Right answers per second", "Half of them within, ms"],
          [[number, "%.0f" % rate, "%.0f" % p50] for number, (rate, p50) in clients.items()])


if __name__ == "__main__":
    if sys.argv[1] == "watch":
        watch(sys.argv[2], float(sys.argv[3]))
    else:
        report(sys.argv[2])
