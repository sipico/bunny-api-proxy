#!/bin/bash
# Checks the example deployment files, and those inside docs/DEPLOYMENT.md.
#
#   check-examples.sh files  syntax: docker compose, systemd-analyze, kubeconform;
#                            and no port that other machines can reach
#   check-examples.sh start  starts them until healthy, with the local image
#                            ghcr.io/sipico/bunny-api-proxy:latest (never pulled)
#   check-examples.sh front  starts that image behind the Traefik and the nginx
#                            example, and tries the allow list and rate limits
#
# It works on a copy in a temporary directory and never contacts bunny.net.
set -uo pipefail

# Kubernetes version to check against, and a fixed commit of its schemas
K8S_VERSION=1.34.0
SCHEMAS=https://raw.githubusercontent.com/yannh/kubernetes-json-schema/d1c4696e4196b30341bd6831f1eaead0585ce936
# The same for the Traefik and cert-manager types
CRD_SCHEMAS=https://raw.githubusercontent.com/datreeio/CRDs-catalog/949aa8790a8382b195262b7b0655f7c91989fb62
NGINX_IMAGE=nginx:1.30.9
IMAGE=ghcr.io/sipico/bunny-api-proxy:latest

repo=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
prefix=check-examples-$$  # of everything this run makes in Docker
quickstart=0
composed=0
proxied=0
failed=0

# Removes what this run made, also after an error or Ctrl-C, and nothing else
cleanup() {
  [ "$quickstart" = 0 ] || stop_quickstart
  [ "$proxied" = 0 ] || docker rm -f "$prefix-nginx"
  [ "$composed" = 0 ] || docker compose -p "$prefix" down -v
  # The container made its database as another user
  rm -rf "$work" || sudo -n rm -rf "$work"
} > /dev/null 2>&1
trap cleanup EXIT
trap 'exit 130' INT TERM

# check <name> <command...>: runs the command, shows its output if it fails
check() {
  local name=$1 out
  shift
  if out=$("$@" 2>&1); then
    echo "ok    $name"
  else
    echo "FAIL  $name"
    sed 's/^/        /' <<< "$out"
    failed=1
  fi
}

# The files as a user has them after "cp .env.example .env" and the mkdir
cp -r "$repo/docker-compose.yml" "$repo/examples" "$repo/.env.example" "$work/"
{ cat "$work/.env.example"
  echo "PROXY_HOSTNAME=proxy.example.com"
  echo "ACME_EMAIL=admin@example.com"
  echo "ADMIN_ALLOWED_IPS=192.0.2.10/32"
} > "$work/.env"
mkdir -p "$work/data" "$work/examples/data" "$work/examples/traefik/certs"

# Every complete example in DEPLOYMENT.md becomes docs/<kind>-<line>
mkdir "$work/docs"
cp "$work/.env" "$work/docs/.env"
awk -v dir="$work/docs" '
  /^```(yaml|ini|nginx)$/ { text = ""; line = NR; inside = 1; next }
  /^```$/ && inside {
    kind = ""
    if (text ~ /\nservices:/) kind = "compose"
    if (kind == "compose" && text ~ /\n  prometheus:/) kind = "override"
    if (text ~ /\nlimit_req_zone/) kind = "nginx"
    if (text ~ /\n\[Unit\]/) kind = "systemd"
    if (text ~ /\napiVersion:/) kind = "kubernetes"
    if (kind != "") printf "%s", substr(text, 2) > (dir "/" kind "-" line)
    inside = 0
  }
  { if (inside) text = (text == "" ? "\n" : text) $0 "\n" }
' "$repo/docs/DEPLOYMENT.md"

