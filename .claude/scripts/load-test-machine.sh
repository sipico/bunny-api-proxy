#!/bin/bash
# What one machine does in the workflow "Load test, multiple machines", after
# connect-runners.sh has connected it and set ROLE, MOCK, PROXY, and CLIENTS.
#
# The target is the machine that gets the load: the proxy, or with DIRECT=true
# mockbunny. It first measures the tunnel, and waits until all clients are done.
#
# mockbunny and the target have a small web server (port 8000, only in the
# tunnel) with what the other machines need. A file is there when the program is
# ready, so the others wait for it. The clients tell in the same way that they
# are ready or done, with a request that is in the log of that server. When all
# are ready, the target has the file "go", and the load starts everywhere.
#
# SIZE is how much of its machine the proxy gets. With STEPS, the run looks for
# the breaking point of the proxy: that it is stopped for lack of memory is then a
# result, and no failure.
#
# Runs in the directory with the programs. For the report it leaves *.txt, *.log
# and busiest.json, see measure-machine.py.
set -euo pipefail

here=$(dirname "$(realpath "$0")")
export BUNNY_API_KEY=load-test-key  # not a real key
export SSL_CERT_FILE=cert.pem       # a setting of Go: programs trust the certificate in it, and still check it
my_ip=10.99.$MACHINE.1
mkdir -p share

if [ "$DIRECT" = true ]; then
  target_machine=$MOCK target_ip=$MOCK_IP target_port=8081 pid_file=mockbunny.pid
else
  target_machine=$PROXY target_ip=$PROXY_IP target_port=8080 pid_file=proxy.pid
fi

fail() {
  echo "::error::$1"
  exit 1
}

gone() { bash "$here/connect-runners.sh" gone "$1"; }

running() { kill -0 "$(cat "$1")" 2> /dev/null; }

# get downloads a file from the web server of machine $1, when it is there.
get() {
  until curl -sf -m 5 -o "$2" "http://10.99.$1.1:8000/$2"; do
    sleep 1
    if gone "$1"; then fail "Machine $1 does not answer any more, no $2 from it"; fi
  done
}

serve() { python3 -m http.server 8000 --bind "$my_ip" --directory share > share.log 2>&1 & }

# watch_machine measures this machine during the load.
watch_machine() {
  python3 "$here/measure-machine.py" watch "$1" 30 > machine.txt 2>&1 &
  watch_pid=$!
}

stop_watching() { kill "$watch_pid" || true; }

# measure_tunnel measures the speed to these machines, in Mbit/s: before the load,
# one after the other.
measure_tunnel() {
  local other to from
  mbits() { timeout 20 iperf3 -c "10.99.$other.1" -P 4 -t 4 -J "$@" | jq '.end.sum_received.bits_per_second / 1e6 | round'; }
  for other in "$@"; do
    for _ in $(seq 30); do  # until its iperf3 is there
      timeout 10 iperf3 -c "10.99.$other.1" -t 1 > /dev/null 2>&1 && break
      sleep 2
    done
    to=$(mbits) && from=$(mbits -R) || { echo "::warning::No speed of the tunnel to machine $other"; continue; }
    echo "$other $to $from" >> speeds.txt
    echo "Speed of the tunnel to machine $other: $to Mbit/s, and back: $from Mbit/s"
  done
}

# wait_for_clients waits until all clients are ready, or done, and collects the
# addresses from which they come. If a machine or program that the test needs has
# stopped, it makes the file "failed", and does not wait any longer. With STEPS,
# the clients notice themselves that the proxy has ended.
wait_for_clients() {
  local client machine
  for client in $CLIENTS; do
    until grep -q "GET /$1-$client " share.log; do
      sleep 2
      ss -Htn state established "( sport = :$target_port )" | awk '{ print $4 }' | sed 's/:[0-9]*$//' >> addresses
      sort -u -o addresses addresses
      if [ -n "$STEPS" ] && [ "$1" = done ]; then
        :
      elif ! running "$pid_file"; then  # the report has the reason
        touch failed
        return
      fi
      if [ "$1" = ready ] && grep -q "GET /done-$client " share.log; then
        echo "::error::The setup of client machine $client did not work"
        touch failed
        return
      fi
      for machine in "$client" "$MOCK"; do
        if [ "$machine" != "$MACHINE" ] && gone "$machine"; then
          echo "::error::Machine $machine does not answer any more"
          touch failed
          return
        fi
      done
    done
  done
}

# run_load is the part of the target during the load.
run_load() {
  wait_for_clients ready
  if [ -e failed ]; then return; fi
  touch share/go
  echo "The load starts"
  watch_machine "$pid_file"
  wait_for_clients done
  stop_watching
  echo "Different addresses of clients: $(wc -l < addresses)" | tee -a result.txt
}

