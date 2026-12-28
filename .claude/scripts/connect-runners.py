"""Opens a direct UDP path between GitHub-hosted runners, for connect-runners.sh.

A runner has no public address of its own: NAT gives each of its UDP ports a
public address and port. This asks STUN servers which one, writes it to
info.json, and waits for peers.json, with those of all machines. Then all
machines send to each other at the same time, which opens their NAT for each
other. The result is in paths.json.

It works only if NAT uses the same public port for all destinations (true in
Azure, not in Amazon's cloud): else the others cannot know where to send to.
"""

import json
import os
import secrets
import socket
import struct
import sys
import time

PORT = 51820  # WireGuard takes over this port, and so the open path
STUN_SERVERS = [("stun.l.google.com", 19302), ("stun1.l.google.com", 19302), ("stun.cloudflare.com", 3478)]
MAGIC = 0x2112A442
SEND_SECONDS = 25  # more than the machines differ in noticing that all are there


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


def open_paths(sock, me, peers):
    """Sends to all peers, and returns the address at which each one answers."""
    paths = {}
    sock.settimeout(0.05)
    end, send_at = time.time() + SEND_SECONDS, 0
    while time.time() < end:
        if time.time() >= send_at:
            send_at = time.time() + 0.3
            for peer in peers:
                sock.sendto(b"load-test %d" % me, tuple(paths.get(peer["machine"], peer["address"])))
        try:
            data, address = sock.recvfrom(2048)
        except OSError:
            continue
        for peer in peers:
            if data == b"load-test %d" % peer["machine"]:
                paths[peer["machine"]] = list(address)
    return paths


def main():
    me = int(sys.argv[1])
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.bind(("0.0.0.0", PORT))
    sock.settimeout(1)

    seen = [address for address in (public_address(sock, server) for server in STUN_SERVERS) if address]
    # One answer proves nothing: compare at least two
    reachable = len(seen) > 1 and all(address == seen[0] for address in seen)
    print("Same public port for all destinations:", reachable, flush=True)
    with open("wg.pub") as file:
        key = file.read().strip()
    write("info.json", {"machine": me, "reachable": reachable, "address": seen[0] if seen else None, "key": key})

    while not os.path.exists("peers.json"):
        public_address(sock, STUN_SERVERS[0])  # NAT forgets a port that is not used
        time.sleep(3)
    with open("peers.json") as file:
        peers = [peer for peer in json.load(file) if peer["reachable"] and peer["machine"] != me]
    write("paths.json", open_paths(sock, me, peers) if reachable else {})


main()
