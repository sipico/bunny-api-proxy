#!/bin/bash
# Connects the machines of the workflow "Load test, multiple machines" with
# WireGuard, directly: no account, and no other machine in between.
#
#   connect-runners.sh prepare <machine> <clients> <direct>  finds the public address, writes info.json
#   connect-runners.sh connect <machine> <number>   waits for that number of machines, and connects
#   connect-runners.sh gone <machine>               succeeds if this machine does not answer any more
#
# Between the first two, the workflow uploads info.json as the artifact
# machine-<attempt>-<machine>. It has no secrets: the private key stays here.
# With <direct> true there is no proxy, and PROXY is empty.
#
# connect gives each machine a role, see connect-runners.py, and writes to
# $GITHUB_ENV: ROLE (mock, proxy, client or spare), MOCK and PROXY, the numbers of
# these machines, MOCK_IP and PROXY_IP, and CLIENTS, the numbers of the client
# machines. The address of machine 3 in the tunnel is 10.99.3.1, and all of
# 10.99.3.0/24 belongs to it.
set -euo pipefail

here=$(dirname "$(realpath "$0")")
command=$1
machine=$2
mkdir -p "$RUNNER_TEMP/net"
cd "$RUNNER_TEMP/net"

prepare() {
  (umask 077; wg genkey > wg.key)
  wg pubkey < wg.key > wg.pub
  nohup python3 "$here/connect-runners.py" "$machine" "$1" "$2" > paths.log 2>&1 &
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

# get_peers downloads info.json of all machines. It does not ask often: all
# workflows of the repository share a limit of requests per hour.
get_peers() {
  local number=$1 names="machine-$GITHUB_RUN_ATTEMPT-" ids=() found
  for _ in $(seq 60); do
    if gh api "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/artifacts?per_page=100" > artifacts.json; then
      found=$(jq -r --arg names "$names" '.artifacts[] | select(.name | startswith($names)) | .id' artifacts.json)
      mapfile -t ids < <(echo -n "$found")
      if [ "${#ids[@]}" = "$number" ] && download "${ids[@]}"; then
        jq -s 'sort_by(.machine)' ./*.info > peers.tmp
        mv peers.tmp peers.json
        return
      fi
    fi
    sleep 10
  done
  echo "::error::Only ${#ids[@]} of $number machines are there after 10 minutes. Did one fail, or are too many other jobs running? Then use \"Re-run all jobs\" later."
  return 1
}

# download gets info.json out of these artifacts.
download() {
  local id
  for id in "$@"; do
    [ -s "$id.info" ] && continue
    gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" > "$id.zip" && unzip -p "$id.zip" info.json > "$id.tmp" || return 1
    mv "$id.tmp" "$id.info"
  done
}

connect() {
  local number=$1 usable mock proxy clients role=spare
  get_peers "$number"
  usable=$(jq '[.[] | select(.reachable)] | length' peers.json)
  echo "Machines that can be reached: $usable of $number"
  if [ "$usable" -ge 3 ]; then
    wait_for roles.json 90
    tail -1 paths.log
  fi
  if [ "$usable" -lt 3 ] || { [ "$(jq -c . roles.json)" = "{}" ] && jq -e --argjson me "$machine" 'map(select(.reachable))[0].machine == $me' peers.json > /dev/null; }; then
    echo "::error::Not enough machines can reach each other: at least one for mockbunny, one for the proxy, and one for a client. Use \"Re-run all jobs\": GitHub then gives other machines."
    return 1
  fi
  mock=$(jq -r '.mock // empty' roles.json)
  proxy=$(jq -r '.proxy // empty' roles.json)
  mapfile -t clients < <(jq -r '.clients // [] | .[]' roles.json)
  if [ "$machine" = "$mock" ]; then role=mock; fi
  if [ "$machine" = "$proxy" ]; then role=proxy; fi
  if [[ " ${clients[*]} " == *" $machine "* ]]; then role=client; fi
  echo "This machine: $role"
  {
    echo "ROLE=$role"
    echo "MOCK=$mock"
    echo "PROXY=$proxy"
    echo "MOCK_IP=10.99.$mock.1"
    echo "PROXY_IP=10.99.$proxy.1"
    echo "CLIENTS=${clients[*]}"
  } >> "$GITHUB_ENV"
  if [ "$role" = spare ]; then return; fi
  if [ "$role" = mock ] && [ "${#clients[@]}" -lt $((number - 4)) ]; then  # without mockbunny, the proxy and the two spares
    echo "::warning::Only ${#clients[@]} client machines, the others cannot be reached"
  fi

  sudo install -m 600 wg.key /etc/wireguard/wg.key  # AppArmor lets wg read keys only there
  rm wg.key
  sudo ip link add wg0 type wireguard
  sudo wg set wg0 listen-port 51820 private-key /etc/wireguard/wg.key
  sudo ip address add "10.99.$machine.1/16" dev wg0
  sudo ip link set wg0 mtu 1420 up
  local other key address others=("$mock")
  if [ -n "$proxy" ]; then others+=("$proxy"); fi
  if [ "$role" != client ]; then others+=("${clients[@]}"); fi  # clients do not need each other
  for other in "${others[@]}"; do
    if [ "$other" = "$machine" ]; then continue; fi
    read -r key address < <(jq -r --argjson other "$other" '.[] | select(.machine == $other) | "\(.key) \(.address[0]):\(.address[1])"' peers.json)
    sudo wg set wg0 peer "$key" endpoint "$address" allowed-ips "10.99.$other.0/24" persistent-keepalive 20
  done
  for other in "${others[@]}"; do
    if [ "$other" = "$machine" ]; then continue; fi
    if ! ping -c 1 -w 60 "10.99.$other.1" > /dev/null; then  # the other may need a little longer
      echo "::error::No connection from machine $machine to machine $other"
      return 1
    fi
    ping -c 10 -i 0.2 -q "10.99.$other.1" | awk -F/ -v other="$other" '/^rtt/ { print other, $5 }' >> delays
  done
  sed 's/^\([0-9]*\) \(.*\)/Delay to machine \1: \2 ms/' delays
}

# gone looks at the last handshake: WireGuard repeats it every two minutes.
gone() {
  local key last
  key=$(jq -r --argjson machine "$machine" '.[] | select(.machine == $machine) | .key' peers.json)
  last=$(sudo wg show wg0 latest-handshakes | awk -v key="$key" '$1 == key { print $2 }')
  [ $(($(date +%s) - ${last:-0})) -gt 300 ]
}

"$command" "${@:3}"