start_mockbunny() {
  local version
  PORT=8081 TLS_CERT_FILE=cert.pem TLS_CERT_IPS=$MOCK_IP ./mockbunny > mockbunny.log 2>&1 &
  echo $! > mockbunny.pid
  version=$(curl -sf -m 10 --retry 20 --retry-delay 1 --retry-all-errors --cacert cert.pem -o /dev/null -w '%{http_version}' "https://$MOCK_IP:8081/admin/state") || { cat mockbunny.log; exit 1; }
  echo "mockbunny answers with HTTP/$version"
  [ "$version" = 2 ]
  cp cert.pem share/
}

mock() {
  iperf3 -s -B "$my_ip" > /dev/null 2>&1 &
  if [ "$DIRECT" = true ]; then
    measure_tunnel $CLIENTS
    start_mockbunny
    serve
    echo "$BUNNY_API_KEY" > share/token
    run_load
  else
    start_mockbunny
    serve
    get "$PROXY" go
    watch_machine mockbunny.pid
    until curl -sf -m 5 -o /dev/null "http://$PROXY_IP:8000/end"; do
      sleep 5
      running mockbunny.pid || break
      if gone "$PROXY"; then fail "The machine of the proxy does not answer any more"; fi
    done
    stop_watching
  fi
  if ! running mockbunny.pid; then
    tail -n 50 mockbunny.log
    fail "mockbunny has ended"
  fi
  echo "Memory of mockbunny at the end: $(ps -o rss= -p "$(cat mockbunny.pid)") KB" | tee -a result.txt
  [ ! -e failed ] || fail "A client machine has stopped"
}

proxy_state() {
  curl -s -m 10 "http://$PROXY_IP:9090/metrics" | grep -E '^(go_goroutines|process_open_fds|process_resident_memory_bytes|go_memstats_heap_inuse_bytes) ' || echo "The proxy does not answer."
  ls -l proxy.db* || true
}

# The limits are those of the kernel, as Docker sets them. Also a proxy with the
# whole machine gets such a group: the kernel then counts its memory.
group=/sys/fs/cgroup/proxy
settings=()  # of Go, for the proxy

make_group() {
  local cpu=max memory=max  # cpu is microseconds of processor time in each 100000
  case $SIZE in
    "whole machine") ;;
    "1 core, 5 GB") cpu=100000 memory=5G settings=(GOMEMLIMIT=4000MiB) ;;
    "1 core, 512 MB") cpu=100000 memory=512M settings=(GOMEMLIMIT=400MiB) ;;
    "1/2 core, 256 MB") cpu=50000 memory=256M settings=(GOMEMLIMIT=200MiB GOMAXPROCS=1) ;;
    "1/4 core, 128 MB") cpu=25000 memory=128M settings=(GOMEMLIMIT=100MiB GOMAXPROCS=1) ;;
    *) fail "Unknown size of the proxy: $SIZE" ;;
  esac
  # With limits, as "Memory" and "Processor" in docs/DEPLOYMENT.md say
  if [ "$memory" != max ]; then settings+=(GOGC=400); fi
  sudo mkdir "$group"
  echo "$cpu 100000" | sudo tee "$group/cpu.max" > /dev/null
  echo "$memory" | sudo tee "$group/memory.max" > /dev/null
  echo 0 | sudo tee "$group/memory.swap.max" > /dev/null
}

group_state() {
  local stopped
  echo "The proxy had: $(uname -m), $SIZE${settings[*]:+, ${settings[*]}}"
  echo "Most memory used, with files and connections: $(($(cat $group/memory.peak) / 1024 / 1024)) MB"
  awk '{ v[$1] = $2 } END { if (v["nr_periods"]) printf "The limit of the processor held it back in %.0f%% of the time that it ran\n", 100 * v["nr_throttled"] / v["nr_periods"] }' $group/cpu.stat
  stopped=$(awk '$1 == "oom_kill" { print $2 }' $group/memory.events)
  if [ "$stopped" != 0 ]; then echo "THE PROXY WAS STOPPED FOR LACK OF MEMORY."; fi
}