compose_files=("$work"/docker-compose.yml "$work"/examples/docker-compose.*.yml "$work"/docs/compose-*)
units=("$work"/examples/systemd/*.service "$work"/docs/systemd-*)
overrides=("$work"/docs/override-*)
manifests=("$work"/examples/kubernetes/* "$work"/docs/kubernetes-*)

check_unit() {
  local copy=$work/unit/bunny-api-proxy.service
  mkdir -p "$work/unit"
  # systemd reads a comment after a value as part of the value
  if grep -nE '^[A-Za-z]+=.*[[:space:]]#' "$1"; then
    echo "comment on the same line as a value"
    return 1
  fi
  if grep -n '^WatchdogSec=' "$1"; then
    echo "the proxy does not notify systemd, which would kill it again and again"
    return 1
  fi
  # The proxy is not installed here; the rest of the file is checked as it is
  sed 's#^ExecStart=/usr/local/bin/bunny-api-proxy$#ExecStart=/bin/true#' "$1" > "$copy"
  systemd-analyze verify --man=no --recursive-errors=no "$copy"
}

# The systemd unit in DEPLOYMENT.md is the one in examples/, without comments
check_same_unit() {
  diff <(grep -vE '^(#|$)' "$work/examples/systemd/bunny-api-proxy.service") \
    <(grep -vE '^(#|$)' "$work"/docs/systemd-*)
}

# Every schema is downloaded once. CI keeps this directory between runs.
schema_cache=${SCHEMA_CACHE:-$work/schemas}
mkdir -p "$schema_cache"

check_manifest() {
  local out rc=0 pause
  if grep -nE '^[^#]*(/bin/(ba)?sh|\b(curl|wget)\b)' "$1"; then
    echo "the image has no shell, curl or wget"
    return 1
  fi
  if grep -nE "^[^#]*storageClassName: *(\"\"|'')" "$1"; then
    echo "an empty storage class turns automatic provisioning off"
    return 1
  fi
  # One place per file: kubeconform keeps no answer "not found", so it would ask
  # the first place again in every run. No file has types from both places.
  local schemas="$SCHEMAS/{{.NormalizedKubernetesVersion}}-standalone{{.StrictSuffix}}/{{.ResourceKind}}{{.KindSuffix}}.json"
  if grep -qE '^apiVersion: *(traefik\.io|cert-manager\.io)/' "$1"; then
    schemas="$CRD_SCHEMAS/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"
  fi
  # Only a failed download is tried again; a wrong manifest fails at once
  for pause in 5 10 20 ""; do
    rc=0
    out=$(kubeconform -strict -summary -kubernetes-version "$K8S_VERSION" -cache "$schema_cache" \
      -schema-location "$schemas" - < "$1" 2>&1) || rc=1
    [[ $out =~ (failed|error\ while)\ downloading\ schema|failed\ parsing\ schema && ! $out =~ Invalid:\ [1-9] ]] || break
    if [ -z "$pause" ]; then
      echo "$out"
      echo "NOT CHECKED: the schemas could not be downloaded, also not after 4 attempts"
      return 1
    fi
    sleep "$pause"
  done
  echo "$out"
  [[ $out =~ Valid:\ [1-9] ]] || { echo "no valid resource in this file"; rc=1; }
  return "$rc"
}

# The API has no encryption of its own, and the metrics have no authentication
check_ports() {
  ! (cd "$repo" && grep -nE '(^|[^0-9.:])((0\.0\.0\.0|\[::\]):)?[0-9]+:(8080|9090)\b' \
    README.md ARCHITECTURE.md docker-compose.yml docs/*.md examples/*.md examples/*.yml |
    grep -v 'kubectl port-forward')  # listens on 127.0.0.1
}

# systemd reads a comment after a value in an environment file as part of the
# value, and so does docker run --env-file
check_env_comments() {
  ! (cd "$repo" && grep -nE '\b(BUNNY_API_KEY|LOG_LEVEL|LISTEN_ADDR|DATABASE_PATH|METRICS_LISTEN_ADDR|PROXY_HOSTNAME|ACME_EMAIL|ADMIN_ALLOWED_IPS)=[^[:space:]]*[[:space:]]+#' \
    -r README.md .env.example docs/*.md examples | grep -vE ':[[:space:]]*export ')  # a shell command
}

# The examples have fixed container names, and in "start" also a fixed port:
# only one run at a time, and nothing else may use them, or this script tests
# something else. reserve <port...>
reserve() {
  exec 9>> "/tmp/check-examples-$(id -u).lock" || exit 1
  flock -w 600 9 || { echo "another check-examples.sh is still running" >&2; exit 1; }
  local names port
  names=$(docker ps -a --format '{{.Names}}' | grep -xE 'bunny-api-proxy|traefik|check-examples-[0-9]+(-nginx)?')
  if [ -n "$names" ]; then
    echo "remove these containers first:" $names >&2
    exit 1
  fi
  for port in "$@"; do
    for _ in $(seq 15); do
      in_use "$port" || continue 2
      sleep 1
    done
    echo "port $port is in use by another program; stop it first:" >&2
    { sudo -n ss -Hltnp "sport = :$port" || ss -Hltnp "sport = :$port"; } 2> /dev/null >&2
    docker ps --filter "publish=$port" --format 'container {{.Names}} ({{.Image}})' >&2
    exit 1
  done
}

# in_use <port>: does anything listen on it on 127.0.0.1, ::1 or all addresses?
# A listener on another address of this machine is not in the way.
in_use() {
  local addr='(0+|[0-9A-F]*0100007F|0+01000000)'
  # A machine without IPv6 has no tcp6
  awk '$4 == "0A" { print $2 }' <(cat /proc/net/tcp /proc/net/tcp6 2> /dev/null) |
    grep -qE "^$addr:$(printf '%04X' "$1")$"
}

# Traefik is the only one that other machines can reach. The tests below use
# other ports, so this checks those in the example itself.
check_traefik_ports() {
  local ports
  ports=$(compose -f "$work/examples/docker-compose.traefik.yml" config --format json |
    jq -r '.services | to_entries[] | .key as $name | .value.ports[]? | "\($name) \(.host_ip // "*") \(.published):\(.target)"')
  echo "$ports"
  [ "$ports" = $'traefik * 80:80\ntraefik * 443:443' ]
}

compose() { docker compose --env-file "$work/.env" -p "$prefix" "$@"; }

# start_compose <file>: only the proxy, see start_traefik for the rest
start_compose() {
  local dc=(compose -f "$1" -f "$work/no-bunny.yml") rc=0
  "${dc[@]}" up -d --pull never --wait --wait-timeout 90 bunny-api-proxy || rc=1
  [ "$rc" = 0 ] || "${dc[@]}" logs bunny-api-proxy
  [ "$rc" = 0 ] || "${dc[@]}" ps -a
  "${dc[@]}" down -v || rc=1
  return "$rc"
}

# The container of the README's Quick Start, with a new named volume
start_quickstart() {
  local rc=1 status="" uid port
  port=$(grep -m1 -oE '^  -p [^ ]+' "$repo/README.md" | cut -c6-)
  docker run -d --name "$prefix" -p "$port" \
    -e BUNNY_API_KEY=not-a-key -e BUNNY_API_URL=http://127.0.0.1:9 \
    -v "$prefix:/data" --pull never "$IMAGE" || { stop_quickstart; return 1; }
  for _ in $(seq 60); do
    status=$(docker inspect --format '{{.State.Health.Status}}' "$prefix")
    [ "$status" = starting ] || break
    sleep 1
  done
  uid=$(ps -o uid= -p "$(docker inspect --format '{{.State.Pid}}' "$prefix")" | tr -d ' ')
  port=$(docker port "$prefix")
  echo "status $status, runs as UID $uid, port $port (want healthy, 65532, 127.0.0.1 only)"
  if [ "$status" = healthy ] && [ "$uid" = 65532 ] && [ "$port" = "8080/tcp -> 127.0.0.1:8080" ] && curl -fsS http://localhost:8080/ready; then rc=0; fi
  [ "$rc" = 0 ] || docker logs "$prefix"
  stop_quickstart
  return "$rc"
}

stop_quickstart() {
  docker rm -f "$prefix"
  docker volume rm "$prefix"
}

# Where the reverse proxy listens: a free port that Docker chose. The Host
# header and the name in TLS stay those of the example, with port 443.
front=

# status <host> <path> [curl options]: HTTP status through the reverse proxy
status() {
  local host=$1 path=$2
  shift 2
  curl --noproxy '*' --max-time 30 -ksS -o /dev/null -w '%{http_code}\n' --connect-to "$host:443:$front" "$@" "https://$host$path"
}

# want <status> <what> <host> <path> [curl options]
want() {
  local expected=$1 what=$2 got
  shift 2
  got=$(status "$@")
  echo "$what: $got (want $expected)"
  [[ $got =~ ^($expected)$ ]]
}

# try_front <host> allowed|refused: the proxy itself answers 401 without a
# token, so 401 means that the request came through
try_front() {
  local host=$1 rc=0 admin=401 codes path
  [ "$2" = allowed ] || admin=403
  for _ in $(seq 60); do
    [ "$(status "$host" /health 2>/dev/null)" = 200 ] && break
    sleep 1
  done
  want 200 "health" "$host" /health || rc=1
  want 401 "DNS API" "$host" /dnszone || rc=1
  want "$admin" "admin API, address $2" "$host" /admin/api/whoami || rc=1
  want "$admin" "admin API, address $2, false header" "$host" /admin/api/whoami \
    -H "X-Forwarded-For: 192.0.2.10" -H "X-Real-IP: 192.0.2.10" || rc=1
  if [ "$2" = refused ]; then
    # Other ways to write the path must not reach it either, also with a valid
    # key. A 200, 400 or 401 comes from the proxy, so the request came through.
    for path in //admin/health /./admin/health /x/../admin/health /%61dmin/health \
      /admin%2fhealth /x/%2e%2e/admin/health '/admin;/health' \
      /dnszone/../admin/api/tokens/1; do
      want "403|404" "$path" "$host" "$path" --path-as-is -H "AccessKey: not-a-key" || rc=1
    done
    # These are the admin API or a health check, depending on who reads them
    for path in /admin/api/tokens/..%2f..%2f..%2fhealth /admin/api/tokens/../../../health; do
      codes=$(curl --noproxy '*' --max-time 30 -ksS -w ' %{http_code}' --connect-to "$host:443:$front" \
        --path-as-is -H "AccessKey: not-a-key" "https://$host$path" | tr -d '\n')
      echo "$path: $codes (want 403, 404 or the health answer)"
      [[ $codes =~ \ 40[34]$ || $codes =~ ^\{\"status\":\"ok\"\}\ 200$ ]] || rc=1
    done
  fi
  # Nor may they go around the rate limit
  for path in /dnszone/../health /dnszone/..%2fhealth /dnszone//../ready //health /health/. \
    /admin/api/tokens/..%2f..%2f..%2fhealth; do
    codes=$(status "$host" "$path?[1-600]" --path-as-is -H "AccessKey: wrong" -Z --parallel-max 50 |
      sort | uniq -c | xargs)
    echo "$path, 600 at once: $codes (want no 401, or also 429)"
    [[ $codes != *" 401"* || $codes == *" 429"* ]] || rc=1
  done
  codes=$(curl --noproxy '*' --max-time 30 -ksS -D - -o /dev/null --connect-to "$host:443:$front" "https://$host/dnszone")
  echo "$codes"
  grep -qi '^x-content-type-options: nosniff' <<< "$codes" || { echo "no security headers"; rc=1; }
  sleep 3  # the limits start again
  # One after the other, as an ACME client does: never refused
  codes=$(for _ in $(seq 40); do status "$host" /dnszone; done | sort | uniq -c | xargs)
  echo "40 requests in a row: $codes (want 40 401)"
  [ "$codes" = "40 401" ] || rc=1
  # At once: more than the burst is refused, for health checks never
  codes=$(status "$host" "/dnszone?[1-400]" -Z --parallel-max 50 | sort | uniq -c | xargs)
  echo "400 requests at once: $codes (want 401 and 429)"
  [[ $codes =~ ^[0-9]+\ 401\ [0-9]+\ 429$ ]] || rc=1
  codes=$(status "$host" "/health?[1-200]" -Z --parallel-max 50 | sort | uniq -c | xargs)
  echo "200 health checks at once: $codes (want 200 200)"
  [ "$codes" = "200 200" ] || rc=1
  return "$rc"
}

# start_traefik allowed|refused
start_traefik() {
  local dc=(compose -f "$work/examples/docker-compose.traefik.yml" -f "$work/traefik-test.yml") rc=0
  # Never ask Let's Encrypt: Traefik then uses a certificate of its own
  cat > "$work/traefik-test.yml" <<EOF
services:
  bunny-api-proxy:
    environment:
      BUNNY_API_URL: http://127.0.0.1:9
  traefik:
    extra_hosts: ["acme-v02.api.letsencrypt.org:127.0.0.1"]
    ports: !override ["127.0.0.1::443"]
    volumes: ["${DOCKER_SOCKET:-/var/run/docker.sock}:/var/run/docker.sock:ro"]
EOF
  # Connections from this machine come from the gateway of the Docker network
  if [ "$1" = allowed ]; then local -x ADMIN_ALLOWED_IPS=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16; fi
  "${dc[@]}" up -d --wait --wait-timeout 90 && front=$("${dc[@]}" port traefik 443) &&
    try_front proxy.example.com "$1" || rc=1
  [ "$rc" = 0 ] || "${dc[@]}" logs traefik
  "${dc[@]}" down -v || rc=1
  return "$rc"
}

# start_nginx allowed|refused: the configuration in DEPLOYMENT.md, with
# nginx in the network of the proxy's container, as if both ran on one machine
start_nginx() {
  local host=api-proxy.example.com rc=0 conf="$work/nginx.conf" cert="$work/letsencrypt"
  mkdir -p "$cert/live/$host"
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=$host" \
    -keyout "$cert/live/$host/privkey.pem" -out "$cert/live/$host/fullchain.pem" || return 1
  docker run -d --name "$prefix" -p 127.0.0.1::443 \
    -e BUNNY_API_KEY=not-a-key -e BUNNY_API_URL=http://127.0.0.1:9 \
    -v "$prefix:/data" --pull never "$IMAGE" || { stop_quickstart; return 1; }
  front=$(docker port "$prefix" 443)
  cat "$work"/docs/nginx-* > "$conf"
  # Connections from this machine come from the gateway of the Docker network
  if [ "$1" = allowed ]; then
    sed -i "s/allow 192.0.2.10;/allow $(docker inspect --format '{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}' "$prefix");/" "$conf"
  fi
  # Not every machine has IPv6
  [ -e /proc/net/if_inet6 ] || sed -i '/listen \[::\]/d' "$conf"
  docker run -d --name "$prefix-nginx" --network "container:$prefix" \
    -v "$conf:/etc/nginx/conf.d/default.conf:ro" -v "$cert:/etc/letsencrypt:ro" "$NGINX_IMAGE" &&
    try_front "$host" "$1" || rc=1
  docker logs "$prefix-nginx" 2>&1 | grep -E '\[(emerg|warn)\]' && rc=1
  docker rm -f "$prefix-nginx"
  stop_quickstart
  return "$rc"
}

case "${1:-}" in
  files)
    # Without this, a change to the docs could make the search find nothing
    check "DEPLOYMENT.md has the examples this script looks for" \
      test "$(cd "$work/docs" && echo * | sed 's/-[0-9]*//g')" = "compose kubernetes nginx override systemd"
    check "no port open to other machines" check_ports
    check "no comment after a value in an environment file" check_env_comments
    for f in "${compose_files[@]}"; do check "${f#"$work"/}" compose -f "$f" config -q; done
    check "only Traefik's ports are open to other machines" check_traefik_ports
    for f in "${overrides[@]}"; do check "${f#"$work"/}" compose -f "${compose_files[0]}" -f "$f" config -q; done
    for f in "${units[@]}"; do check "${f#"$work"/}" check_unit "$f"; done
    check "the systemd unit in DEPLOYMENT.md is the one in examples/" check_same_unit
    for f in "${manifests[@]}"; do check "${f#"$work"/}" check_manifest "$f"; done
    ;;
  start)
    printf 'services:\n  bunny-api-proxy:\n    environment:\n      BUNNY_API_URL: http://127.0.0.1:9\n' > "$work/no-bunny.yml"
    reserve 8080
    quickstart=1 composed=1  # for cleanup
    check "README Quick Start with a new volume" start_quickstart
    for f in "${compose_files[@]}"; do check "${f#"$work"/}" start_compose "$f"; done
    ;;
  front)
    reserve
    quickstart=1 composed=1 proxied=1  # for cleanup
    for who in allowed refused; do
      check "Traefik example, address $who" start_traefik "$who"
      check "nginx example, address $who" start_nginx "$who"
    done
    ;;
  *)
    echo "usage: $0 files|start|front" >&2
    exit 2
    ;;
esac
exit "$failed"
