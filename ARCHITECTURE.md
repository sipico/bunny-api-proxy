# Architecture: Bunny API Proxy

This document captures the architectural decisions for the Bunny API Proxy project.

## Project Overview

An API proxy for bunny.net that allows creating scoped/limited API keys. Sits between clients (e.g., ACME clients) and the bunny.net API, validating requests against defined permissions before forwarding.

```
┌─────────────┐     ┌─────────────────┐     ┌─────────────┐
│ ACME Client │────▶│  Bunny Proxy    │────▶│ bunny.net   │
│ or other    │     │  (validates     │     │ API         │
│ consumers   │     │   scoped keys)  │     │             │
└─────────────┘     └─────────────────┘     └─────────────┘
                           │
                    ┌──────┴──────┐
                    │ Admin API   │
                    │ (key mgmt)  │
                    └─────────────┘
```

## Technology Stack

| Component | Choice | Rationale |
|-----------|--------|-----------|
| Language | Go 1.27 | Aligns with bunny.net's Terraform provider, single binary, excellent for proxies |
| Web Framework | Chi | Lightweight, idiomatic Go, 100% net/http compatible |
| Database | SQLite | Zero config, single file, perfect for single-container deployment |
| SQLite Driver | modernc.org/sqlite | Pure Go, no CGO required, enables simpler builds and cross-compilation |
| Schema migrations | Small built-in runner (`internal/storage/schema.go`), version in `PRAGMA user_version` | See below |
| Container Base | Distroless (gcr.io/distroless/static:nonroot) | Minimal attack surface (~2-5 MB), no shell or package manager, immutable, fewer CVEs |

### Schema migrations (issue #301)

| Option | Pros | Cons |
|--------|------|------|
| **Built-in runner** (chosen) | No dependency, ~100 lines; all steps in one transaction; legacy databases without a stored version are detected; backup and downgrade guard built in | We maintain it ourselves |
| golang-migrate / goose | Well known, CLI included | Extra dependency; SQL files to embed; no detection of our pre-versioning databases; per-step transactions by default |

Every release ships all steps, so users can skip releases. Released steps are never edited; new steps are appended and `SchemaVersion` is bumped.

## Project Policies

- **Stay on latest versions** for all tools and dependencies
- **TDD approach** - tests first, then implementation
- **No local development** - all building/testing via GitHub Actions

## Versioning

This project uses **Calendar Versioning (CalVer)** with the format `YYYY.0M.MICRO`:

- `YYYY` - Four-digit year (e.g., 2026)
- `0M` - Zero-padded month (01-12)
- `MICRO` - Incremental release number within the month (1, 2, 3, ...)

**Examples:**
- `2026.01.1` - First release in January 2026
- `2026.01.2` - Second release in January 2026
- `2026.01.3` - Third release in January 2026
- `2026.02.1` - First release in February 2026

**Rationale:**
- Higher version number always means newer release
- Month granularity appropriate for deployment tracking
- No semantic compatibility promises (breaking changes can happen anytime)
- Simple, intuitive, and human-readable

## Project Structure

```
bunny-api-proxy/
├── cmd/
│   ├── bunny-api-proxy/         # The proxy: start, routes, connections
│   ├── mockbunny/               # Mock of bunny.net as a program
│   ├── loadclient/              # Load test, see Testing Strategy
│   ├── apiprobe/                # Compares the real bunny.net API with its documentation
│   └── scopedkeys/              # Tests bunny.net's own scoped keys
├── internal/
│   ├── proxy/                   # DNS API: handlers, what a token may see
│   ├── admin/                   # Admin API handlers
│   ├── auth/                    # Key validation, permissions
│   ├── storage/                 # SQLite operations
│   ├── bunny/                   # bunny.net API client
│   ├── middleware/              # Limits, deadline, queue, access log
│   ├── config/                  # Environment variables
│   ├── logging/                 # JSON log, hides secrets
│   ├── metrics/                 # Prometheus metrics
│   ├── apiprobe/, scopedkeys/   # The logic of the two programs above
│   └── testutil/                # mockbunny (stateful mock server), mockstore
├── docs/                        # Documentation for users
├── examples/                    # Docker Compose, Kubernetes, systemd, certbot
├── .github/workflows/           # CI/CD
├── docker-compose.yml
└── Dockerfile
```

## Development & CI/CD

### Environment

- **Primary workflow**: Claude Code Web + GitHub Actions
- **No local development capability** - CI is the safety net

### GitHub Actions Pipeline

