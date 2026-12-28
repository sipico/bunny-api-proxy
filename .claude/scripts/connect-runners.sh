#!/bin/bash
# Connects the machines of the workflow "Load test, multiple machines" with
# WireGuard, directly: no account, and no other machine in between.
#
#   connect-runners.sh prepare <machine>            finds the public address, writes info.json
#   connect-runners.sh connect <machine> <number>   waits for that number of machines, and connects
#   connect-runners.sh gone <machine>               succeeds if this machine does not answer any more
#
# Between the first two, the workflow uploads info.json as the artifact
# machine-<attempt>-<machine>. It has no secrets: the private key stays here.
#
# connect gives each machine a role, and writes to $GITHUB_ENV: ROLE (mock,
# proxy, client or spare), MOCK_IP, PROXY_IP, and CLIENTS, the machine numbers.
# The address of machine 3 in the tunnel is 10.99.3.1, and all of 10.99.3.0/24
# belongs to it.
set -euo pipefail

here=$(dirname "$(realpath "$0")")
command=$1
machine=$2
mkdir -p "$RUNNER_TEMP/net"
cd "$RUNNER_TEMP/net"

prepare() {
  (umask 077; wg genkey > wg.key)
  wg pubkey < wg.key > wg.pub
  nohup python3 "$here/connect-runners.py" "$machine" > paths.log 2>&1 &
  wait_for info.json 30
  cat paths.log
}

# wait_for waits until the file exists, for this many seconds.
wait_for() {
  for _ in $(seq "$2"); do
    [ -e "$1" ] && return
    sleep 1
  done
  cat paths.log
  echo "::error::No $1 after $2 seconds"
  return 1
}

# get_peers downloads info.json of all machines.
get_peers() {
  local number=$1 names="machine-$GITHUB_RUN_ATTEMPT-" ids=() id
  for _ in $(seq 200); do
    gh api "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/artifacts?per_page=100" > artifacts.json || true
    mapfile -t ids < <(jq -r --arg names "$names" '.artifacts[] | select(.name | startswith($names)) | .id' artifacts.json)
    if [ "${#ids[@]}" = "$number" ]; then
      for id in "${ids[@]}"; do
        gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" > "$id.zip"
        unzip -p "$id.zip" info.json > "$id.info"
      done
      jq -s 'sort_by(.machine)' ./*.info > peers.tmp
      mv peers.tmp peers.json
      return
    fi
    sleep 3
  done
  echo "::error::Only ${#ids[@]} of $number machines started within 10 minutes. Are too many other jobs running? Then start the workflow again later, with all jobs."
  return 1
}

connect() {
  local number=$1 usable
  get_peers "$number"
  mapfile -t usable < <(jq '.[] | select(.reachable) | .machine' peers.json)
  echo "Machines that can be reached: ${usable[*]}"
  if [ "${#usable[@]}" -lt 3 ]; then
    echo "::error::Only ${#usable[@]} of $number machines can be reached, at least 3 are needed. Start the workflow again: GitHub then gives other machines."
    return 1
  fi
  local wanted=$((number - 4)) clients role=spare  # without mockbunny, the proxy and the two spares
  clients=("${usable[@]:2:wanted}")
  if [ "${#clients[@]}" -lt "$wanted" ]; then
    echo "::warning::${#clients[@]} instead of $wanted client machines, the others cannot be reached"
  fi
  if [ "$machine" = "${usable[0]}" ]; then role=mock; fi
  if [ "$machine" = "${usable[1]}" ]; then role=proxy; fi
  if [[ " ${clients[*]} " == *" $machine "* ]]; then role=client; fi
  echo "This machine: $role"
  {
    echo "ROLE=$role"
    echo "MOCK_IP=10.99.${usable[0]}.1"
    echo "PROXY_IP=10.99.${usable[1]}.1"
    echo "CLIENTS=${clients[*]}"
  } >> "$GITHUB_ENV"
  if [ "$role" = spare ]; then return; fi

  wait_for paths.json 60
  sudo install -m 600 wg.key /etc/wireguard/wg.key  # AppArmor lets wg read keys only there
  rm wg.key
  sudo ip link add wg0 type wireguard
  sudo wg set wg0 listen-port 51820 private-key /etc/wireguard/wg.key
  sudo ip address add "10.99.$machine.1/16" dev wg0
  sudo ip link set wg0 mtu 1420 up
  local other key address
  while read -r other key address; do
    sudo wg set wg0 peer "$key" endpoint "$address" allowed-ips "10.99.$other.0/24" persistent-keepalive 20 < /dev/null
  done < <(jq -r --argjson me "$machine" --slurpfile paths paths.json '.[] | select(.reachable and .machine != $me)
    | [.machine, .key, ($paths[0][.machine | tostring] // .address | "\(.[0]):\(.[1])")] | @tsv' peers.json)

  # The others may need a little longer
  for other in "${usable[@]:0:2}" "${clients[@]}"; do
    if [ "$other" = "$machine" ]; then continue; fi
    if ! ping -c 1 -w 60 "10.99.$other.1" > /dev/null; then
      echo "::error::No connection from machine $machine to machine $other"
      return 1
    fi
    echo "Delay to machine $other: $(ping -c 10 -i 0.2 -q "10.99.$other.1" | tail -1)" | tee -a delays.txt
  done
}

# gone looks at the last handshake: WireGuard repeats it every two minutes.
gone() {
  local key last
  key=$(jq -r --argjson machine "$machine" '.[] | select(.machine == $machine) | .key' peers.json)
  last=$(sudo wg show wg0 latest-handshakes | awk -v key="$key" '$1 == key { print $2 }')
  [ $(($(date +%s) - ${last:-0})) -gt 300 ]
}

"$command" "${@:3}"
