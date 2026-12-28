"""Trial: find this runner's public UDP address with STUN, then try to reach
the other runners from the same port. Only used on a trial branch."""
import json, os, secrets, socket, struct, subprocess, sys, threading, time

NODE, PORT, TCP = sys.argv[1], 51820, 8099
STUN = [("stun.l.google.com", 19302), ("stun1.l.google.com", 19302), ("stun.cloudflare.com", 3478)]


def stun(sock, server):
    tid = secrets.token_bytes(12)
    try:
        ip = socket.gethostbyname(server[0])
        sock.sendto(struct.pack(">HHI", 1, 0, 0x2112A442) + tid, (ip, server[1]))
        end = time.time() + 2
        while time.time() < end:
            data, _ = sock.recvfrom(2048)
            if data[8:20] != tid:
                continue
            pos = 20
            while pos + 4 <= len(data):
                typ, n = struct.unpack(">HH", data[pos:pos + 4])
                if typ == 0x20:
                    port = struct.unpack(">H", data[pos + 6:pos + 8])[0] ^ 0x2112
                    raw = struct.unpack(">I", data[pos + 8:pos + 12])[0] ^ 0x2112A442
                    return [socket.inet_ntoa(struct.pack(">I", raw)), port]
                pos += 4 + n + (-n % 4)
    except OSError as e:
        print("stun", server[0], e, flush=True)
    return None


def tcp_listener():
    s = socket.create_server(("0.0.0.0", TCP))
    while True:
        c, _ = s.accept()
        c.sendall(b"hello " + NODE.encode())
        c.close()


def tcp_try(ip):
    try:
        with socket.create_connection((ip, TCP), 4) as c:
            c.settimeout(4)
            return c.recv(64).decode()
    except OSError as e:
        return "no: %s" % e


sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
sock.bind(("0.0.0.0", PORT))
sock.settimeout(1)
threading.Thread(target=tcp_listener, daemon=True).start()

seen = [stun(sock, s) for s in STUN]
print("public address per STUN server:", seen, flush=True)
first = next((s for s in seen if s), None)
local = subprocess.check_output(["hostname", "-I"], text=True).split()
pub = open("wg.pub").read().strip()
json.dump({"node": NODE, "seen": seen, "endpoint": first, "local": local, "pub": pub}, open("info.tmp", "w"))
os.rename("info.tmp", "info.json")

while not os.path.exists("peers.json"):  # keep the NAT mapping open
    print("mapping now:", stun(sock, STUN[0]), flush=True)
    time.sleep(3)

peers = [p for p in json.load(open("peers.json")) if p["node"] != NODE]
result = {p["node"]: {"heard_from": None, "they_hear_me": False} for p in peers}
sock.settimeout(0.05)
end, nxt = time.time() + 40, 0
while time.time() < end:
    if time.time() > nxt:
        nxt = time.time() + 0.3
        for p in peers:
            r = result[p["node"]]
            msg = f"trial {NODE} {int(r['heard_from'] is not None)}".encode()
            targets = {tuple(s) for s in p["seen"] if s}
            if r["heard_from"]:
                targets.add(tuple(r["heard_from"]))
            for t in targets:
                try:
                    sock.sendto(msg, t)
                except OSError as e:
                    print("send", e, flush=True)
    try:
        data, addr = sock.recvfrom(2048)
    except OSError:
        continue
    part = data.split()
    if len(part) == 3 and part[0] == b"trial" and part[1].decode() in result:
        r = result[part[1].decode()]
        r["heard_from"] = list(addr)
        r["they_hear_me"] |= part[2] == b"1"
for p in peers:
    if p["endpoint"]:
        result[p["node"]]["tcp_public"] = tcp_try(p["endpoint"][0])
    result[p["node"]]["tcp_private"] = tcp_try(p["local"][0])
time.sleep(10)  # the others may still try TCP
print("RESULT", json.dumps(result, indent=1), flush=True)
json.dump(result, open("result.tmp", "w"))
os.rename("result.tmp", "result.json")
