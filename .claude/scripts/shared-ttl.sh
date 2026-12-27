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


# send TTL NAME TYPE VALUE [MORE]: adds a record with the master key, and prints its
# ID and the TTL in the answer. TTL "none" sends none.
send() {
  local json
  json=$(jq -nc --arg ttl "$1" --arg n "$2" --argjson t "$3" --arg v "$4" --argjson more "${5:-{\}}" \
    '{Type: $t, Name: $n, Value: $v} + $more + if $ttl == "none" then {} else {Ttl: ($ttl | tonumber)} end')
  call "$BUNNY_API_KEY" PUT "/dnszone/$ZONE/records" "$json" | jq -r '"\(.Id) \(.Ttl)"'
}

# ttls NAME: type and TTL of all records with this name, in the order of creation.
ttls() {
  call "$BUNNY_API_KEY" GET "/dnszone/$ZONE/records?perPage=1000" |
    jq -r --arg n "$1" '[.Items[] | select(.Name == $n)] | sort_by(.Id) | map("\(.Type):\(.Ttl)") | join(", ")'
}

printf '\n## Other types (master key)\n\n'
echo "Per type: an A record with TTL 300, two records of the type with 600 and 900, then the first of them to 1800."
echo "Each cell has type:TTL of all records with the name."
echo
echo "| Type | TTL in the two answers | After adding | After the update |"
echo "|---|---|---|---|"
types() {
  local type=$1 one=$2 two=$3 more=${4:-{\}} name="t$1" a b added
  if [[ $type != 2 ]]; then send 300 "$name" 0 192.0.2.1 >/dev/null || return 0; fi # no CNAME next to an A
  a=$(send 600 "$name" "$type" "$one" "$more") || { echo "| $type | refused | | |"; return 0; }
  b=$(send 900 "$name" "$type" "$two" "$more") || b="- refused"
  added=$(ttls "$name")
  call "$BUNNY_API_KEY" POST "/dnszone/$ZONE/records/${a% *}" "$(jq -nc --argjson t "$type" --arg v "$one" '{Type: $t, Value: $v, Ttl: 1800}')" >/dev/null || true
  echo "| $type | ${a#* }, ${b#* } | $added | $(ttls "$name") |"
}
types 1 2001:db8::1 2001:db8::2
types 2 one.example.com two.example.com
types 3 one two
types 4 mx1.example.com mx2.example.com '{"Priority":10}'
# Not 5 (Redirect): bunny.net makes a pull zone for it. 7 and 11 need a pull zone or a script.
types 8 one.example.com two.example.com '{"Priority":1,"Weight":1,"Port":443}'
types 9 one.example.com two.example.com '{"Tag":"issue","Flags":0}'
types 10 one.example.com two.example.com
types 12 ns1.example.com ns2.example.com
types 13 '1 one.example.com' '2 two.example.com' '{"Priority":1}'
types 14 '1 one.example.com' '2 two.example.com' '{"Priority":1}'
types 15 "3 1 1 $(printf 'a%.0s' {1..64})" "3 1 1 $(printf 'b%.0s' {1..64})"

printf '\n## Special cases (master key)\n\n'
send 300 off 0 192.0.2.1 '{"Disabled":true}' >/dev/null
echo "- A new A with TTL 600 next to a disabled A with 300: answer and list: $(send 600 off 0 192.0.2.2 | cut -d' ' -f2), $(ttls off)"
send 600 none 0 192.0.2.1 >/dev/null
echo "- A new A without a TTL next to an A with 600: $(send none none 0 192.0.2.2 | cut -d' ' -f2), $(ttls none)"
send 300 @ 0 192.0.2.1 >/dev/null
echo "- The zone itself, A with 300, new AAAA with 600: $(send 600 @ 1 2001:db8::1 | cut -d' ' -f2), $(ttls '')"
first=$(send 300 gone 0 192.0.2.1)
call "$BUNNY_API_KEY" DELETE "/dnszone/$ZONE/records/${first% *}" >/dev/null
echo "- A new A with 600 after the only A, with 300, was deleted: $(send 600 gone 0 192.0.2.2 | cut -d' ' -f2), $(ttls gone)"
send 300 import 0 192.0.2.1 >/dev/null
call "$BUNNY_API_KEY" POST "/dnszone/$ZONE/import" $'import 600 IN A 192.0.2.2\nimport 900 IN AAAA 2001:db8::1' >/dev/null
echo "- An import of an A with 600 and an AAAA with 900 next to an A with 300: $(ttls import)"

# The values must be those that the steps set, whatever happened to the TTLs.
printf '\n## Values at the end\n\n'
call "$BUNNY_API_KEY" GET "/dnszone/$ZONE/records?perPage=1000" |
  jq -r '.Items | group_by(.Name)[] | "- \(.[0].Name): " + ([.[] | .Value] | sort | join(", "))'
