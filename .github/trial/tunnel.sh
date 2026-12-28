#!/bin/bash
# Trial: WireGuard between the runners, then measurements. The first usable node is the server.
set -u
N=$1
IDS=($(jq -r '[.[]|select(.ok)|.node]|sort|.[]' peers.json)); SRV=${IDS[0]}; C1=${IDS[1]:-x}; C2=${IDS[2]:-x}
echo "usable nodes: ${IDS[*]}"
[[ " ${IDS[*]} " == *" $N "* ]] || { echo "this node is not usable"; exit 0; }
ip -br link; ip route get 1.1.1.1 | head -1
sudo ip link add wg0 type wireguard || exit 1
sudo install -m 600 wg.key /etc/wireguard/  # AppArmor lets wg read keys only there
sudo wg set wg0 listen-port 51820 private-key /etc/wireguard/wg.key || exit 1
sudo ip addr add 10.99.$N.1/16 dev wg0
for i in $(seq 2 200); do sudo ip addr add 10.99.$N.$i/32 dev wg0; done
sudo ip link set wg0 mtu 1420 up
jq -r --arg n "$N" --slurpfile r result.json \
  '.[]|select(.ok and .node!=$n)|[.node,.pub,(($r[0][.node].heard_from // .endpoint // empty)|"\(.[0]):\(.[1])")]|@tsv' peers.json |
while read -r node pub ep; do
  sudo wg set wg0 peer "$pub" endpoint "$ep" allowed-ips 10.99.$node.0/24 persistent-keepalive 5 </dev/null
done
sleep 12
for p in "${IDS[@]}"; do
  [ "$p" = "$N" ] && continue
  echo "== ping node $p"; ping -c 20 -i 0.2 -q 10.99.$p.1
done
sudo wg show wg0 | grep -vE 'public key|private key'

if [ "$N" = "$SRV" ]; then
  sudo mkdir -p /srv/t && cd /srv/t
  head -c 1000 /dev/urandom | base64 -w0 | head -c 1000 | sudo tee 1k >/dev/null
  head -c 20000 /dev/urandom | base64 -w0 | head -c 20000 | sudo tee 20k >/dev/null
  echo "server { listen 10.99.$SRV.1:80; listen 127.0.0.1:80; root /srv/t; access_log /tmp/access.log; keepalive_requests 1000000;
    location ~ k\$ { access_log off; } }" | sudo tee /etc/nginx/sites-enabled/default >/dev/null
  sudo systemctl restart nginx
  iperf3 -s -B 10.99.$SRV.1 >/dev/null 2>&1 &
  LC_ALL=C mpstat 5 > /tmp/mpstat &
  echo go | sudo tee go-$C1 >/dev/null
  for i in $(seq 330); do
    grep -q done-$C1 /tmp/access.log 2>/dev/null && [ ! -e go-$C2 ] && echo go | sudo tee go-$C2 >/dev/null
    grep -q done-$C2 /tmp/access.log 2>/dev/null && break
    sleep 1
  done
  echo "== different client addresses seen by the server: $(grep '/ip' /tmp/access.log | cut -d' ' -f1 | sort -u | wc -l)"
  echo "== processor use of the server"; cat /tmp/mpstat
  echo "== same tests on this machine alone, no tunnel"
  for f in 1k 20k; do wrk -t2 -c64 -d8 --latency http://127.0.0.1/$f; done
  exit 0
fi

[ "$N" = "$C1" ] || [ "$N" = "$C2" ] || exit 0  # only pings from the spare nodes
ping -c 3 -q 10.99.$SRV.1 >/dev/null || { echo "NO CONNECTION TO THE SERVER"; exit 1; }
S=http://10.99.$SRV.1
curl -sf -o /dev/null --retry 200 --retry-delay 1 --retry-all-errors --connect-timeout 2 $S/go-$N || { echo "NO CONNECTION TO THE SERVER"; exit 1; }
t() { echo; echo "== $(date -u +%T) $1"; shift; LC_ALL=C mpstat 1 200 > /tmp/m & local m=$!; "$@"; kill -INT $m; wait $m 2>/dev/null; grep Average /tmp/m; }
t "iperf3 to the server" iperf3 -c 10.99.$SRV.1 -t 10 -f m
t "iperf3 from the server" iperf3 -c 10.99.$SRV.1 -t 10 -f m -R
t "1 KB, as fast as possible, 64 connections" wrk -t2 -c64 -d8 --latency $S/1k
t "1 KB, as fast as possible, 1000 connections" wrk -t4 -c1000 -d8 --latency $S/1k
t "20 KB, as fast as possible, 1000 connections" wrk -t4 -c1000 -d8 --latency $S/20k
t "1 KB, 3500 per second" hey -z 10s -c 500 -q 7 $S/1k
t "20 KB, 3500 per second" hey -z 10s -c 500 -q 7 $S/20k
ok=$(seq 1 200 | xargs -P 20 -I{} curl -s -o /dev/null -w "%{http_code}\n" --max-time 5 --interface 10.99.$N.{} $S/ip{} | grep -c 404)
echo "== requests from 200 own addresses that got an answer: $ok"
curl -s -o /dev/null $S/done-$N
