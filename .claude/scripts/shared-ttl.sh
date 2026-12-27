#!/usr/bin/env bash
# Which records get another TTL when one record is added, updated or deleted?
# Calls the bunny.net API directly, without the proxy.
#
# Run it in the root of a clone of sipico/bunny-api-proxy:
#   read -rs BUNNY_API_KEY && export BUNNY_API_KEY   # the master key of the test account
#   bash .claude/scripts/shared-ttl.sh | tee result.md
#
# It does the same steps with three stored keys: the master key, and from
# .github/scoped-test-keys.json (which the master key opens) a scoped key with all
# DNS permissions and one with only DnsZone.Update. Needs bash 4.4+, curl, jq and Go.
#
# It makes one zone, ttl-<time>-bapkeys.xyz, and deletes it at the end. No other zone
# is touched, no key is made (so no e-mails), and no key is printed.
set -euo pipefail

: "${BUNNY_API_KEY:?Set BUNNY_API_KEY to the master key of the test account}"
API=${API:-https://api.bunny.net}
KEYS_FILE=${KEYS_FILE:-.github/scoped-test-keys.json}

# call KEY METHOD PATH [JSON]: prints the answer. bunny.net answers 409 while another
# change of the zone is busy, and 429 for too many requests: then it tries again.
call() {
  local key=$1 method=$2 path=$3 json=${4:-} answer status try
  for try in 1 2 3 4 5; do
    answer=$(curl -sS --max-time 30 -w '\n%{http_code}' -X "$method" "$API$path" \
      -H @<(printf 'AccessKey: %s\n' "$key") -H 'Content-Type: application/json' ${json:+--data "$json"})
    status=${answer##*$'\n'}
    [[ $status == 409 || $status == 429 ]] || break
    sleep $((try * 2))
  done
  if [[ $status != 2* ]]; then
    echo "$method $path: status $status: ${answer%$'\n'*}" >&2
    return 1
  fi
  printf '%s' "${answer%$'\n'*}"
}

scoped() { go run ./cmd/scopedkeys get -file "$KEYS_FILE" -name "$1"; }
KEY_ALL=$(scoped all-RUCDS)
KEY_UPDATE=$(scoped all-U)
if [[ -n ${GITHUB_ACTIONS:-} ]]; then
  printf '::add-mask::%s\n' "$KEY_ALL" "$KEY_UPDATE" >&2
fi

DOMAIN="ttl-$(date -u +%Y%m%d%H%M%S)-bapkeys.xyz"
ZONE=$(call "$BUNNY_API_KEY" POST /dnszone "{\"Domain\":\"$DOMAIN\"}" | jq -e .Id)
trap 'call "$BUNNY_API_KEY" DELETE "/dnszone/$ZONE" && echo "Deleted zone $DOMAIN" >&2' EXIT

declare -A ID LAST
SHOWN=(A1 A2 AAAA TXT MX other)

# row TEXT: reads the zone with the master key and prints one line of the table: the
# TTLs, in bold if this step changed them.
row() {
  local zone list col ttl line="| $1 |"
  zone=$(call "$BUNNY_API_KEY" GET "/dnszone/$ZONE" | jq -c '[.Records[] | {Id, Ttl, Value}] | sort_by(.Id)')
  list=$(call "$BUNNY_API_KEY" GET "/dnszone/$ZONE/records?perPage=1000" | jq -c '[.Items[] | {Id, Ttl, Value}] | sort_by(.Id)')
  [[ $zone == "$list" ]] || echo "NOTE: the zone and the record list differ: $zone $list" >&2
  for col in "${SHOWN[@]}"; do
    ttl=-
    if [[ -n ${ID[$col]:-} ]]; then
      ttl=$(jq -r --argjson id "${ID[$col]}" '.[] | select(.Id == $id) | .Ttl' <<<"$zone")
    fi
    if [[ $ttl == "${LAST[$col]:--}" ]]; then line+=" $ttl |"; else line+=" **$ttl** |"; fi
    LAST[$col]=$ttl
  done
  echo "$line"
}

# add KEY COLUMN NAME TYPE VALUE TTL
add() {
  local json
  json=$(jq -nc --arg n "$3" --argjson t "$4" --arg v "$5" --argjson ttl "$6" '{Type: $t, Name: $n, Value: $v, Ttl: $ttl, Priority: 10}')
  ID[$2]=$(call "$1" PUT "/dnszone/$ZONE/records" "$json" | jq -e .Id)
  row "add $2 with TTL $6"
}

# update KEY COLUMN JSON TEXT
update() {
  call "$1" POST "/dnszone/$ZONE/records/${ID[$2]}" "$3" >/dev/null
  row "$4"
}

# steps KEY NAME. Types: A = 0, AAAA = 1, TXT = 3, MX = 4. "other" has another name.
steps() {
  local key=$1 name=$2
  ID=() LAST=()
  echo "| Step | A1 | A2 | AAAA | TXT | MX | other (TXT, other name) |"
  echo "|---|---|---|---|---|---|---|"
  add "$key" A1 "$name" 0 192.0.2.1 300
  add "$key" A2 "$name" 0 192.0.2.2 600
  add "$key" AAAA "$name" 1 2001:db8::1 900
  add "$key" TXT "$name" 3 one 1200
  add "$key" MX "$name" 4 mx.example.com 1800
  add "$key" other "other-$name" 3 other 2400
  update "$key" TXT "{\"Type\":3,\"Name\":\"$name\",\"Value\":\"two\"}" "update TXT: new value, no TTL sent"
  update "$key" TXT "{\"Type\":3,\"Name\":\"$name\",\"Value\":\"three\",\"Ttl\":${LAST[TXT]}}" "update TXT: new value, its own TTL sent"
  update "$key" TXT "{\"Type\":3,\"Name\":\"$name\",\"Value\":\"three\",\"Ttl\":3600}" "update TXT: TTL 3600"
  update "$key" A1 "{\"Type\":0,\"Name\":\"$name\",\"Value\":\"192.0.2.1\",\"Ttl\":7200}" "update A1: TTL 7200"
  update "$key" MX "{\"Type\":4,\"Name\":\"$name\",\"Value\":\"mx.example.com\",\"Ttl\":5400}" "update MX: TTL 5400"
  call "$key" DELETE "/dnszone/$ZONE/records/${ID[TXT]}" >/dev/null
  unset 'ID[TXT]'
  row "delete TXT"
  add "$key" TXT "$name" 3 four 300
}

echo "# Which records get another TTL?"
echo
echo "$API, zone $DOMAIN, $(date -u '+%Y-%m-%d %H:%M') UTC."
echo "All records except the last one have the same name. **Bold**: changed by this step."
printf '\n## Changes made with the master key\n\n'
steps "$BUNNY_API_KEY" master
printf '\n## Changes made with the scoped key all-RUCDS (all DNS permissions)\n\n'
steps "$KEY_ALL" scoped-all
printf '\n## Changes made with the scoped key all-U (only DnsZone.Update)\n\n'
steps "$KEY_UPDATE" scoped-update

# The values must be those that the steps set, whatever happened to the TTLs.
printf '\n## Values at the end\n\n'
call "$BUNNY_API_KEY" GET "/dnszone/$ZONE/records?perPage=1000" |
  jq -r '.Items | group_by(.Name)[] | "- \(.[0].Name): " + ([.[] | .Value] | sort | join(", "))'
