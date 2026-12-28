# bunny-api-proxy

[![CI](https://github.com/sipico/bunny-api-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/sipico/bunny-api-proxy/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/sipico/bunny-api-proxy)](https://goreportcard.com/report/github.com/sipico/bunny-api-proxy)
[![codecov](https://codecov.io/gh/sipico/bunny-api-proxy/branch/main/graph/badge.svg)](https://codecov.io/gh/sipico/bunny-api-proxy)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL%20v3-blue.svg)](https://www.gnu.org/licenses/agpl-3.0)

An API proxy for bunny.net that enables scoped and limited API keys. Perfect for ACME DNS-01 validation and other use cases where you want to restrict access to specific DNS zones or operations.

## Features

- **API-Only Architecture** - Pure REST API with no web UI; ideal for automation
- **Scoped Tokens** - Create tokens with granular permissions for specific zones and operations, if you like with an expiry date
- **Admin Tokens** - Full-access tokens for management operations
- **Bootstrap Security** - Master key can only create the first admin token, then is locked out
- **DNS API Support** - 18 of bunny.net's 19 DNS zone endpoints; scoped tokens for records, admin tokens for the rest (see [docs/API.md](docs/API.md#implemented-endpoints))
- **SQLite Storage** - Lightweight, embedded database with persistent storage
- **Structured Logging** - JSON log of every request, with the token that made it; runtime log level control
- **Health Endpoints** - Liveness and readiness probes for container orchestration
- **Comprehensive Tests** - >85% test coverage with security scanning

## Do You Need the Proxy?

bunny.net has its own [scoped API keys](https://bunny.net/docs/account/scoped-api-keys). They can be limited to products, to zones, to reading, to IP addresses and to an expiry date. If that is enough, use them directly.

Use the proxy when a client should get less than bunny.net's keys can express:

- **Record types**: for example only `TXT` records for ACME DNS-01. bunny.net's `DnsZone.Update` allows changes to every record in the zone, also `A` and `MX`.
- **Record names**: for example only `_acme-challenge` records, not the other `TXT` records, such as SPF, DKIM and DMARC for mail.
- **Separate rights to add, update and delete records**: bunny.net has one permission for all three.

### Which bunny.net key to give the proxy

The proxy itself needs a bunny.net key. Your account key works, but a scoped bunny.net key with only the permissions you need is safer:

- **ACME and other record changes:** `DnsZone.Update`. It includes reading; adding `DnsZone.Read` does nothing extra, but is harmless.
- **Reading only:** `DnsZone.Read`.
- **All admin endpoints:** `DnsZone.Update`, `DnsZone.Create`, `DnsZone.Delete` and `DnsZone.Statistics`.

Limit the key to the zones of your tokens. bunny.net does not let such a key list or create zones, so choose **all** DNS zones if admins must do that through the proxy. (Step 2 below lists zones once, to find a zone ID; with a limited key you look the ID up yourself.) A zone that you make later is not covered by a key limited to selected zones.

| bunny.net key | Admin tokens can | Scoped tokens can |
|---|---|---|
| `DnsZone.Update` | Do everything except create zones, delete zones and read statistics | Do everything they were granted |
| `DnsZone.Read` only | Only read, without statistics | Only read |
| plus `DnsZone.Create`, `DnsZone.Delete` or `DnsZone.Statistics` | Also create zones, delete zones or read statistics | No difference |
| Limited to selected zones | Use those zones by ID, and scan their domains. Not list or create zones, or check the availability of a domain | Do everything they were granted in those zones, also list them |

See [docs/SECURITY.md](docs/SECURITY.md#bunnynet-master-api-key-management) for expiry, IP allow-list and how to replace the key.

## Quick Start

You need a bunny.net API key ([which one](#which-bunnynet-key-to-give-the-proxy)) and a DNS zone that already exists in bunny.net. The examples use `example.com`; replace it with your zone. They use `curl` and [`jq`](https://jqlang.org/).

### 1. Start the proxy

```bash
export BUNNY_API_KEY=your-bunny-net-api-key
docker run -d --name bunny-api-proxy \
  -p 127.0.0.1:8080:8080 \
  -e BUNNY_API_KEY \
  -v bunny-proxy-data:/data \
  ghcr.io/sipico/bunny-api-proxy:latest
```

Only this machine can reach the proxy now. For other machines, put a reverse proxy with TLS in front of it ([docs/DEPLOYMENT.md](docs/DEPLOYMENT.md#production-docker-compose-with-reverse-proxy)): without TLS, everyone on the way can read your keys.

Keep `-v bunny-proxy-data:/data`: without it, all tokens are lost when the container is replaced, for example by an update.

The image is published for `linux/amd64` and `linux/arm64` (Raspberry Pi with a 64-bit OS). Without Docker, see [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) for the release binaries. A small machine is enough: see [Which Machine Do You Need?](docs/DEPLOYMENT.md#which-machine-do-you-need)

### 2. First steps

<!-- quickstart:begin -->
Create the first admin token with your bunny.net API key. The proxy accepts the API key only for this, and only once: for everything else you need a token. Store the admin token safely, it is shown only once.

```bash
PROXY=http://localhost:8080
ADMIN_TOKEN=$(curl -sf -X POST "$PROXY/admin/api/tokens" \
  -H "AccessKey: $BUNNY_API_KEY" -H "Content-Type: application/json" \
  -d '{"name": "admin", "is_admin": true}' | jq -r .token)
echo "Admin token: $ADMIN_TOKEN"
```

Find the ID of your zone:

```bash
ZONE_ID=$(curl -sf "$PROXY/dnszone?search=example.com" -H "AccessKey: $ADMIN_TOKEN" \
  | jq -r '.Items[] | select(.Domain == "example.com") | .Id')
echo "Zone ID: $ZONE_ID"
```

If your bunny.net key is limited to selected zones, bunny.net refuses this list and `ZONE_ID` stays empty. Take the ID of the zone from the bunny.net dashboard and set it yourself, for example `ZONE_ID=123456`.

Create a scoped token for an ACME client: it may only add and delete TXT records for ACME challenges in this zone, that is `_acme-challenge` and every name that starts with `_acme-challenge.` (for subdomains).

```bash
ACME_TOKEN=$(curl -sf -X POST "$PROXY/admin/api/tokens" \
  -H "AccessKey: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d "{\"name\": \"acme\", \"is_admin\": false, \"zones\": [$ZONE_ID],
       \"actions\": [\"add_record\", \"delete_record\"], \"record_types\": [\"TXT\"],
       \"record_names\": [\"_acme-challenge\", \"_acme-challenge.*\"]}" | jq -r .token)
echo "ACME token: $ACME_TOKEN"
```

Try it: add a TXT record with the scoped token and delete it again (`Type` 3 is TXT in bunny.net's API):

```bash
RECORD_ID=$(curl -sf -X PUT "$PROXY/dnszone/$ZONE_ID/records" \
  -H "AccessKey: $ACME_TOKEN" -H "Content-Type: application/json" \
  -d '{"Type": 3, "Name": "_acme-challenge", "Value": "test", "Ttl": 120}' | jq -r .Id)
curl -sf -X DELETE "$PROXY/dnszone/$ZONE_ID/records/$RECORD_ID" -H "AccessKey: $ACME_TOKEN"
echo "Added and deleted TXT record $RECORD_ID"
```

And what it may not do: an A record (`Type` 0) is refused with `403`.

```bash
curl -s -o /dev/null -w "%{http_code}\n" -X PUT "$PROXY/dnszone/$ZONE_ID/records" \
  -H "AccessKey: $ACME_TOKEN" -H "Content-Type: application/json" \
  -d '{"Type": 0, "Name": "www", "Value": "192.0.2.1", "Ttl": 300}'
```

A TXT record with another name is refused with `403` too, so the token cannot touch the records for your mail:

```bash
curl -s -o /dev/null -w "%{http_code}\n" -X PUT "$PROXY/dnszone/$ZONE_ID/records" \
  -H "AccessKey: $ACME_TOKEN" -H "Content-Type: application/json" \
  -d '{"Type": 3, "Name": "proxy-test", "Value": "test", "Ttl": 300}'
```

If this shows `201`, the record was really added: your proxy is an older release, which ignores `record_names`. Delete the record `proxy-test` in the bunny.net dashboard, update the proxy and create the token again.
<!-- quickstart:end -->

These steps are run as written by the tests (`cmd/bunny-api-proxy/getting_started_test.go`).

### 3. Get certificates (ACME DNS-01)

[`examples/certbot/bunny-proxy-hook.sh`](examples/certbot/bunny-proxy-hook.sh) is a certbot hook that uses the scoped token from step 2. It finds the zone for the domain itself, also for subdomains and wildcards, and removes exactly the record it added.

```bash
export BUNNY_PROXY_URL=http://localhost:8080
export BUNNY_PROXY_TOKEN=your-acme-token
certbot certonly --manual --preferred-challenges dns \
  --manual-auth-hook    "/path/to/bunny-proxy-hook.sh auth" \
  --manual-cleanup-hook "/path/to/bunny-proxy-hook.sh cleanup" \
  -d example.com -d '*.example.com'
```

Run the proxy behind HTTPS when the ACME client is on another machine (see [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md)).

### 4. Use it with your tools

bunny.net's own CLI and Terraform provider work with the proxy: set `BUNNYNET_API_URL` to its address and `BUNNYNET_API_KEY` to a token. [docs/TOOLS.md](docs/TOOLS.md) has examples, the permissions that they need, and a list of other tools. Terraform and changing records with the CLI need a release newer than 2026.12.1, or the `latest` image. The bunny.net support of many other tools, such as lego, Traefik, acme.sh and Caddy, cannot use the proxy, because the address of bunny.net is fixed in it.

### Configuration

All configuration is via environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `BUNNY_API_KEY` | (required) | bunny.net API key, [scoped to DNS](#which-bunnynet-key-to-give-the-proxy) or the account key. Used to call bunny.net and, once, to create the first admin token. Never stored. |
| `LISTEN_ADDR` | `:8080` | Address of the API |
| `DATABASE_PATH` | `/data/proxy.db` | SQLite database path |
| `LOG_LEVEL` | `info` | Log level (debug, info, warn, error) |
| `METRICS_LISTEN_ADDR` | `localhost:9090` | Address of the Prometheus metrics endpoint (`/metrics`). In a container, set `:9090` to scrape it from outside. |
| `MAX_CONNECTIONS` | As many as fit in `GOMEMLIMIT` | Maximum number of connections, `0` for none, see [Memory](docs/DEPLOYMENT.md#memory) |
| `BUNNY_API_URL` | `https://api.bunny.net` | bunny.net API endpoint (for testing) |

## API Overview

Every request needs a token in the `AccessKey` header, except the health endpoints:

```bash
curl -H "AccessKey: YOUR_TOKEN" http://localhost:8080/admin/api/whoami
```

This answers which token you use and what it may do. [docs/API.md](docs/API.md) describes every endpoint, with examples and [errors](docs/API.md#error-handling).

| What | Endpoint | Token |
|------|----------|-------|
| [Show the current token](docs/API.md#get-adminapiwhoami) | `GET /admin/api/whoami` | any |
| [List](docs/API.md#get-adminapitokens), [create](docs/API.md#post-adminapitokens), [show](docs/API.md#get-adminapitokensid) and [delete](docs/API.md#delete-adminapitokensid) tokens | `/admin/api/tokens` | admin |
| [Add](docs/API.md#post-adminapitokensidpermissions) or [remove](docs/API.md#delete-adminapitokensidpermissionspid) the permission of a token for a zone | `/admin/api/tokens/{id}/permissions` | admin |
| [Change the log level](docs/API.md#post-adminapiloglevel) without a restart | `POST /admin/api/loglevel` | admin |
| [List zones](docs/API.md#get-dnszone) and [read a zone](docs/API.md#get-dnszonezoneid) | `GET /dnszone` | scoped or admin |
| [List](docs/API.md#get-dnszonezoneidrecords), [add](docs/API.md#put-dnszonezoneidrecords), [update](docs/API.md#post-dnszonezoneidrecordsrecordid) and [delete](docs/API.md#delete-dnszonezoneidrecordsrecordid) records | `/dnszone/{zoneID}/records` | scoped or admin |
| [Everything else for zones](docs/API.md#implemented-endpoints): create, change and delete them, DNSSEC, import and export, statistics, scans, certificates | `/dnszone` | admin |
| [Health checks](docs/API.md#health-endpoints) | `GET /health`, `GET /ready` | none |

A scoped token has a list of [zones, actions and record types](docs/API.md#authorization). If you like, it can also have:

- **a limit to [record names](docs/API.md#record-names)**, as in step 2 above
- **an expiry date**: add for example `"expires_at": "2027-06-30T00:00:00Z"` when you [create the token](docs/API.md#post-adminapitokens). After that time it gets `401`. Admin tokens cannot expire.

## Building from Source

```bash
git clone https://github.com/sipico/bunny-api-proxy.git
cd bunny-api-proxy
go build -o bunny-api-proxy ./cmd/bunny-api-proxy
export BUNNY_API_KEY=your-bunny-net-api-key
LISTEN_ADDR=127.0.0.1:8080 DATABASE_PATH=./proxy.db ./bunny-api-proxy
```

### Development

```bash
# Run tests with coverage
go test -race -cover ./...

# Run linter
golangci-lint run

# Security scan
govulncheck ./...
```

See [ARCHITECTURE.md](ARCHITECTURE.md) for technical details.

### Load test

You can see for yourself how much the proxy can do, and that its answers stay right under load. The load test needs no bunny.net key and never contacts bunny.net: it uses mockbunny, our mock of it. On GitHub it is [free in a public repository](https://docs.github.com/en/actions/concepts/billing-and-usage):

1. Fork this repository, and enable the workflows in the tab **Actions** of your fork.
2. Choose a workflow there, and then **Run workflow**:
   - **Load test** runs everything on one machine, for example for 5 hours, to find slow leaks.
   - **Load test, multiple machines** gives the proxy a machine of its own, or a part of one such as half a core with 256 MB. With `steps`, for example `32,128,512` clients on each client machine, it raises the number of clients step by step, to find how many the proxy can serve. Use a `duration` of `1m` and an `interval` of `10s` for that.
3. The result is on the page of the run.

[ARCHITECTURE.md](ARCHITECTURE.md#load-test) explains the settings, how to read the report, and how to run the test on your own Linux machine.

## License

AGPL v3 - see [LICENSE](LICENSE) for details.

Commercial licenses available for organizations that want to use this software without AGPL v3 copyleft requirements.

## Contributing

Bug reports and feature requests welcome as GitHub Issues. See [CONTRIBUTING.md](CONTRIBUTING.md) for details.
