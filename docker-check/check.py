"""Temporary: runs the proxy in a real Docker container with little memory, old and new.

check.py 0 or 1  for each second line below, old and new: a new container, the load, the memory of its cgroup.
"""
import glob, json, os, subprocess, sys, time, urllib.request

KEY, MOCK = "load-test-key-load-test", "https://localhost:8081"
# processor, MB, records per zone, zones, scenario, clients, others at the same time
CASES = [
    (0.5, 256, 20, 32, "getzone", 2048, None),
    (0.5, 256, 20, 32, "acme", 2048, None),
    (0.25, 128, 20, 32, "getzone", 1024, None),
    (0.25, 128, 20, 32, "acme", 1024, None),
    (0.25, 128, 20, 32, "getzone", 64, "slowbody:6000"),
    (0.25, 128, 20, 32, "getzone", 64, "bighdr:6000"),
    (0.5, 256, 20, 32, "getzone", 64, "bighdr:6000"),
    (0.5, 256, 20, 32, "getzone", 64, "slowbody:6000"),
    (0.25, 128, 20, 32, "getzone", 64, "raw:6000"),
    (0.5, 128, 2300, 2, "getzone", 300, None),
]


def sh(*args, **kw):
    return subprocess.run(args, capture_output=True, text=True, **kw).stdout.strip()


def healthy():
    try:
        return urllib.request.urlopen("http://127.0.0.1:8080/health", timeout=2).status == 200
    except OSError:
        return False


def memory(group):
    """The highest memory until now, and that of the sockets at this moment, in MB."""
    try:
        sock = next(int(line.split()[1]) for line in open(group + "/memory.stat") if line.startswith("sock "))
        return int(open(group + "/memory.peak").read()) >> 20, sock >> 20
    except OSError:
        return 0, 0


def run(image, cpu, mb, records, zones, scenario, clients, others):
    work = os.path.abspath("work")
    subprocess.run(["rm", "-rf", work], check=True)
    os.makedirs(work)
    mock = subprocess.Popen(["./mockbunny"], env=dict(os.environ, BUNNY_API_KEY=KEY, PORT="8081", TLS_CERT_FILE=work + "/cert.pem"),
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(1)
    os.chmod(work + "/cert.pem", 0o644)  # the user in the container is another one
    env = {"BUNNY_API_KEY": KEY, "BUNNY_API_URL": MOCK, "SSL_CERT_FILE": "/cert.pem", "GOGC": "400", "GOMEMLIMIT": f"{mb * 78 // 100}MiB"}
    if image == "new":
        env["GOMAXPROCS"] = "1"  # as in the examples of the pull request
    container = sh("docker", "run", "-d", "--network", "host", f"--cpus={cpu}", f"--memory={mb}m", f"--memory-swap={mb}m",
                   "--ulimit", "nofile=65536", "-v", work + "/cert.pem:/cert.pem:ro", *(f"--env={k}={v}" for k, v in env.items()), image)
    for _ in range(100):
        if healthy():
            break
        time.sleep(0.1)
    group = (glob.glob(f"/sys/fs/cgroup/system.slice/docker-{container}.scope") + ["/none"])[0]
    out = sh("./stress", "-setup", "work/state.json", "-mock", MOCK, "-records", str(records), "-zones", str(zones))
    load = ["./stress", "-state", "work/state.json", "-mock", MOCK]
    background = None
    sample = []
    if others:
        kind, n = others.split(":")
        before = memory(group)
        background = subprocess.Popen([*load, "-s", kind, "-n", n, "-d", "12s"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(1)
        sample.extend([before, memory(group)])
        time.sleep(1)
    test = subprocess.Popen([*load, "-s", scenario, "-n", str(clients), "-d", "8s"], stdout=subprocess.PIPE, text=True)
    while test.poll() is None:
        sample.append(memory(group))
        time.sleep(0.2)
    peak, sock = max(m[0] for m in sample + [(0, 0)]), max(m[1] for m in sample + [(0, 0)])
    if background:
        background.wait()
    state = json.loads(sh("docker", "inspect", "--format", "{{json .State}}", container))
    result = "STOPPED" if not state["Running"] else "ok" if healthy() else "NOT HEALTHY"
    print(f"| {image} | {cpu}, {mb} MB | {scenario} {clients}{f' ({records} records)' if records > 20 else ''}{f' + {others}' if others else ''} | {result} | {peak} | {sock} | {out}{test.stdout.read().strip()} |", flush=True)
    sh("docker", "rm", "-f", container)
    mock.kill()
    mock.wait()


print("| image | size | load | result | peak MB | of that sockets, at most | answers |\n|---|---|---|---|---|---|---|", flush=True)
for case in CASES[int(sys.argv[1])::2]:
    for image in ("old", "new"):  # on the same machine
        run(image, *case)