proxy() {
  local logs=. logged
  # With STEPS, a crash of the proxy is possible, and this log and the results are
  # public: only a summary goes there
  if [ -n "$STEPS" ]; then logs=$RUNNER_TEMP; fi
  get "$MOCK" cert.pem
  measure_tunnel "$MOCK" $CLIENTS
  # Only the errors in the log are kept: the rest would fill the disk
  make_group
  (
    pid=$BASHPID
    echo "$pid" | sudo tee "$group/cgroup.procs" > /dev/null
    BUNNY_API_URL=https://$MOCK_IP:8081 DATABASE_PATH=proxy.db METRICS_LISTEN_ADDR=$PROXY_IP:9090 \
      exec env "${settings[@]}" ./bunny-api-proxy
  ) > >(grep --line-buffered '"level":"ERROR"' > "$logs/errors.log") 2> "$logs/stderr.log" &
  echo $! > proxy.pid
  curl -sf -m 10 --retry 20 --retry-delay 1 --retry-connrefused -o /dev/null "http://$PROXY_IP:8080/ready"
  { echo "Before the load:"; proxy_state; echo; } 2>&1 | tee result.txt

  # The proxy takes its master key only until there is an admin token, so the
  # load clients get this token instead. It is worth nothing: only this run has
  # this proxy.
  curl -sf -m 10 -H "AccessKey: $BUNNY_API_KEY" -d '{"name":"load-machines","is_admin":true}' "http://$PROXY_IP:8080/admin/api/tokens" | jq -re .token > token
  serve
  mv token share/
  run_load

  [ -e failed ] || ! running proxy.pid || sleep 90  # longer than the 60 seconds after which the proxy closes unused connections
  {
    echo "After the load, and 90 seconds without load:"
    proxy_state
    echo "Errors in the log of the proxy, by message:"
    logged=$(jq -r .msg "$logs/errors.log" | sort | uniq -c || true)  # the last line may be incomplete
    echo "$logged"
    if [[ "$logged" == *Panic* ]]; then
      echo "THE PROXY HAD A PANIC."
      touch panic
    fi
    group_state | tee group.txt
    if kill "$(cat proxy.pid)" 2> /dev/null; then
      echo "The proxy was still running."
    else
      echo "THE PROXY HAS ENDED."
      if ! grep -q "LACK OF MEMORY" group.txt; then
        touch failed
        if [ -n "$STEPS" ]; then echo "Not for lack of memory. The reason is not shown, because this log is public."; fi
      elif [ -z "$STEPS" ]; then
        touch failed
      elif [ -e failed ]; then
        echo "The memory was not enough for the setup, or another machine stopped too."
      fi
    fi
    sleep 5
    if [ -z "$STEPS" ]; then head -n 100 stderr.log; fi  # Go prints the reason first
  } 2>&1 | tee -a result.txt
  touch share/end  # for mockbunny
  for _ in $(seq 60); do
    grep -q 'GET /end .* 200 ' share.log && break
    sleep 1
  done
  [ ! -e panic ] || fail "The proxy had a panic while it handled a request"
  [ ! -e failed ] || fail "The proxy or another machine has stopped"
}

client() {
  local addresses i options=() load_pid
  trap 'curl -s -m 5 --retry 5 --retry-all-errors -o /dev/null "http://$target_ip:8000/done-$MACHINE"' EXIT
  iperf3 -s -B "$my_ip" > /dev/null 2>&1 &
  get "$target_machine" token
  get "$MOCK" cert.pem
  # Each new connection to the target comes from the next of 200 addresses
  addresses=$(for i in $(seq 0 199); do echo -n "$i : 10.99.$MACHINE.$((i + 1)), "; done)
  sudo nft -f - << NFT
table ip load {
  chain addresses {
    type nat hook postrouting priority srcnat;
    ip daddr $target_ip tcp dport $target_port snat to numgen inc mod 200 map { ${addresses%, } }
  }
}
NFT
  if [ "$DIRECT" = true ]; then
    options=(-direct)
  else
    options=(-proxy "http://$PROXY_IP:8080" -metrics "http://$PROXY_IP:9090/metrics")
  fi
  if [ -n "$STEPS" ]; then
    options+=(-steps "$STEPS")
  else
    options+=(-workers "$WORKERS")
  fi
  ./loadclient "${options[@]}" -mock "https://$MOCK_IP:8081" -key "$(cat token)" -duration "$DURATION" -interval "$INTERVAL" \
    -zones "$ZONES" -rate "$RATE" -start-file start > >(tee result.txt) 2>&1 &
  load_pid=$!
  echo "$load_pid" > loadclient.pid
  until grep -qs "The setup is done" result.txt; do
    running loadclient.pid || fail "The setup of the load client did not work"
    sleep 1
  done
  curl -s -m 5 --retry 5 --retry-all-errors -o /dev/null "http://$target_ip:8000/ready-$MACHINE"
  get "$target_machine" go
  touch start
  watch_machine loadclient.pid
  # Do not go on for hours if the target has stopped
  while sleep 30; do
    if gone "$target_machine"; then
      echo "::error::The machine that gets the load does not answer any more"
      kill -INT "$load_pid"
      break
    fi
  done &
  local guard=$! code=0
  wait "$load_pid" || code=$?
  kill "$guard" || true
  stop_watching
  sleep 1  # for the end of result.txt
  [ "$code" = 0 ] || fail "The load client found wrong answers, or could not run"
}

"$ROLE"
