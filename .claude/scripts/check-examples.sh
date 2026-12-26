#!/bin/bash
# Checks the example deployment files, and those inside docs/DEPLOYMENT.md.
#
#   check-examples.sh files  syntax: docker compose, systemd-analyze, kubeconform
#   check-examples.sh start  starts them until healthy, with the local image
#                            ghcr.io/sipico/bunny-api-proxy:latest (never pulled)
#
# It works on a copy in a temporary directory and never contacts bunny.net.
set -uo pipefail

# Kubernetes version to check against, and a fixed commit of its schemas
K8S_VERSION=1.34.0
SCHEMAS=https://raw.githubusercontent.com/yannh/kubernetes-json-schema/d1c4696e4196b30341bd6831f1eaead0585ce936
IMAGE=ghcr.io/sipico/bunny-api-proxy:latest

repo=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
prefix=check-examples-$$  # of everything this run makes in Docker
quickstart=0
composed=0
failed=0

# Removes what this run made, also after an error or Ctrl-C, and nothing else
cleanup() {
  [ "$quickstart" = 0 ] || stop_quickstart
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
cp "$work/.env.example" "$work/.env"
mkdir -p "$work/data" "$work/examples/data" "$work/examples/traefik/certs"

# Every complete example in DEPLOYMENT.md becomes docs/<kind>-<line>
mkdir "$work/docs"
{ cat "$work/.env"; echo "PROXY_HOSTNAME=proxy.example.com"; echo "ACME_EMAIL=admin@example.com"; } > "$work/docs/.env"
awk -v dir="$work/docs" '
  /^```(yaml|ini)$/ { text = ""; line = NR; inside = 1; next }
  /^```$/ && inside {
    kind = ""
    if (text ~ /\nservices:/ && text !~ /# \.\.\. other config/) kind = "compose"
    if (text ~ /\n\[Unit\]/) kind = "systemd"
    if (text ~ /\napiVersion:/) kind = "kubernetes"
    if (kind != "") printf "%s", substr(text, 2) > (dir "/" kind "-" line)
    inside = 0
  }
  { if (inside) text = (text == "" ? "\n" : text) $0 "\n" }
' "$repo/docs/DEPLOYMENT.md"

compose_files=("$work"/docker-compose.yml "$work"/examples/docker-compose.*.yml "$work"/docs/compose-*)
units=("$work"/examples/systemd/*.service "$work"/docs/systemd-*)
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

check_manifest() {
  local out rc=0
  if grep -nE '^[^#]*(/bin/(ba)?sh|\b(curl|wget)\b)' "$1"; then
    echo "the image has no shell, curl or wget"
    return 1
  fi
  if grep -nE "^[^#]*storageClassName: *(\"\"|'')" "$1"; then
    echo "an empty storage class turns automatic provisioning off"
    return 1
  fi
  out=$(kubeconform -strict -summary -kubernetes-version "$K8S_VERSION" \
    -schema-location "$SCHEMAS/{{.NormalizedKubernetesVersion}}-standalone{{.StrictSuffix}}/{{.ResourceKind}}{{.KindSuffix}}.json" \
    - < "$1" 2>&1) || rc=1
  echo "$out"
  [[ $out =~ Valid:\ [1-9] ]] || { echo "no valid resource in this file"; rc=1; }
  return "$rc"
}

# start_compose <file>: only the proxy, Traefik needs a real domain
start_compose() {
  local dc=(docker compose -p "$prefix" -f "$1" -f "$work/no-bunny.yml") rc=0
  "${dc[@]}" up -d --pull never --wait --wait-timeout 90 bunny-api-proxy || rc=1
  [ "$rc" = 0 ] || "${dc[@]}" logs bunny-api-proxy
  [ "$rc" = 0 ] || "${dc[@]}" ps -a
  "${dc[@]}" down -v || rc=1
  return "$rc"
}

# The container of the README's Quick Start, with a new named volume
start_quickstart() {
  local rc=1 status="" uid
  docker run -d --name "$prefix" -p 8080:8080 \
    -e BUNNY_API_KEY=not-a-key -e BUNNY_API_URL=http://127.0.0.1:9 \
    -v "$prefix:/data" --pull never "$IMAGE" || { stop_quickstart; return 1; }
  for _ in $(seq 60); do
    status=$(docker inspect --format '{{.State.Health.Status}}' "$prefix")
    [ "$status" = starting ] || break
    sleep 1
  done
  uid=$(ps -o uid= -p "$(docker inspect --format '{{.State.Pid}}' "$prefix")" | tr -d ' ')
  echo "status $status, runs as UID $uid (want healthy, 65532)"
  if [ "$status" = healthy ] && [ "$uid" = 65532 ] && curl -fsS http://localhost:8080/ready; then rc=0; fi
  [ "$rc" = 0 ] || docker logs "$prefix"
  stop_quickstart
  return "$rc"
}

stop_quickstart() {
  docker rm -f "$prefix"
  docker volume rm "$prefix"
}

case "${1:-}" in
  files)
    # Without this, a change to the docs could make the search find nothing
    check "DEPLOYMENT.md has 2 Compose files, 1 unit and 1 manifest" \
      test "$(cd "$work/docs" && echo * | sed 's/-[0-9]*//g')" = "compose compose kubernetes systemd"
    for f in "${compose_files[@]}"; do check "${f#"$work"/}" docker compose -f "$f" config -q; done
    for f in "${units[@]}"; do check "${f#"$work"/}" check_unit "$f"; done
    for f in "${manifests[@]}"; do check "${f#"$work"/}" check_manifest "$f"; done
    ;;
  start)
    printf 'services:\n  bunny-api-proxy:\n    environment:\n      BUNNY_API_URL: http://127.0.0.1:9\n' > "$work/no-bunny.yml"
    quickstart=1 composed=1  # for cleanup
    check "README Quick Start with a new volume" start_quickstart
    for f in "${compose_files[@]}"; do check "${f#"$work"/}" start_compose "$f"; done
    ;;
  *)
    echo "usage: $0 files|start" >&2
    exit 2
    ;;
esac
exit "$failed"