Every pull request to `main`, and every push to `main` and `claude/**`, runs these checks. If only documentation changed, only number 6 runs. Pushes to `main` skip 7 and 8, because the pull request has already run them:
1. `gofmt` check - fails if code isn't formatted
2. `go fix` check - fails if it has something to modernise
3. `golangci-lint` - strict linting
4. `go test -race -cover` - tests with race detection, and a minimum coverage of 85%. On `main`, CI puts the percentage on the branch `badges`, for the badge in the README
5. `govulncheck` - security vulnerability check
6. The deployment examples: syntax, start, and the allow list and rate limits of Traefik and nginx
7. Docker build, and E2E tests with that image against mockbunny
8. E2E tests against the real bunny.net API: only for pull requests (not those of Dependabot), or started by hand

## Testing Strategy

### Testing Pyramid

```
         /\
        /  \      E2E Tests (mockbunny and real bunny.net)
       /────\
      /      \    Integration Tests (mock bunny.net server)
     /────────\
    /          \  Unit Tests (no network, pure logic)
   /────────────\
```

### Approach

- **Unit tests (90%)**: Test business logic with no network calls
- **Integration tests**: Use internal mock bunny.net server
- **E2E tests**: Against mockbunny and, for pull requests, the real bunny.net

### Mock Server

- Lives in `internal/testutil/mockbunny/`
- Stateful (create record → exists → delete → gone)
- Grows as features are added
- May be extracted to separate project if valuable

### Load Test

`cmd/loadclient` puts load on a proxy with mockbunny behind it, and checks every answer. It is started by hand, never against bunny.net:

```bash
go build -o /tmp/load/ ./cmd/bunny-api-proxy ./cmd/mockbunny ./cmd/loadclient
export BUNNY_API_KEY=load-test-key
rm -f /tmp/load/proxy.db*  # the load client needs a new database
PORT=8081 TLS_CERT_FILE=/tmp/load/cert.pem /tmp/load/mockbunny & MOCK=$!
sleep 1  # mockbunny makes the certificate
SSL_CERT_FILE=/tmp/load/cert.pem BUNNY_API_URL=https://127.0.0.1:8081 DATABASE_PATH=/tmp/load/proxy.db /tmp/load/bunny-api-proxy > /dev/null & PROXY=$!
sleep 2
SSL_CERT_FILE=/tmp/load/cert.pem /tmp/load/loadclient -mock https://127.0.0.1:8081 -duration 1m -proxy-pid $PROXY -mock-pid $MOCK
kill $PROXY $MOCK
```

