"""Opens direct UDP paths between GitHub-hosted runners, for connect-runners.sh.

    connect-runners.py <machine> <number of client machines> <direct: true or false>

A runner has no public address of its own: NAT gives each of its UDP ports a
public address and port. This asks STUN servers which one, writes it to
info.json, and waits for peers.json, with those of all machines. Then all
machines send to each other at the same time, which opens their NAT for each
other, and measure the delay between them. The machine with the lowest number
chooses who does what, and tells the others. The result is in roles.json; it is
{} if this machine did not hear of a choice.

It works only if NAT uses the same public port for all destinations (true in
Azure, not in Amazon's cloud): else the others cannot know where to send to.
"""

import itertools
import json
import os
import platform
import secrets
import socket
import struct
import sys
import time

PORT = 51820  # WireGuard takes over this port, and so the open path
STUN_SERVERS = [("stun.l.google.com", 19302), ("stun1.l.google.com", 19302), ("stun.cloudflare.com", 3478)]
MAGIC = 0x2112A442
# The machines notice up to 20 seconds after each other that all are there
CHOOSE_AFTER = 30  # seconds, for the machine that chooses
SEND_SECONDS = 65


def public_address(sock, server):
    """Returns [address, port] as this server sees it, or None (RFC 8489)."""
    transaction = secrets.token_bytes(12)
    try:
        sock.sendto(struct.pack(">HHI", 1, 0, MAGIC) + transaction, (socket.gethostbyname(server[0]), server[1]))
        end = time.time() + 2
        while time.time() < end:
            data, _ = sock.recvfrom(2048)
            if data[8:20] != transaction:
                continue
            pos = 20
            while pos + 4 <= len(data):
                kind, size = struct.unpack(">HH", data[pos : pos + 4])
                if kind == 0x20 and size == 8:  # XOR-MAPPED-ADDRESS, IPv4
                    port, address = struct.unpack(">HI", data[pos + 6 : pos + 12])
                    return [socket.inet_ntoa(struct.pack(">I", address ^ MAGIC)), port ^ (MAGIC >> 16)]
                pos += 4 + size + -size % 4
    except OSError as error:
        print(server[0], error, flush=True)
    return None


def write(name, content):
    """Writes the file at once: others wait until it exists."""
    with open(name + ".tmp", "w") as file:
        json.dump(content, file)
    os.rename(name + ".tmp", name)


def choose_roles(delays, wanted, direct, for_proxy=()):
    """Chooses the machines for mockbunny, the proxy, and the clients.

    delays[a][b] is the delay in ms from a to b; it is missing if they cannot
    reach each other. As many clients as wanted come first, then a short delay
    between the proxy and mockbunny: the proxy waits for mockbunny in nearly every
    request. Then the clients closest to the proxy. With direct there is no proxy:
    the clients use mockbunny. for_proxy are the machines that were started for the
    proxy: if there are any, one of them gets it, and the others do nothing.
    Returns {} if there is no way to have even one client.
    """

    def delay(a, b):
        return max(delays.get(a, {}).get(b, float("inf")), delays.get(b, {}).get(a, float("inf")))

    best, roles = None, {}
    normal = [machine for machine in sorted(delays) if machine not in for_proxy]
    for mock, target in itertools.product(normal, sorted(for_proxy) or normal):
        if (mock == target) != direct:
            continue
        between = 0 if direct else delay(mock, target)
        clients = [c for c in normal if c not in (mock, target) and max(delay(c, target), delay(c, mock)) < float("inf")]
        clients = sorted(clients, key=lambda c: (delay(c, target), c))[:wanted]
        if not clients or between == float("inf"):
            continue
        score = (-len(clients), between, sum(delay(c, target) for c in clients))
        if best is None or score < best:
            best, roles = score, {"mock": mock, "proxy": None if direct else target, "clients": sorted(clients)}
    return roles


def agree(sock, me, peers, wanted, direct, for_proxy=()):
    """Opens the paths to all peers, and returns the roles that all agree on."""
    addresses = {tuple(peer["address"]): peer["machine"] for peer in peers}
    chooser = min([me, *addresses.values()])
    delays = {me: {}}  # what each machine measured
    roles = None

    def send(address, **message):
        sock.sendto(json.dumps(message).encode(), address)

    sock.settimeout(0.05)
    start, send_at = time.monotonic(), 0
    while time.monotonic() < start + SEND_SECONDS:
        now = time.monotonic()
        if me == chooser and roles is None and now > start + CHOOSE_AFTER:
            reached = {me, *delays[me]}
            roles = choose_roles({machine: row for machine, row in delays.items() if machine in reached}, wanted, direct, for_proxy)
        if now >= send_at:
            send_at = now + 0.3
            for address in addresses:
                send(address, ping=now, delays=delays[me], roles=roles)
        try:
            data, address = sock.recvfrom(4096)
        except OSError:
            continue
        machine = addresses.get(address)
        # Not one of us, for example a late answer of a STUN server; or a machine
        # that is done, and already sends WireGuard's first message
        if machine is None or not data.startswith(b"{"):
            continue
        message = json.loads(data)
        if "pong" in message:
            measured = (time.monotonic() - message["pong"]) * 1000
            delays[me][machine] = min(measured, delays[me].get(machine, measured))
            continue
        send(address, pong=message["ping"])
        delays[machine] = {int(other): ms for other, ms in message["delays"].items()}
        if machine == chooser and message["roles"] is not None:
            roles = message["roles"]
    print("Delays in ms:", json.dumps(delays[me]), flush=True)
    return roles or {}


def main():
    me, wanted, direct = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3] == "true"
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("0.0.0.0", PORT))
    sock.settimeout(1)

    seen = [address for address in (public_address(sock, server) for server in STUN_SERVERS) if address]
    # One answer proves nothing: compare at least two
    reachable = len(seen) > 1 and all(address == seen[0] for address in seen)
    print("Same public port for all destinations:", reachable, flush=True)
    with open("wg.pub") as file:
        key = file.read().strip()
    write("info.json", {"machine": me, "reachable": reachable, "address": seen[0] if seen else None, "key": key, "processor": platform.machine()})

    while not os.path.exists("peers.json"):
        public_address(sock, STUN_SERVERS[0])  # NAT forgets a port that is not used
        time.sleep(3)
    with open("peers.json") as file:
        machines = json.load(file)
    # ARM machines are started only for the proxy
    for_proxy = [machine["machine"] for machine in machines if machine["processor"] == "aarch64"]
    peers = [machine for machine in machines if machine["reachable"] and machine["machine"] != me]
    roles = agree(sock, me, peers, wanted, direct, for_proxy) if reachable else {}
    sock.close()  # WireGuard needs the port
    write("roles.json", roles)


if __name__ == "__main__":
    main()