- `-duration 5h -interval 5m` finds slow leaks: memory, goroutines and open files must not keep growing. The workflow "Load test" (`.github/workflows/load-test.yml`) does this on GitHub, started by hand.
- In every round, a client does what an ACME client does with a TXT record, and the same with the other record types, with tokens that have limits to types and names. It also sends what must be refused, among others to every route for admins, and to paths that do not exist. In one of 20 rounds, a client also does everything that an admin can do: with tokens, their permissions, zones and records. Next to that, mockbunny gives errors for two zones (`429` and `503`), and tokens expire.
- Each line of the report shows who used the processor since the line before: 100% is all cores together, so with 4 cores, one full core is 25%. "all" includes "stolen", the time that a virtual machine did not get. On GitHub, the lines are in the log while the run is going.
- `-workers` is the number of clients at the same time. More than about 100 give hardly more requests per second, but longer waiting times. For thousands, also use `-zones 1000`: the clients share the zones, and each has records in one, so with few zones the answers get large.
- With `TLS_CERT_FILE`, mockbunny makes a new certificate at each start, writes it to that file, and serves HTTPS. The proxy then uses HTTP/2, as with the real bunny.net. `SSL_CERT_FILE` is a setting of Go on Linux: only programs started with it trust this certificate. To test HTTP/1.1, leave out both, and use `http://`.
- `-direct` sends the same DNS requests to mockbunny alone. The proxy sends up to a few requests to mockbunny for each one that it gets, so mockbunny must be several times faster, or it is the limit.
- The workflow "Load test, multiple machines" (`.github/workflows/load-test-machines.yml`) runs mockbunny, the proxy and the load clients each on a GitHub runner of their own, so that they do not take processor time from each other.
  - The runners reach each other directly through WireGuard, see `.claude/scripts/connect-runners.sh`. Each client machine uses 200 addresses in that tunnel, so the proxy sees many different clients.
  - It can also put the load on mockbunny alone (`-direct`). That shows how much mockbunny and the tunnel can do, before you judge the proxy.
  - The job "Report" shows what limited the speed: the processor use of each machine, with the part of the tunnel apart, and the delay and speed of the tunnel, measured before the load. "Tunnel and network" is all use of the processor outside the program, so it is a little too high.
  - GitHub chooses where each runner is, with 1 to about 70 ms between them. Of the machines that it gives, the two closest to each other become mockbunny and the proxy. Compare the speed of two runs only if the report shows about the same delays.
  - Not every runner can be reached, so two spare ones are started. If fewer than three can reach each other, the run stops. Then use "Re-run all jobs", not "Re-run failed jobs": the machines need each other.
  - To find the breaking point of the proxy, use the input "steps". The number of clients goes up in steps. After each step there are 45 seconds without load, in which the proxy must answer normally again; if it does not, the run ends. No answer, `429`, `500`, `502`, `503` and `504` then count as too much load: they are a result, as is a proxy that is stopped for lack of memory, and the run does not fail. So does `400` for the request that is too large, if the proxy could not receive it within 15 seconds. Any other wrong answer is a mistake. Then, or if the proxy crashes for another reason, the log shows only that it happened: the log is public, and the proxy may have shown too much. Use `-workers` on your own machine to see the details.
  - The proxy can run on an ARM machine, or get only a part of its machine: the inputs "processor" and "size". The part is a limit of the kernel, as with `docker run --cpus --memory`, without swap, and the proxy then gets the settings `GOGC`, `GOMEMLIMIT` and, below one core, `GOMAXPROCS=1` as in DEPLOYMENT.md ([Memory](docs/DEPLOYMENT.md#memory), [Processor](docs/DEPLOYMENT.md#processor)). GitHub's small runner (`ubuntu-slim`) cannot be used, because WireGuard is not allowed there; "1 core, 5 GB" has the same size.
  - `TLS_CERT_IPS` is a setting of mockbunny, a list of addresses with commas in between. Its certificate is then also valid for those, and not only for this machine.
  - The load clients start together: with `-start-file`, a client waits after its setup until that file exists.
  - `-key` is also for an admin token: the proxy takes its master key only until there is one, so the second load client cannot use it.
- When you start it yourself, run everything on one Linux machine, as above. Elsewhere, the proxy can run out of ports for connections to mockbunny ([issue 586](https://github.com/sipico/bunny-api-proxy/issues/586)), and answers `502`.
- The log of the proxy has about 1 KB per request. Do not keep it for a long run.

## MVP Scope

### Supported Endpoints (DNS only)

18 of the 19 DNS zone endpoints of bunny.net, at the same paths. Scoped tokens can list and read zones, and list, add, update and delete records; the others are for admin tokens. [docs/API.md](docs/API.md#implemented-endpoints) has the list.

### Permission Model (MVP)

- **Allowlist-based**: Deny by default, explicitly allow
- **Explicit zone IDs**: No wildcards or patterns
- **Scoped by**: Zone ID, allowed actions, record types, and optionally record names (exact, or a prefix that ends with `.*`; no regular expressions, because a small mistake in one silently gives too much access)

```json
{
  "token_id": 1,
  "name": "ACME DNS Validation",
  "is_admin": false,
  "permissions": [
    {
      "zone_id": 12345,
      "allowed_actions": ["list_zones", "get_zone", "list_records", "add_record", "delete_record"],
      "record_types": ["TXT"]
    }
  ]
}
```

**Available Actions:**
- `list_zones` - List all zones
- `get_zone` - Get zone details
- `list_records` - List records in a zone
- `add_record` - Add DNS records
- `update_record` - Update DNS records
- `delete_record` - Delete DNS records

## Configuration

### Environment Variables

[docs/DEPLOYMENT.md](docs/DEPLOYMENT.md#environment-variables) has the list. Only `BUNNY_API_KEY` is required. The size of the machine is set with Go's own settings (`GOGC`, `GOMEMLIMIT`, `GOMAXPROCS`); the proxy derives its limits from `GOMEMLIMIT`.

**Admin API** (configured after deployment via bootstrap):
- bunny.net master API key (used to create first admin token)
- Admin tokens for API access
- Scoped keys and permissions

### Example Deployment

```bash
docker run -d \
  -p 127.0.0.1:8080:8080 \
  -v bunny-api-proxy-data:/data \
  bunny-api-proxy
```

## Authentication

### API-Only Authentication

| Access Type | Auth Method | Purpose |
|-------------|-------------|---------|
| Bootstrap | bunny.net master API key | Create first admin token |
| Admin API | AccessKey header | Scripts, automation, key management |
| Proxy API | AccessKey header | Scoped DNS operations |

- Bootstrap: Use bunny.net master API key to create first admin token. The key works for nothing else (except `whoami`), and not at all once an admin token exists
- Admin tokens: Generated via Admin API, stored hashed in DB
- Scoped keys: For limited DNS API access, stored hashed in DB

## Security

### Stored Secrets

| Secret | Storage |
|--------|---------|
| bunny.net master API key | In memory only: the key itself for the calls to bunny.net, and its SHA-256 for the comparison. Never stored in the DB |
| All tokens (admin & scoped) | Hashed in SQLite (SHA-256) |

Tokens are stored as one-way hashes. The master API key is not stored at all: it must be provided via the environment variable.

### Limits Under Load

The proxy limits what it keeps in memory: the size of requests, the requests that it works on at the same time (the others wait), and the number of connections. [docs/SECURITY.md](docs/SECURITY.md#too-many-large-or-slow-requests) has the list.

| Decision | Why | Cost |
|----------|-----|------|
| Requests wait for their turn, instead of an error at once | Clients that try again at once would take most of the processor time | Longer waiting times. After 30 seconds, `503` |
| The limits follow `GOMEMLIMIT` | One setting for the size of the machine | Without it, there is no maximum number of connections, unless `MAX_CONNECTIONS` is set |
| No limits per client | Behind a reverse proxy, all clients have the same address | The reverse proxy must have them |
| Every request looks up its token in the database | A deleted token is refused at once | Some processor time per request |

## Logging

- **Format**: JSON, one object per line on standard output, attribute names in snake_case
- **Default level**: Info
- **Dynamic adjustment**: Via Admin API without restart
- **Who did it**: the attributes of a request (`request_id`, then `token_id` and `token_name` after the authentication) are kept in its context. `logging.FromContext` adds them to every line about the request
- **Not logged**: Tokens and keys, not even in part. Values of records, and bunny.net's error texts, which can repeat a request, only at debug level. `logging.NewHandler` hides the proxy's bunny.net key in every line
- **Client disconnects**: `middleware.ClientGone` tells them from failures, for both APIs
- **Input from outside**: `logging.NewHandler` cuts off long texts, and JSON escapes line breaks. Requests without a valid token never have their headers, query or body logged

### Log Levels

| Level | Content |
|-------|---------|
| Error | Failures of the proxy or of bunny.net |
| Warn | Failed authentication and denied requests (`auth.LogRefusal`), configuration problems |
| Info | One line per request, and who changed what (audit trail) |
| Debug | Headers and bodies of requests with a valid token |

## API Endpoints

### Proxy Endpoints

Mirror bunny.net DNS API structure (MVP endpoints listed above).

### Admin Endpoints

| Endpoint | Purpose |
|----------|---------|
| `GET /admin/api/whoami` | Get current token/key information |
| `GET /admin/api/tokens` | List all tokens (admin and scoped) |
| `POST /admin/api/tokens` | Create token (admin or scoped) - bootstrap uses master key |
| `GET /admin/api/tokens/{id}` | Get token details |
| `DELETE /admin/api/tokens/{id}` | Delete token |
| `POST /admin/api/tokens/{id}/permissions` | Add permission to token |
| `DELETE /admin/api/tokens/{id}/permissions/{pid}` | Remove permission |
| `POST /admin/api/loglevel` | Change log level dynamically |
| `GET /health` or `/admin/health` | Liveness check |
| `GET /ready` or `/admin/ready` | Readiness check (DB connected) |

## Docker

### Multi-stage Build

The main steps of the [Dockerfile](Dockerfile):

```dockerfile
# Stage 1: Build
FROM golang:1.27.5-alpine AS builder
WORKDIR /app
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o bunny-api-proxy ./cmd/bunny-api-proxy
RUN mkdir /data

# Stage 2: Runtime (the Dockerfile pins the image by digest)
FROM gcr.io/distroless/static:nonroot
WORKDIR /app
COPY --from=builder /app/bunny-api-proxy .
COPY --from=builder --chown=65532:65532 --chmod=700 /data /data
EXPOSE 8080
HEALTHCHECK CMD ["/app/bunny-api-proxy", "health"]
USER nonroot:nonroot
ENTRYPOINT ["/app/bunny-api-proxy"]
```

The image has no shell and no package manager. The proxy runs as user `nonroot` (UID 65532), which must be able to write to `/data`.

### TLS

- **MVP**: HTTP only (port 8080)
- **Recommendation**: Run behind reverse proxy (Traefik, nginx, Cloudflare Tunnel)
- **Never expose directly to internet without TLS termination**

## Health Checks

| Endpoint | Purpose | Auth |
|----------|---------|------|
| `GET /health` | Process alive | None |
| `GET /ready` | Ready to serve (DB ok) | None |

Response format:
```json
{"status": "ok"}
```
