# Deployment Guide: Bunny API Proxy

This guide covers deploying Bunny API Proxy in production environments. The proxy serves as an intermediary between clients (like ACME clients) and bunny.net, providing scoped API keys with granular permissions for DNS operations.

## Architectural Overview

Bunny API Proxy is designed to operate **behind a reverse proxy** with TLS termination:

```
┌─────────────┐      ┌─────────────────────┐      ┌──────────────┐
│   Client    │──TLS─│  Reverse Proxy      │──────│   Bunny API  │
│             │      │  (nginx/Traefik)    │      │     Proxy    │
└─────────────┘      └─────────────────────┘      └──────────────┘
                     • TLS/HTTPS
                     • Rate limiting
                     • DDoS protection
```

**Key assumption**: Infrastructure concerns (TLS, rate limiting, DDoS) are handled by the reverse proxy layer, not by this application. The proxy handles application logic: authentication, authorization, and API proxying. It also has [limits that protect its own memory](SECURITY.md#too-many-large-or-slow-requests), but they do not replace a reverse proxy.

---

## Table of Contents

1. [Prerequisites](#prerequisites)
2. [Quick Start (Docker)](#quick-start-docker)
3. [Docker Compose](#docker-compose)
4. [Initial Setup](#initial-setup)
5. [Configuration Reference](#configuration-reference)
6. [Security Recommendations](#security-recommendations)
7. [Allow List and Rate Limiting](#allow-list-and-rate-limiting)
8. [Production Deployment Patterns](#production-deployment-patterns)
9. [Backup and Recovery](#backup-and-recovery)
10. [Upgrading](#upgrading)
11. [Monitoring and Health Checks](#monitoring-and-health-checks)
12. [Troubleshooting](#troubleshooting)

## Prerequisites

### Docker (Recommended)

- Docker 20.10+ or Docker Compose 2.0+
- No additional dependencies (everything is included in the distroless-based image)
- The image is for `linux/amd64` and `linux/arm64`, such as a Raspberry Pi with a 64-bit OS. 32-bit ARM does not work
- The tag `latest` follows the `main` branch. For a fixed version, use the tag of a [release](https://github.com/sipico/bunny-api-proxy/releases), without a "v": `ghcr.io/sipico/bunny-api-proxy:2026.12.1`

For the memory and processor, see [Which Machine Do You Need?](#which-machine-do-you-need)

### Go (Source Build)

- Go 1.27 or later
- No CGO required (uses pure Go SQLite driver: modernc.org/sqlite)
- For testing: golangci-lint, govulncheck

### bunny.net Account

- Active bunny.net account with DNS zones configured
- bunny.net API key for the proxy (see below)
- At least one DNS zone to test with

### Required Credentials

Before deployment, you'll need:

1. **bunny.net API Key** (called the master key in this guide)
   - Used for every request to bunny.net, and once to create the first admin token
   - Recommended: a scoped bunny.net key with only the `DnsZone` permissions and zones you need. See [which key to use](SECURITY.md#bunnynet-master-api-key-management). The account key works too, but gives access to your whole bunny.net account

## Quick Start (Docker)

The simplest way to deploy Bunny API Proxy is using Docker.

### Run the Container

```bash
docker run -d \
  --name bunny-api-proxy \
  -e BUNNY_API_KEY="your-bunny-net-api-key" \
  -e LOG_LEVEL="info" \
  -p 127.0.0.1:8080:8080 \
  -v bunny-proxy-data:/data \
  ghcr.io/sipico/bunny-api-proxy:latest
```

**Key options explained:**

| Flag | Purpose |
|------|---------|
| `-d` | Run in background (detached mode) |
| `--name bunny-api-proxy` | Assign a container name for easier management |
| `-e BUNNY_API_KEY` | **Required**: Your bunny.net API key |
| `-e LOG_LEVEL` | Optional: info (default), debug, warn, or error |
| `-p 127.0.0.1:8080:8080` | Make the API reachable on port 8080 of this machine only |
| `-v bunny-proxy-data:/data` | Keep the database in a Docker volume. Without it, all tokens are lost when the container is replaced |

Only this machine can reach the proxy now. For other machines, put a reverse proxy with TLS in front of it ([example](#production-docker-compose-with-reverse-proxy)): without TLS, everyone on the way can read your keys.

### Verify where a download came from

Images and binaries have a signed attestation: proof that a workflow on this repository's `main` branch built them, and from which commit. **Release 2026.11.1 and older, and images built before attestations were added, have none:** for those the commands below fail with `HTTP 404`.

You need the [GitHub CLI](https://cli.github.com/) (`gh`, logged in).

**Image.** Check the exact image you pulled, by its digest. A tag such as `latest` can move to another image in the meantime.

```bash
docker pull ghcr.io/sipico/bunny-api-proxy:latest
IMAGE=$(docker inspect --format '{{index .RepoDigests 0}}' ghcr.io/sipico/bunny-api-proxy:latest)
gh attestation verify "oci://$IMAGE" --repo sipico/bunny-api-proxy --source-ref refs/heads/main
echo "$IMAGE"   # run this one: ghcr.io/sipico/bunny-api-proxy@sha256:...
```

**Downloaded release binary.** `VERSION` and `ARCH` as in [the download](#pattern-2-systemd-service-bare-metal):

```bash
gh attestation verify "bunny-api-proxy-$VERSION-linux-$ARCH" --repo sipico/bunny-api-proxy --source-ref refs/heads/main
```

If the command fails for a newer version, do not use that image or binary.

### Verify Deployment

```bash
# Check container is running
docker ps | grep bunny-api-proxy

# Check health
curl http://localhost:8080/health
# Expected: {"status":"ok"}

# Check readiness (includes database connectivity)
curl http://localhost:8080/ready
# Expected: {"status":"ok"} (after database initialization)

# View logs
docker logs bunny-api-proxy
```

## Docker Compose

For easier multi-container deployments and configuration management, use Docker Compose.

### Basic Example

This needs no other files. If you clone the repository, its [`docker-compose.yml`](../docker-compose.yml) also limits what the container can do (read-only file system, no Linux capabilities, less memory and CPU, smaller logs). It keeps the database in `./data`: run `cp .env.example .env`, set `BUNNY_API_KEY` in `.env`, and run `mkdir -p data` before you start it.

Create a file named `docker-compose.yml`:

```yaml
services:
  bunny-api-proxy:
    image: ghcr.io/sipico/bunny-api-proxy:latest
    container_name: bunny-api-proxy
    restart: unless-stopped
    stop_grace_period: 50s

    environment:
      BUNNY_API_KEY: ${BUNNY_API_KEY}  # Required
      LOG_LEVEL: ${LOG_LEVEL:-info}
      LISTEN_ADDR: ":8080"
      DATABASE_PATH: /data/proxy.db

    ports:
      - "127.0.0.1:8080:8080"  # only this machine; use a reverse proxy with TLS for others

    volumes:
      - bunny-proxy-data:/data

    healthcheck:
      test: ["CMD", "/app/bunny-api-proxy", "health"]
      interval: 30s
      timeout: 3s
      retries: 3
      start_period: 5s

volumes:
  bunny-proxy-data:
    driver: local
```

When stopped, the proxy first finishes the requests in progress, for at most 45 seconds. A second signal (Ctrl-C again) stops it at once. By default, Docker kills it after 10 seconds and Kubernetes after 30. So the examples in this guide give it 50 seconds: `stop_grace_period: 50s` in Docker Compose, `terminationGracePeriodSeconds: 50` in Kubernetes and `TimeoutStopSec=50s` in systemd. With `docker run`, add `--stop-timeout 50`.

### Environment File

Create a `.env` file in the same directory:

```bash
# Required
BUNNY_API_KEY=your-bunny-net-api-key
LOG_LEVEL=info
```

### Deployment Commands

```bash
# Start the service
docker compose up -d

# View logs
docker compose logs -f bunny-api-proxy

# Stop the service
docker compose down

# Restart the service
docker compose restart bunny-api-proxy
```

For a new version, see [Docker Compose Upgrade](#docker-compose-upgrade).

### Production Docker Compose with Reverse Proxy

For production deployments, use a reverse proxy with TLS termination. [`examples/docker-compose.traefik.yml`](../examples/docker-compose.traefik.yml) is a complete example with Traefik: a certificate from Let's Encrypt, `/admin` only for your own addresses, and rate limits. Get the files and prepare them:

```bash
git clone https://github.com/sipico/bunny-api-proxy.git
cd bunny-api-proxy
cp .env.example .env
mkdir -p examples/data examples/traefik/certs
```

Set `BUNNY_API_KEY` in `.env` and add:

```bash
PROXY_HOSTNAME=api-proxy.example.com
ACME_EMAIL=admin@example.com
ADMIN_ALLOWED_IPS=192.0.2.10/32
```

`ADMIN_ALLOWED_IPS` is the address or network from which you manage tokens; separate more than one with commas.

`PROXY_HOSTNAME` must point to this server (an A record in DNS), and your firewall must let ports 80 and 443 through. Let's Encrypt checks your domain on port 80. If port 80 is not reachable from the internet, use the DNS challenge; the comments in the file show how. Then start it:

```bash
docker compose --env-file .env -f examples/docker-compose.traefik.yml up -d

# Check it
docker compose --env-file .env -f examples/docker-compose.traefik.yml ps
docker compose --env-file .env -f examples/docker-compose.traefik.yml logs traefik
curl https://api-proxy.example.com/health
```

Check also that `/admin` gives `403` from another network. Traefik renews the certificate itself and keeps it in `examples/traefik/certs/acme.json`. Let's Encrypt sends no emails before a certificate expires, so watch that yourself.

With this example, use your own host name with `https://` instead of `http://localhost:8080` in the commands of this guide. Never use `http://` with it: your key would go over the network unencrypted. After `docker compose`, always add `--env-file .env -f examples/docker-compose.traefik.yml`.

For nginx, see [Pattern 3](#pattern-3-nginx-reverse-proxy).

## Initial Setup

After successful deployment, follow these steps to configure the proxy:

### Step 1: Bootstrap - Create First Admin Token

Use your bunny.net API key (the same one from the `BUNNY_API_KEY` environment variable) to create the first admin token:

```bash
# Bootstrap with your bunny.net master API key
curl -X POST http://localhost:8080/admin/api/tokens \
  -H "AccessKey: your-bunny-net-api-key" \
  -H "Content-Type: application/json" \
  -d '{"name": "initial-admin", "is_admin": true}'

# Response:
# {
#   "id": 1,
#   "name": "initial-admin",
#   "token": "generated-admin-token",
#   "is_admin": true
# }
```

**Important**:
- Save the returned token securely - it cannot be retrieved later
- If the connection breaks before you see the token, and a second try gets `401`, see [If Admin Token is Lost](#if-admin-token-is-lost)
- The proxy accepts the master key only for this step. Until then, any other request with it gets `403` with the code `no_admin_token_exists`, except `GET /admin/api/whoami`, with which you can check the key. After it, the master key gets `401` like any unknown key
- Use the new admin token for all subsequent management operations

### Step 2: Create Your First Scoped Token

```bash
curl -X POST http://localhost:8080/admin/api/tokens \
  -H "AccessKey: generated-admin-token" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "acme-dns-validation",
    "is_admin": false,
    "zones": [123456],
    "actions": ["list_zones", "list_records", "add_record", "delete_record"],
    "record_types": ["TXT"],
    "record_names": ["_acme-challenge", "_acme-challenge.*"]
  }'

# Response:
# {
#   "id": 2,
#   "name": "acme-dns-validation",
#   "token": "scoped-token-value",
#   "is_admin": false
# }
```

**Important**: Save the returned token securely - it cannot be retrieved later.

### Step 3: Test the Scoped Token

```bash
# List zones (should work if token has permission)
curl -H "AccessKey: scoped-token-value" \
  http://localhost:8080/dnszone

# Create a TXT record for ACME validation
curl -X POST \
  -H "AccessKey: scoped-token-value" \
  -H "Content-Type: application/json" \
  -d '{"Type":3,"Name":"_acme-challenge","Value":"validation-token","Ttl":300}' \
  http://localhost:8080/dnszone/123456/records

# Delete the test record when done
curl -X DELETE \
  -H "AccessKey: scoped-token-value" \
  http://localhost:8080/dnszone/123456/records/record-id
```

## Configuration Reference

All configuration is done via environment variables. They must be set before the container starts.

### Environment Variables

| Variable | Type | Required | Default | Description |
|----------|------|----------|---------|-------------|
| `BUNNY_API_KEY` | String | **Yes** | - | bunny.net API key, scoped to DNS (recommended) or the account key. Used for proxying requests to bunny.net and for bootstrap authentication. Read at startup: restart the proxy after [replacing it](SECURITY.md#bunnynet-master-api-key-management). |
| `LOG_LEVEL` | String | No | `info` | Logging verbosity: `debug`, `info`, `warn`, `error`. Can be changed dynamically via Admin API without restart. |
| `LISTEN_ADDR` | Address | No | `:8080` | HTTP server listen address (public API). Must match container port mapping if using Docker. |
| `DATABASE_PATH` | File path | No | `/data/proxy.db` | SQLite database file location. Should be on a mounted volume for persistence. |
| `METRICS_LISTEN_ADDR` | Address | No | `localhost:9090` | Internal-only metrics listener address. Metrics endpoint (`/metrics`) is isolated here for security (issue #294). Should NOT be exposed to the public internet. |
| `MAX_CONNECTIONS` | Number | No | As many as fit in `GOMEMLIMIT` | Maximum number of connections, `0` for none: see [Memory](#memory). |
| `BUNNY_API_URL` | URL | No | `https://api.bunny.net` | Override bunny.net API endpoint. Mainly for testing against mock servers. |
| `GOGC`, `GOMEMLIMIT` | Settings of Go | No | `100`, no limit | More speed for more memory, and a limit to it: see [Memory](#memory). |
| `GOMAXPROCS` | Setting of Go | No | The cores that the proxy may use, but not below 2 because of a limit | Set it to `1` if the limit is below one core: see [Processor](#processor). |

### Configuration Examples

**Development (verbose logging):**
```bash
BUNNY_API_KEY=your-bunny-net-api-key
LOG_LEVEL=debug
LISTEN_ADDR=:8080
DATABASE_PATH=/data/proxy.db
```

**Production (warnings and errors only; changes of records and tokens are then not logged):**
```bash
BUNNY_API_KEY=your-bunny-net-api-key
LOG_LEVEL=warn
LISTEN_ADDR=:8080
DATABASE_PATH=/data/proxy.db
```

**Testing (custom bunny.net endpoint):**
```bash
BUNNY_API_KEY=test-api-key
BUNNY_API_URL=http://mock-bunny:9999
LOG_LEVEL=debug
```

### Which Machine Do You Need?

**For normal use, we advise the limits of our examples: half a core and 256 MB.** That is much more than a few ACME clients need, because each sends only a few requests for a certificate. The smallest size also worked in our test, but had little memory left. Choose a larger size if more than a thousand clients send requests at the same time, or if you have zones with thousands of records.

| Processor and memory limit | Settings | Most connections | Clients at the same time without errors | Right answers per second | Most memory used |
|---|---|---|---|---|---|
| 1/4 core, 128 MB | `GOMEMLIMIT=100MiB` `GOGC=400` `GOMAXPROCS=1` | 1,024 | 256 (at 1,024: 3% failed) | about 750 | 121 MB |
| **1/2 core, 256 MB** (our examples) | `GOMEMLIMIT=200MiB` `GOGC=400` `GOMAXPROCS=1` | 2,048 | 1,024 (at 2,048: 1% failed) | about 1,300 | 220 MB |
| 1 core, 512 MB | `GOMEMLIMIT=400MiB` `GOGC=400` | 4,096 | 2,048 (at 4,096: 1% failed) | about 1,900 | 427 MB |
| 4 cores, 16 GB, no limits | None | No maximum | 8,192, the most we tried | about 3,500 | 712 MB |

How to read this table:

- We measured it on 28 December 2026, with the code of commit [`ba258a0`](https://github.com/sipico/bunny-api-proxy/commit/ba258a035e15569dc38b9cb29e0ad024ef135517), one run for each size, with 2 client machines, 500 zones on each and 1 minute for each step: [1/4 core](https://github.com/sipico/bunny-api-proxy/actions/runs/52343907497), [1/2 core](https://github.com/sipico/bunny-api-proxy/actions/runs/52343921007), [1 core](https://github.com/sipico/bunny-api-proxy/actions/runs/52345500656), [4 cores](https://github.com/sipico/bunny-api-proxy/actions/runs/52345504417). Other versions can give other numbers.
- **The numbers help you to compare sizes; they are not a promise.** The machines of GitHub differ much from each other, and so will yours. You can [run the test yourself](../README.md#load-test).
- These clients are much busier than real ones: each sends its next request as soon as it has an answer. The number of clients was doubled or more at each step, so the real limit is somewhere between two steps.
- The test uses mockbunny, not bunny.net. The real bunny.net can take longer to answer and has its own limits, so expect fewer answers per second.
- The most memory is over the whole test, also with more clients than the size can handle. With twice the maximum number of connections, or more, most requests failed, but the proxy was never stopped for lack of memory.

If you need more:

- **Errors or a full memory:** give more memory first, and raise `GOMEMLIMIT` with it. The [limits of the proxy](SECURITY.md#too-many-large-or-slow-requests) follow `GOMEMLIMIT`.
- **Slow answers, and the processor is always busy:** give more processor. From one core, remove `GOMAXPROCS=1`.
- **Zones with thousands of records** need more memory for each request than the zones in our test.
- **Do not start a second instance on the same database:** always run one, and make it larger.

The next two parts explain the settings.

### Memory

The proxy is written in Go, which cleans up its memory from time to time. Two settings of Go, not of the proxy itself, decide how often. Set them together if the container has a memory limit:

- `GOGC=400` cleans up less often. The proxy then answers more requests, but uses more memory. With 64 clients at the same time and two processor cores, it needed about 25% less processor time per request, and 85 instead of 47 MB.
- `GOMEMLIMIT` is the amount of memory from which Go cleans up more often again. Use about 80% of the limit of the container: `200MiB` for 256 MB, `400MiB` for 512 MB. The rest is for what Go does not count, such as the buffers of the connections.

The example files for Docker Compose and Kubernetes have both settings, for their limit of 256 MB. Change them in those files: in the Docker Compose files, a value in `.env` does not count, because `environment` goes before `env_file`.

We measured this earlier than the table above, with an older version, so the numbers differ a little. It shows what the settings do, with the limits of the examples (256 MB and half a processor core), for clients that send their next request as soon as they have an answer:

| Clients at the same time | Most memory without the settings | Most memory with the settings |
|---|---|---|
| 1,024 | 168 MB | 216 MB |
| 2,048 | 256 MB, at the limit | 207 MB |
| 4,096, with a higher `MAX_CONNECTIONS` (see below) | stopped: out of memory | 215 MB |
| 8,192, without a maximum number of connections (see below) | not measured | stopped: out of memory |

`GOMEMLIMIT` is not a hard limit. Each connection needs some memory, so with too many clients the container could still be stopped. For that, the proxy has a **maximum number of connections**: `GOMEMLIMIT` divided by 100 KB, so 2,048 with `200MiB`. The log says it at the start. `MAX_CONNECTIONS` sets another number, or `0` for no maximum. A higher number is fine for normal clients, but not for thousands that send much and slowly. Without both settings there is none. At the maximum:

- For a new connection, the proxy closes the one that has waited longest for its next request. Clients then open a new one when they need it.
- If all are busy, requests on new connections get `503` with `Retry-After`. `/health` and `/ready` still work, so that the container is not restarted.
- The log says `maximum number of connections reached` (`WARN`), at most once a minute.

If there is a reverse proxy in front of the proxy, only its connections count, not those of the clients.

Close to the limit, Go uses much processor time to clean up, and the proxy gets slower. If that happens, give the container more memory, and change `GOMEMLIMIT` with it.

Without a memory limit for the container, you need neither setting. Do not set `GOGC=400` without `GOMEMLIMIT` if there is one: the proxy can then reach it sooner.

### Processor

If the container may use less than one processor core, set `GOMAXPROCS=1`. That is a setting of Go too: how many cores the proxy uses at the same time. Go looks at the limit of the container itself, but does not go below 2 because of it. With half a core, two busy cores use up the allowed time twice as fast, and the system then stops the proxy until the next tenth of a second begins. In our tests with half a core, the proxy answered 3 to 15% more requests with `GOMAXPROCS=1`.

The example files for Docker Compose and Kubernetes have a limit of half a core, and this setting. If you allow one core or more, remove it: with it, the proxy never uses more than one.

## Security Recommendations

### Essential Security Practices

1. **Protect Your bunny.net Master API Key**
   - Set via `BUNNY_API_KEY` environment variable (never in config files)
   - Store securely in a password manager or secrets manager
   - Never commit to version control
   - The key is used both for proxying to bunny.net and bootstrap authentication
   - Use a [scoped bunny.net key](SECURITY.md#bunnynet-master-api-key-management) with only `DnsZone` permissions

2. **Protect Admin Tokens**
   - Store admin tokens securely after creation
   - Tokens are shown only once and cannot be retrieved
   - Create separate tokens for different automation purposes
   - Rotate tokens periodically

3. **Network Security**
   - **Never expose port 8080 directly to the internet**
   - Always run behind a reverse proxy with TLS termination
   - Restrict admin API access to trusted networks only
   - Use firewall rules to limit proxy API access to authorized clients

4. **TLS/HTTPS**
   - Use Let's Encrypt or your organization's certificate authority
   - Renew certificates automatically (Traefik does this automatically)
   - Set HSTS headers in reverse proxy:
     ```
     Strict-Transport-Security: max-age=31536000; includeSubDomains
     ```

5. **API Key Management**
   - Rotate scoped keys regularly (quarterly recommended)
   - Delete unused keys immediately
   - Use the principle of least privilege (limit permissions/zones)
   - Audit key usage via the log at level `info` (see [Logging](#logging-best-practices))
   - Never share keys via email or chat (use secure secret management)

6. **Monitoring and Logging**
   - Aggregate logs to centralized service (ELK, Splunk, CloudWatch)
   - Alert on authentication failures and denied requests (see [Alerts on the log](#alerts-on-the-log))
   - Keep the log of changes to tokens and records (level `info`)

7. **Backup and Disaster Recovery**
   - Back up `/data/proxy.db` regularly (daily minimum)
   - Test restore procedures regularly
   - Store backups encrypted and off-site
   - Document recovery procedures

8. **Regular Updates**
   - Monitor for security updates
   - Test updates in staging before production
   - Automate dependency updates via Dependabot
   - Run `govulncheck` regularly for vulnerability scanning

9. **Access Control**
   - Limit admin API access to specific IP addresses if possible
   - Use a VPN or bastion host for administrative access
   - Consider implementing two-factor authentication at reverse proxy level
   - Audit admin action logs

10. **Database Security**
    - Store database file on encrypted filesystem (recommended)
    - Restrict file permissions: `chmod 600 /data/proxy.db`
    - Never backup credentials alongside unencrypted database files
    - Consider using encrypted volumes (LUKS, BitLocker, etc.)

## Allow List and Rate Limiting

Both **must be configured at your reverse proxy**. The examples in this repository do: [Traefik with Docker Compose](../examples/docker-compose.traefik.yml), [Traefik on Kubernetes](../examples/kubernetes/ingress.yaml.example) and [nginx](#pattern-3-nginx-reverse-proxy).

| Endpoint | Who | Limit per address | At once (burst) |
|----------|-----|-------------------|-----------------|
| `/admin` | Only your own addresses | 10 req/s | 20 |
| `/dnszone` | Everyone with a token | 50 req/s | 100 |
| `/health`, `/ready` | Everyone | None | |

More requests get `429 Too Many Requests`. An ACME client needs only a few requests per domain, one after the other, so it stays far below these limits.

**The address must be the real one.** The examples use the address of the connection. They ignore the `X-Forwarded-For` header, because a client can put any address in it.

- **Behind another load balancer or CDN**, every connection comes from there. Tell your reverse proxy to take the client's address from the header, but only for connections from that load balancer: [`depth`](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/ipallowlist/#ipstrategy) in Traefik (for the allow list and the rate limits), [`set_real_ip_from`](https://nginx.org/en/docs/http/ngx_http_realip_module.html) in nginx. Nobody may be able to go around the load balancer.
- **In Docker**, Traefik can see the gateway of the Docker network instead of the client: for connections from the same machine, and for IPv6 if the Docker network has no IPv6. Never put that gateway (such as `172.18.0.1`) in the allow list: then everyone who connects over IPv6 may use `/admin`.
- **With rootless Docker**, the reverse proxy may see one address for all clients. Allow list and rate limits per address do not work then. We did not test this setup.

**Why not in the application?** Rate limiting belongs at the reverse proxy layer for:
- Consistent protection across all endpoints without code duplication
- Easier to tune without redeploying the application
- Separation of concerns: proxy handles logic, reverse proxy handles infrastructure
- Per-IP tracking is more accurate at the edge (before load balancers)

**These limits count requests per second, not requests at the same time or slow connections.** If anyone on the internet can reach your reverse proxy, limit those too: [SECURITY.md](SECURITY.md#ddos-attacks--rate-limiting) says what to use in nginx and Traefik, and why the proxy cannot do it.

## Production Deployment Patterns

### Pattern 1: Kubernetes Deployment

The files are in [`examples/kubernetes/`](../examples/kubernetes/): `pvc.yaml` (storage), `deployment.yaml` with all settings, `service.yaml` and `ingress.yaml.example` (access from outside with HTTPS). The proxy always runs as one pod, because only one may use the SQLite database: keep `replicas: 1` and the strategy `Recreate`.

If you use the manifest from an older version of this guide, keep it: its volume claim is called `bunny-api-proxy-data`, so with the files here the proxy would start with a new, empty database.

You need `kubectl` with access to your cluster, a cluster that can provide persistent volumes, and `helm` to install Traefik and cert-manager.

**1. Get the files:**

```bash
git clone https://github.com/sipico/bunny-api-proxy.git
cd bunny-api-proxy
```

**2. Create a namespace (optional).** Without this step, everything goes into the namespace `default`.

```bash
kubectl create namespace bunny-api-proxy
# Use it for all commands below
kubectl config set-context --current --namespace=bunny-api-proxy
# Then change "namespace: default" in all files in examples/kubernetes
```

**3. Create the Secret with your bunny.net key.** This is one command. It asks for the key, so that the key does not end up in your shell history, and stops if you enter nothing:

```bash
printf 'bunny.net API key: ' && \
  read -rs KEY && echo && \
  test -n "$KEY" && \
  printf %s "$KEY" | kubectl create secret generic bunny-api-proxy-secret \
    --from-file=bunny-api-key=/dev/stdin; \
  unset KEY
```

[`secret.yaml.example`](../examples/kubernetes/secret.yaml.example) shows other ways, such as an external secret manager.

**4. Start the proxy.** First put a fixed version in `deployment.yaml`: change `latest` in the line `image:` to the tag of a [release](https://github.com/sipico/bunny-api-proxy/releases). Then you always know which version runs, and can [go back](#kubernetes-upgrade) to it.

```bash
kubectl apply -f examples/kubernetes/pvc.yaml
kubectl apply -f examples/kubernetes/deployment.yaml
kubectl apply -f examples/kubernetes/service.yaml

# Wait until it runs
kubectl rollout status deployment/bunny-api-proxy
kubectl logs -l app=bunny-api-proxy

# Try it from your own machine
kubectl port-forward service/bunny-api-proxy 8080:8080
curl http://localhost:8080/health   # in a second terminal
```

**5. Set up HTTPS (with Traefik and cert-manager):**

```bash
# Install Traefik. externalTrafficPolicy=Local keeps the address of the client,
# which the allow list for /admin needs.
helm install traefik oci://ghcr.io/traefik/helm/traefik \
  --namespace traefik --create-namespace \
  --set service.spec.externalTrafficPolicy=Local

# Install cert-manager
helm install cert-manager oci://quay.io/jetstack/charts/cert-manager \
  --namespace cert-manager --create-namespace --set crds.enabled=true

# Change every line with CHANGE THIS: domain, email and your own address
cp examples/kubernetes/ingress.yaml.example examples/kubernetes/ingress.yaml
nano examples/kubernetes/ingress.yaml
kubectl apply -f examples/kubernetes/ingress.yaml

# Check the routes and the certificate
kubectl describe ingressroute bunny-api-proxy
kubectl get certificate bunny-api-proxy-tls
```

Ingress NGINX, which this guide used before, is [retired](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/) and gets no security fixes. Replace it if you still use it.

### Pattern 2: systemd Service (Bare Metal)

For running on Linux servers without containers, including a Raspberry Pi with a 64-bit OS.

If you installed it with an older version of this guide, keep your user (`bunny`), your settings file (`/etc/bunny-api-proxy/env`) and your service file, and use your names in the commands of this guide. The old service file also sets `LISTEN_ADDR` and `DATABASE_PATH`. With the service file below and your old settings, the proxy does not start, or other machines can reach it.

**1. Download a release binary** (linux amd64 and arm64, from release 2026.11.1):
```bash
VERSION=2026.12.1   # pick a release: https://github.com/sipico/bunny-api-proxy/releases
case "$(uname -m)" in
  x86_64)  ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;   # Raspberry Pi 3/4/5 with a 64-bit OS
  *) echo "unsupported architecture: $(uname -m)" ;;
esac
BASE=https://github.com/sipico/bunny-api-proxy/releases/download/$VERSION
# Installs only if the checksum is right (OK)
curl -fLO "$BASE/bunny-api-proxy-$VERSION-linux-$ARCH" &&
  curl -fLO "$BASE/SHA256SUMS" &&
  sha256sum --check --ignore-missing SHA256SUMS &&
  sudo install -m 755 "bunny-api-proxy-$VERSION-linux-$ARCH" /usr/local/bin/bunny-api-proxy
```

`SHA256SUMS` only shows that the download is complete. To check where a release after 2026.11.1 came from, see [Verify where a download came from](#verify-where-a-download-came-from).

**Or build from source** (with the Go version in `go.mod`):
```bash
git clone https://github.com/sipico/bunny-api-proxy.git
cd bunny-api-proxy
go build -o bunny-api-proxy ./cmd/bunny-api-proxy
sudo install -m 755 bunny-api-proxy /usr/local/bin/bunny-api-proxy
```

**2. Create the user, the data directory and the settings file:**
```bash
sudo useradd --system --home /var/lib/bunny-api-proxy \
  --shell /usr/sbin/nologin bunny-proxy

sudo mkdir -p /var/lib/bunny-api-proxy /etc/bunny-api-proxy
sudo chown -R bunny-proxy:bunny-proxy /var/lib/bunny-api-proxy
sudo chmod 700 /var/lib/bunny-api-proxy
sudo chown root:bunny-proxy /etc/bunny-api-proxy
sudo chmod 750 /etc/bunny-api-proxy

sudo touch /etc/bunny-api-proxy/.env
sudo chown root:bunny-proxy /etc/bunny-api-proxy/.env
sudo chmod 640 /etc/bunny-api-proxy/.env
sudo nano /etc/bunny-api-proxy/.env
```

Put this in the file. `LISTEN_ADDR` is for a reverse proxy with TLS on this machine ([Pattern 3](#pattern-3-nginx-reverse-proxy)): no other machine can reach the proxy itself.
```bash
BUNNY_API_KEY=your-bunny-net-api-key
LISTEN_ADDR=127.0.0.1:8080
DATABASE_PATH=/var/lib/bunny-api-proxy/proxy.db
LOG_LEVEL=info
```

**3. Create the service file** `/etc/systemd/system/bunny-api-proxy.service`. The one in [`examples/systemd/`](../examples/systemd/bunny-api-proxy.service) has the same settings, with an explanation of each.

```ini
[Unit]
Description=Bunny API Proxy - API proxy for bunny.net with scoped API keys
Documentation=https://github.com/sipico/bunny-api-proxy
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=bunny-proxy
Group=bunny-proxy
WorkingDirectory=/var/lib/bunny-api-proxy
EnvironmentFile=/etc/bunny-api-proxy/.env
ExecStart=/usr/local/bin/bunny-api-proxy
Restart=always
RestartSec=5s
TimeoutStopSec=50s
NoNewPrivileges=true
CapabilityBoundingSet=~CAP_NET_RAW CAP_NET_ADMIN CAP_SYS_ADMIN
CapabilityBoundingSet=~CAP_SYS_MODULE CAP_AUDIT_WRITE CAP_MAC_ADMIN
PrivateTmp=true
ProtectKernelLogs=true
ProtectKernelModules=true
ProtectProc=invisible
ProtectSystem=strict
ReadWritePaths=/var/lib/bunny-api-proxy
ProtectHome=true
PrivateDevices=true
LimitNOFILE=65536
LimitNPROC=512
StandardOutput=journal
StandardError=journal
SyslogIdentifier=bunny-api-proxy

[Install]
WantedBy=multi-user.target
```

**4. Start the service:**
```bash
sudo systemctl daemon-reload
sudo systemctl enable --now bunny-api-proxy

# Check it
sudo systemctl status bunny-api-proxy
curl http://localhost:8080/health

# View logs
sudo journalctl -u bunny-api-proxy -f
```

After a change of the settings file: `sudo systemctl restart bunny-api-proxy`.

### Pattern 3: nginx Reverse Proxy

For TLS termination, the allow list and the rate limits. First get a certificate (this uses port 80):

```bash
sudo apt-get install -y nginx certbot python3-certbot-nginx
sudo certbot certonly --nginx -d api-proxy.example.com
```

Then create `/etc/nginx/sites-available/bunny-api-proxy`:

```nginx
# Per client address: 10 MB remembers about 160,000 addresses
limit_req_zone $binary_remote_addr zone=bunny_admin:10m rate=10r/s;
limit_req_zone $binary_remote_addr zone=bunny_api:10m rate=50r/s;

upstream bunny_api_proxy {
    server 127.0.0.1:8080;
}

server {
    listen 80;
    listen [::]:80;  # IPv6; leave out both [::] lines if the machine has none
    server_name api-proxy.example.com;
    return 301 https://$server_name$request_uri;
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    server_name api-proxy.example.com;

    # SSL configuration
    ssl_certificate /etc/letsencrypt/live/api-proxy.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/api-proxy.example.com/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_ciphers HIGH:!aNULL:!MD5;
    ssl_prefer_server_ciphers on;
    ssl_session_cache shared:SSL:10m;
    ssl_session_timeout 10m;

    # Security headers
    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;
    add_header X-Frame-Options "DENY" always;
    add_header X-Content-Type-Options "nosniff" always;
    # The proxy sends these two as well: do not send them twice
    proxy_hide_header X-Frame-Options;
    proxy_hide_header X-Content-Type-Options;
    add_header X-XSS-Protection "1; mode=block" always;

    # Proxy configuration
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_connect_timeout 15s;
    proxy_send_timeout 15s;
    # Longer than the 40s after which the proxy itself gives up
    proxy_read_timeout 45s;

    # nginx decodes and shortens a path (%2f, //, /../) before it chooses a
    # location below, but passes on the original. With such a path, someone
    # could go around the allow list and the rate limits. The API needs none of
    # these, so only plain paths are accepted.
    if ($request_uri !~ "^(/[A-Za-z0-9_-]+)*/?([?]|$)") {
        return 404;
    }

    # Too many requests: 429 instead of nginx's default 503
    limit_req_status 429;

    # The DNS API
    location / {
        limit_req zone=bunny_api burst=100 nodelay;
        proxy_pass http://bunny_api_proxy;
    }

    # The admin API: only for these addresses
    location /admin {
        allow 192.0.2.10;  # CHANGE THIS to your own address or network (also IPv6)
        deny all;
        limit_req zone=bunny_admin burst=20 nodelay;
        proxy_pass http://bunny_api_proxy;
    }

    # Health checks: no rate limit
    location = /health {
        access_log off;
        proxy_pass http://bunny_api_proxy;
    }
    location = /ready {
        access_log off;
        proxy_pass http://bunny_api_proxy;
    }
}
```

Enable it:
```bash
sudo ln -s /etc/nginx/sites-available/bunny-api-proxy /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
```

## Backup and Recovery

### What to Backup

The SQLite database contains:
- Token hashes (admin and scoped tokens)
- Permissions for each token
- Configuration (log level, etc.)

**Note**: The master bunny.net API key is NOT stored in the database - it comes from the `BUNNY_API_KEY` environment variable.

**Location**: `/data/proxy.db` (inside container or mounted volume)

### Backup Procedure

The database runs in SQLite's WAL mode: recent writes can sit in `proxy.db-wal` until SQLite folds them into `proxy.db`. **Copying `proxy.db` (with `cp`, `tar`, ...) while the proxy runs can therefore miss recent changes or produce an inconsistent file.** Use the built-in `backup` command instead. It writes a consistent copy (SQLite `VACUUM INTO`), is safe while the proxy keeps running, and never overwrites an existing file. The image is distroless, so there is no `sqlite3` in it; the command is part of the proxy binary.

**Docker (also with Docker Compose):**
```bash
# Write the backup inside the data volume, then copy it out
BACKUP=proxy-$(date +%Y%m%d-%H%M%S).db
docker exec bunny-api-proxy /app/bunny-api-proxy backup "/data/$BACKUP"
docker cp "bunny-api-proxy:/data/$BACKUP" .
```

The distroless image has no shell or `rm`, so the file also stays in the volume. Cleaner: write to a separate mounted backup directory, here every night with cron:

```bash
# crontab -e. /srv/bunny-proxy-backups is mounted at /backup in the container
# and belongs to UID 65532
0 2 * * * docker exec bunny-api-proxy /app/bunny-api-proxy backup /backup/proxy-$(date +\%Y\%m\%d).db && find /srv/bunny-proxy-backups -name "proxy-*.db" -mtime +30 -delete
```

**systemd:** as the user of the service, to a directory where that user may write:
```bash
sudo install -d -o bunny-proxy -m 700 /backups
sudo -u bunny-proxy DATABASE_PATH=/var/lib/bunny-api-proxy/proxy.db \
  /usr/local/bin/bunny-api-proxy backup /backups/proxy-$(date +%Y%m%d-%H%M%S).db
```

**Stopped proxy:** if the proxy is stopped cleanly, SQLite has folded the WAL into `proxy.db`, and a plain copy is consistent:
```bash
docker stop bunny-api-proxy
docker run --rm --volumes-from bunny-api-proxy -v "$(pwd)":/backup alpine \
  cp /data/proxy.db /backup/proxy-$(date +%Y%m%d-%H%M%S).db
docker start bunny-api-proxy
```

**Kubernetes:** if you use the manifest from an older version of this guide, change the claim `bunny-api-proxy-pvc` to `bunny-api-proxy-data` in both manifests below.

`kubectl cp` needs `tar` in the container, which the image does not have. So copy the backup with a second pod. Save this as `backup-copy.yaml`:
```yaml
apiVersion: v1
kind: Pod
metadata:
  name: bunny-api-proxy-backup-copy
spec:
  affinity:
    podAffinity:  # on the node of the proxy, which has the volume
      requiredDuringSchedulingIgnoredDuringExecution:
      - labelSelector:
          matchLabels:
            app: bunny-api-proxy
        topologyKey: kubernetes.io/hostname
  containers:
  - name: copy
    image: alpine
    command: ["sleep", "3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: bunny-api-proxy-pvc
```

```bash
BACKUP=proxy-$(date +%Y%m%d-%H%M%S).db
kubectl exec deployment/bunny-api-proxy -- /app/bunny-api-proxy backup "/data/$BACKUP"
kubectl apply -f backup-copy.yaml
kubectl wait --for=condition=Ready --timeout=2m pod/bunny-api-proxy-backup-copy
# Copy it, and then remove it from the volume
kubectl cp "bunny-api-proxy-backup-copy:/data/$BACKUP" "./$BACKUP" &&
  kubectl exec bunny-api-proxy-backup-copy -- rm "/data/$BACKUP"
kubectl delete pod bunny-api-proxy-backup-copy --now
```

Or make a volume snapshot, if your cluster supports it. It holds `proxy.db` and `proxy.db-wal` from the same moment, and SQLite replays the WAL on start:
```bash
kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: bunny-api-proxy-snapshot-$(date +%Y%m%d)
spec:
  source:
    persistentVolumeClaimName: bunny-api-proxy-pvc
EOF

# It is only a backup when READYTOUSE is true
kubectl get volumesnapshot
```

Copy your backups to another machine too, for example with `rsync`.

The proxy also writes an automatic backup before every schema migration (see [Database Migrations](#database-migrations)).

### Recovery Procedure

**A restore also undoes what you took away.** Tokens and permissions are again as they were when the backup was made:
- A token that you deleted after the backup works again, also if you deleted it because it leaked.
- A permission that you removed or made smaller after the backup is back as it was.
- A token that you created after the backup is gone. To manage tokens, you need an admin token that is in the backup. If you no longer have one, see [If Admin Token is Lost](#if-admin-token-is-lost).

So do this:
1. **Before you stop the proxy,** save the answers of `GET /admin/api/tokens` and, for each scoped token, of `GET /admin/api/tokens/{id}`. If the proxy no longer works, look in its log for `token deleted` and `permission deleted` instead (level `INFO`). `docker rm` also deletes the log.
2. Restore the backup with the steps below.
3. **At once after the start,** delete those tokens again and [correct those permissions](API.md#post-adminapitokens). They work from the moment the proxy starts. If you have no old answers, check every token in the list. Releases up to 2026.12.1 use other names for the fields of a permission, such as `ZoneID` for `zone_id`.

Stop the proxy before you restore. The restored file must belong to the user that runs the proxy. `proxy.db-wal` and `proxy.db-shm` next to the database must go, or SQLite applies them to the restored file. The commands remove them only after the backup is copied, because they can hold your newest tokens.

**Docker (also with Docker Compose),** with the backup in the current directory. Stop the container, but do not remove it (no `docker compose down`): the second command finds the volume through it.
```bash
docker stop bunny-api-proxy
docker run --rm --volumes-from bunny-api-proxy -v "$(pwd)":/backup alpine sh -c \
  'cp /backup/proxy-YYYYMMDD-HHMMSS.db /data/restore.db && chown 65532:65532 /data/restore.db && rm -f /data/proxy.db-wal /data/proxy.db-shm && mv /data/restore.db /data/proxy.db'
docker start bunny-api-proxy
```

If the backup is still in the volume, such as the one that the proxy makes before a migration, write `/data/<backup>` instead of `/backup/proxy-YYYYMMDD-HHMMSS.db`.

An earlier version of this guide made a `.tar.gz` file. Unpack it first: `tar xzf proxy-backup-YYYYMMDD-HHMMSS.tar.gz`. It contains `proxy.db`.

**systemd:**
```bash
sudo systemctl stop bunny-api-proxy
sudo cp /backups/proxy-YYYYMMDD-HHMMSS.db /var/lib/bunny-api-proxy/restore.db &&
  sudo chown bunny-proxy:bunny-proxy /var/lib/bunny-api-proxy/restore.db &&
  sudo rm -f /var/lib/bunny-api-proxy/proxy.db-wal /var/lib/bunny-api-proxy/proxy.db-shm &&
  sudo mv /var/lib/bunny-api-proxy/restore.db /var/lib/bunny-api-proxy/proxy.db
sudo systemctl start bunny-api-proxy
```

**Kubernetes, from a backup file:** this uses the pod in `backup-copy.yaml` from the [backup](#backup-procedure). Start it before you stop the proxy, because it must run on the same node:
```bash
kubectl apply -f backup-copy.yaml
kubectl wait --for=condition=Ready --timeout=2m pod/bunny-api-proxy-backup-copy
kubectl scale deployment bunny-api-proxy --replicas=0
kubectl wait --for=delete --timeout=2m pod -l app=bunny-api-proxy

# 1000 is the user in deployment.yaml. With the manifest from an older version
# of this guide, it is 65532
kubectl cp ./proxy-YYYYMMDD-HHMMSS.db bunny-api-proxy-backup-copy:/data/restore.db &&
  kubectl exec bunny-api-proxy-backup-copy -- sh -c \
  'chown 1000:1000 /data/restore.db && rm -f /data/proxy.db-wal /data/proxy.db-shm && mv /data/restore.db /data/proxy.db'

kubectl scale deployment bunny-api-proxy --replicas=1
kubectl delete pod bunny-api-proxy-backup-copy --now
```

If the backup is still in the volume, such as the one that the proxy makes before a migration, use this instead of the `kubectl cp` command: `kubectl exec bunny-api-proxy-backup-copy -- cp /data/<backup> /data/restore.db`

**Kubernetes, from a volume snapshot:** make a new claim from it, and let the proxy use that one:
```bash
kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: bunny-api-proxy-pvc-restored
spec:
  dataSource:
    name: bunny-api-proxy-snapshot-YYYYMMDD
    kind: VolumeSnapshot
    apiGroup: snapshot.storage.k8s.io
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 1Gi  # at least the size of the old claim: 10Gi in the manifest from an older version of this guide
EOF

kubectl patch deployment bunny-api-proxy -p \
  '{"spec":{"template":{"spec":{"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"bunny-api-proxy-pvc-restored"}}]}}}}'
```

Also change `claimName` in `deployment.yaml` to the new claim. Otherwise the next `kubectl apply` goes back to the old one.

**Then** check that it works: `curl http://localhost:8080/ready`, and delete or correct again what the restore brought back (step 3 at the start of this section).

### If Admin Token is Lost

Admin tokens are stored as hashes, so a lost one cannot be shown again. If you have another admin token, use it to create a new one and to delete the lost one.

If you lost the only one, nobody can manage tokens: the bunny.net key gets `401` as long as an admin token is stored, even if nobody knows it. This can also happen when the connection breaks while you create the very first admin token: the token is stored, but you never saw it. The proxy cannot prevent that. You need access to the machine to repair it.

**New setup, nothing to keep:** delete the database.

```bash
docker stop bunny-api-proxy
docker rm bunny-api-proxy
docker volume rm bunny-proxy-data
```

Your volume can have another name; see `docker volume ls`.

With the Docker Compose example of this guide, `docker compose down -v` does the same. Without Docker, or if `/data` is a directory of your machine (as in the `docker-compose.yml` of the repository), stop the proxy and delete `proxy.db`, `proxy.db-wal` and `proxy.db-shm` in it (the last two may not exist).

**You have scoped tokens to keep:** make a [backup](#backup-procedure), then stop the proxy and delete only the admin tokens. All of them stop working; the scoped tokens stay as they are.

```bash
docker stop bunny-api-proxy
docker run --rm --volumes-from bunny-api-proxy alpine sh -c \
  'apk add -q sqlite && sqlite3 /data/proxy.db "DELETE FROM tokens WHERE is_admin = 1"'
```

Stop the container, but do not remove it: `--volumes-from` finds the volume through it. Without Docker, install `sqlite3` and run (the path is an example):

```bash
sudo systemctl stop bunny-api-proxy
sudo sqlite3 /var/lib/bunny-api-proxy/proxy.db "DELETE FROM tokens WHERE is_admin = 1"
```

**Then** start the proxy again and create a new admin token with the bunny.net key, as in [Step 1](#step-1-bootstrap---create-first-admin-token). To start it:

- after `docker rm` or `docker compose down`: the same command as the first time
- after only `docker stop`: `docker start bunny-api-proxy`
- with systemd: `sudo systemctl start bunny-api-proxy`

## Upgrading

Upgrades are safe and straightforward. The database schema is migrated automatically on startup.

### Database Migrations

- **Skipping releases is fine.** Every release contains all earlier migration steps. You can upgrade from any release (2026.02.1 or later) directly to the newest one. There is no need to upgrade release by release.
- **All or nothing.** All pending steps run in one SQLite transaction. If a step fails, the proxy does not start and the database is left exactly as it was.
- **Automatic backup.** Before migrating an existing database, the proxy writes a copy next to it, for example `/data/proxy.db.v2-backup-20261105T061846.480914501Z` (the old schema version and the UTC time). If the backup cannot be written, nothing is migrated. Backups are not deleted automatically, so remove old ones once the upgrade is confirmed.
- **Downgrades are refused.** A release started on a database written by a newer release stops with `database schema is newer than this version of bunny-api-proxy supports`. Releases before version tracking (2026.02.1 and 2026.02.2) cannot detect this, so do not start them on a migrated database.
- The log shows what happened: `database schema migrated from_version=4 to_version=5 backup=...`.
- **Leftover permissions are removed.** On start, the proxy deletes permissions whose token no longer exists. Versions up to 2026.11.1 could leave them behind when a token was deleted; they grant nothing. The log says how many: `removed permissions of tokens that no longer exist count=2`. If they cannot be removed, for example because the database is read-only, the proxy logs a warning and starts anyway, unless the schema must be migrated. When the schema is migrated too, the backup is made first and still contains them.

**Check the log after upgrading** for `permission contains a record type that no longer exists`. Since this release, record type `SPF` grants nothing (bunny.net calls type 5 `Redirect`); see [API.md](API.md) for what to grant instead.

**Rolling back an upgrade:** if the upgrade migrated the database, there is a new file `proxy.db.v<old version>-backup-<time>` next to it. The older release then needs the database from before: that backup or your own. **Before you stop the proxy, [save the list of tokens and permissions](#recovery-procedure).** [Restore the backup](#recovery-procedure) **before** you start the older release, because 2026.02.1 and 2026.02.2 start on the migrated database without a warning. Start the older release only if the restore gave no error. **Tokens that you deleted after the upgrade work again,** and permissions that you made smaller are back as they were: [change both again](#recovery-procedure). Tokens created after the upgrade are not in the backup.

**2026.12.1 and older have no limit to record names.** They ignore the field `record_names` without an error, and the token then has access to all names. If you do not want that, delete the permission. After you upgrade again, add it with the limit.

### Docker Upgrade

```bash
# Pull the latest image
docker pull ghcr.io/sipico/bunny-api-proxy:latest

# Stop the current container
docker stop bunny-api-proxy

# Remove the old container
docker rm bunny-api-proxy

# Start with the new image: the same "docker run" command as the first time

# Verify
docker logs bunny-api-proxy
curl http://localhost:8080/ready
```

If the upgrade [migrated the database](#database-migrations), first [save the list of tokens and permissions](#recovery-procedure). To go back, use the same steps with the older version instead of `latest`. If the database was migrated, [restore the backup](#recovery-procedure) between `docker stop` and `docker rm`, and do not start the container again in between.

### Docker Compose Upgrade

With the Traefik example, add its [options and address](#production-docker-compose-with-reverse-proxy).

```bash
# Pull the latest image
docker compose pull

# Restart with new image
docker compose up -d

# Verify
docker compose logs bunny-api-proxy
curl http://localhost:8080/ready
```

If the upgrade [migrated the database](#database-migrations), first [save the list of tokens and permissions](#recovery-procedure). To go back, run `docker compose stop`. If the database was migrated, [restore the backup](#recovery-procedure), but leave out the last command, `docker start`. Then set the older version as `image` and run `docker compose up -d`.

### Kubernetes Upgrade

You need the old version if you want to go back. If your `image` is `latest`, the tag does not tell you. Then save the answer of this command before you upgrade:

```bash
kubectl get pod -l app=bunny-api-proxy \
  -o jsonpath='{.items[0].status.containerStatuses[0].imageID}{"\n"}'
# ghcr.io/sipico/bunny-api-proxy@sha256:...
```

Upgrade:

```bash
kubectl set image deployment/bunny-api-proxy \
  bunny-api-proxy=ghcr.io/sipico/bunny-api-proxy:<version>
kubectl rollout status deployment/bunny-api-proxy
```

Also change `image` in your own manifest (`deployment.yaml`) to this version. Otherwise the next `kubectl apply` goes back to the old one.

To go back, use the same `kubectl set image` command with the old version, or with the whole `ghcr.io/sipico/bunny-api-proxy@sha256:...` that you saved. Change your manifest too.

**If the upgrade [migrated the database](#database-migrations), do not run it yet.** First [save the list of tokens and permissions](#recovery-procedure). Then [restore the backup](#recovery-procedure):

- **From a backup file:** run `kubectl set image` in the middle of those steps, just before `kubectl scale deployment bunny-api-proxy --replicas=1`.
- **From a volume snapshot:** stop the proxy first. Otherwise the new version starts on the restored database and migrates it again.
  ```bash
  kubectl scale deployment bunny-api-proxy --replicas=0
  kubectl wait --for=delete --timeout=2m pod -l app=bunny-api-proxy
  ```
  Then do the steps for the snapshot, run `kubectl set image`, and last `kubectl scale deployment bunny-api-proxy --replicas=1`.

**Do not use `kubectl rollout undo` if the old `image` was `latest`:** it goes back to the tag `latest`, not to the old version. If the node no longer has the old image, it downloads the newest one, and the new version runs again without an error.

### systemd Upgrade

First [make a backup](#backup-procedure) and keep the old binary:
```bash
sudo cp /usr/local/bin/bunny-api-proxy /usr/local/bin/bunny-api-proxy.old
```

Install the new binary with [step 1 of the installation](#pattern-2-systemd-service-bare-metal) and the new `VERSION`. Then:
```bash
sudo systemctl restart bunny-api-proxy

# Verify
sudo journalctl -u bunny-api-proxy -n 50
curl http://localhost:8080/ready
```

If the upgrade [migrated the database](#database-migrations), first [save the list of tokens and permissions](#recovery-procedure). To go back, stop the proxy and put the old binary back:
```bash
sudo systemctl stop bunny-api-proxy
sudo mv /usr/local/bin/bunny-api-proxy.old /usr/local/bin/bunny-api-proxy
```

If the database was migrated, now [restore the backup](#recovery-procedure). The automatic one is `/var/lib/bunny-api-proxy/proxy.db.v<old version>-backup-<time>`. Otherwise only start the proxy: `sudo systemctl start bunny-api-proxy`.

### Upgrade Checklist

- [ ] Backup `/data/proxy.db` before upgrading
- [ ] Pull latest image
- [ ] Restart container/service
- [ ] Verify `/ready` endpoint returns OK
- [ ] Test scoped token functionality
- [ ] Check logs for errors: `docker logs bunny-api-proxy`
- [ ] Confirm admin API is accessible (e.g., `/admin/api/tokens`)

## Monitoring and Health Checks

### Health Check Endpoints

Two endpoints provide deployment status:

**`GET /health` - Liveness Check**
- Returns immediately if process is alive
- Used to determine if container should be restarted
- No external dependencies checked

```bash
curl http://localhost:8080/health
# Response: {"status":"ok"}
```

**`GET /ready` - Readiness Check**
- Verifies database connectivity and accessibility
- Used to determine if container should receive traffic
- Will return 503 Service Unavailable if database is inaccessible. The log says why: one line `database unavailable` (level `ERROR`) with the `error`, not one for every check, and `database available again` (level `INFO`) after the first check that succeeds. `no answer after 1s` in the reason means that the database did not answer before the client gave up, or within 5 seconds. `GET /admin/ready` does the same check, with its own lines in the log

```bash
curl http://localhost:8080/ready
# Success: {"status":"ok"}
# Failure: {"status":"not_ready","error":"database unavailable"}
```

### Docker Health Check Configuration

Already included in Dockerfile:

```dockerfile
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/app/bunny-api-proxy", "health"]
```

The image has no shell, `wget` or `curl`, so a health check of your own must use this command too.

### Monitoring with Prometheus

The proxy exports Prometheus metrics on an internal-only listener for security (issue #294).

**Important**: Metrics are NOT accessible on the public API port (8080). They are only available on the internal metrics listener:
- Default: `http://localhost:9090/metrics`
- Configurable via: `METRICS_LISTEN_ADDR` environment variable

**Prometheus scrape config**:
```yaml
scrape_configs:
  - job_name: 'bunny-api-proxy'
    static_configs:
      - targets: ['localhost:9090']  # In Docker Compose: bunny-api-proxy:9090
    metrics_path: '/metrics'
```

**For Docker Compose**, add this in `docker-compose.override.yml`. Prometheus reads the metrics over the network that both containers share, so the proxy publishes no port for them:
```yaml
services:
  bunny-api-proxy:
    environment:
      METRICS_LISTEN_ADDR: ":9090"  # Reachable in the Docker network, not outside

  prometheus:
    image: prom/prometheus:v3.17.0
    volumes:
      - ./prometheus.yml:/etc/prometheus/prometheus.yml:ro
    ports:
      - "127.0.0.1:9091:9090"  # Prometheus itself, only on this machine
```

**Security note**: In production, restrict access to the metrics listener (port 9090) to authorized monitoring systems only. Do not expose it to the public internet.

| Metric | Type | Labels | What it counts |
|--------|------|--------|----------------|
| `bunny_proxy_requests_total` | Counter | `method`, `path`, `status` | Requests |
| `bunny_proxy_request_duration_seconds` | Histogram | `method`, `path`, `status` | Duration of the requests |
| `bunny_proxy_auth_failures_total` | Counter | `reason` | Requests refused because of their key or its permissions. The reasons are [the same as in the log](#alerts-on-the-log) |
| `bunny_proxy_info` | Gauge | `version` | Always 1. `version` is the version of the proxy |

**Labels**: `status` is the HTTP status code, for example `200`; `499` means that the client disconnected before the answer, or did not send its whole request in time. `path` is the route, not the requested URL: `/dnszone/:id/records` for every zone. Requests that match no route, or use a method the route does not have, are counted as `unmatched`. Exceptions are `/admin`, `/admin/`, `/admin/api` and `/admin/api/`, which are counted under that path. Non-standard HTTP methods are counted as `other`.

### Key Metrics to Monitor

1. **Availability**: `up` in Prometheus, and the `/ready` endpoint
2. **Error rate**: `bunny_proxy_requests_total` with a `status` of `5..`, or `status` of the log lines `Request completed`
3. **Authentication failures**: `bunny_proxy_auth_failures_total`. The log lines with a `reason` say who it was (see [Alerts on the log](#alerts-on-the-log))
4. **Request latency**: `bunny_proxy_request_duration_seconds`, or `duration_ms` of `Request completed`. The 95th percentile: `histogram_quantile(0.95, sum by (le) (rate(bunny_proxy_request_duration_seconds_bucket[5m])))`
5. **Database connectivity**: Any DB errors in logs
6. **Uptime**: Container restart frequency
7. **Crashes**: Any `Panic while handling a request` in the logs is a bug in the proxy; please report it with the `stack` field

### Sample Monitoring Setup (ELK Stack)

```yaml
# Filebeat configuration to ship logs to Elasticsearch
filebeat.inputs:
- type: container
  paths:
    - '/var/lib/docker/containers/*/*.log'
  processors:
    - add_docker_metadata: ~

output.elasticsearch:
  hosts: ["elasticsearch:9200"]
  index: "bunny-api-proxy-%{+yyyy.mm.dd}"

setup.kibana:
  host: "kibana:5601"
```

Then create dashboards in Kibana to visualize:
- Request rates and response times
- Authentication failures
- Error trends
- Service availability

### Alerting Rules (Example)

The metrics start at 0 with each start of the proxy, and a series for an error appears only with that error. So use these rules together with the [alerts on the log](#alerts-on-the-log), which also see the first failed request to bunny.net.

```yaml
# Prometheus alerting rules
groups:
  - name: bunny_api_proxy
    rules:
      - alert: BunnyAPIProxyDown
        expr: up{job="bunny-api-proxy"} == 0
        for: 2m
        annotations:
          summary: "Bunny API Proxy is down"

      - alert: BunnyAPIProxyNotReady
        # Needs something that asks /ready, such as the readinessProbe in Kubernetes.
        # The health check of the Docker image is not enough: it asks /health
        expr: sum by (instance) (increase(bunny_proxy_requests_total{path="/ready",status="503"}[2m])) > 0
        for: 1m
        annotations:
          summary: "Bunny API Proxy is not ready (database issue)"

      - alert: HighErrorRate
        # More than 5% of the requests in 15 minutes. Without "for", so that it also
        # fires when one short run of a certificate client fails. Health checks and
        # what scanners cause (401, unknown paths) do not count.
        # Prometheus cannot see the first errors of a kind (method, path and status)
        # after a start of the proxy: also alert on level ERROR in the log
        expr: |
          sum by (instance) (increase(bunny_proxy_requests_total{status=~"5..",path!~"/health|/ready"}[15m]))
            / sum by (instance) (increase(bunny_proxy_requests_total{status!="401",path!~"/health|/ready|/admin/?|unmatched"}[15m])) > 0.05
        annotations:
          summary: "High error rate: more than 5% of the requests failed"

      - alert: BunnyAPIProxyTokenRefused
        expr: sum by (instance, reason) (increase(bunny_proxy_auth_failures_total{reason=~"permission_denied|expired"}[5m])) > 0
        annotations:
          summary: "A token is expired or not allowed to do this ({{ $labels.reason }}); the log says which one"

      - alert: BunnyAPIProxyManyWrongKeys
        # More than one per second. Anyone who can reach the proxy can cause them
        expr: sum by (instance) (rate(bunny_proxy_auth_failures_total{reason=~"missing|invalid"}[5m])) > 1
        for: 5m
        annotations:
          summary: "Many requests without a valid key"
```

### Logging Best Practices

**Log Levels and When to Use**

| Level | Use Case | Performance Impact |
|-------|----------|-------------------|
| `error` | Failures only | Lowest |
| `warn` | Also refused requests: wrong keys and missing permissions | Very low |
| `info` | Default. Also every request, and who changed what | Low |
| `debug` | Troubleshooting only | Medium (verbose) |

**Change Log Level at Runtime** (no restart needed):

```bash
curl -X POST http://localhost:8080/admin/api/loglevel \
  -H "AccessKey: admin-token" \
  -H "Content-Type: application/json" \
  -d '{"level":"debug"}'
```

**What a line looks like**

The log goes to standard output. Every line is one JSON object:

```json
{"time":"2026-12-26T10:30:45.123Z","level":"INFO","msg":"add record","request_id":"0b7e4c1a-5d0f-4f7e-9d0c-6a1c2f3e4d5b","token_id":3,"token_name":"acme-client","name":"_acme-challenge","zone_id":12345,"record_id":67890,"record_type":"TXT"}
{"time":"2026-12-26T10:30:45.124Z","level":"INFO","msg":"Request completed","request_id":"0b7e4c1a-5d0f-4f7e-9d0c-6a1c2f3e4d5b","token_id":3,"token_name":"acme-client","method":"PUT","path":"/dnszone/12345/records","status":201,"duration_ms":87,"size":512,"remote_addr":"172.18.0.2:41234"}
```

- `request_id` is in all lines of a request, and in the `X-Request-ID` header of the answer. A client can choose it with the same header, so it is no proof of who sent a request.
- `token_id` and `token_name` say which token made the request. Requests with the bunny.net key, which only the first setup accepts, have `master_key` instead. Lines about managing tokens also name the token that was changed, as `id` or `target_token_id`.
- `Request completed` comes once per request, also for health checks and for requests without a token. It has the path without the query. **Do not put a key into a URL**: a key that a client pastes into the path ends up in the log. `aborted` is `true` if the proxy closed the connection instead of completing the answer, for example after a crash in the middle of it; `status` is then the one already sent, or `0`.
- `remote_addr` is the address of the connection. **Behind a reverse proxy, that is the reverse proxy**: use its own log for the addresses of your clients.
- Status `499` means that the client disconnected before the answer, or did not send its whole request in time. That is not a failure of the proxy or of bunny.net.
- A text of more than 500 bytes is cut off, except bodies and query parameters at level `debug`, and the stack of a panic. Line breaks and control characters are escaped, so nobody can forge a line. Read the lines with a JSON parser, and do not rely on the order of the attributes.
- At level `info` and above, the proxy logs no headers, queries and bodies, and so no tokens, keys and values of records. The names of records and zones are logged. Of an error that bunny.net returns, only the status, `error_key` and the name of the field are logged: its text can repeat the request.
- Level `debug` also logs headers, queries and bodies, with the values of records and bunny.net's error texts. Tokens and keys in them are masked: see [API.md](API.md#log-level-management).

**Who changed what** (level `info`): `add record`, `update record`, `delete record`, `create zone`, `update zone`, `delete zone`, `import records`, `enable DNSSEC`, `disable DNSSEC`, `issue certificate`, `trigger DNS scan`, `token created`, `token deleted`, `permission added` and `permission deleted`; `log level changed` is logged at every level. A line means that bunny.net or the database confirmed the change. `record_type` is missing if an admin token deletes a record, or changes it without naming its type. `name` in `add record` is the name in the request; bunny.net can store the record under a slightly different one (see [API.md](API.md#put-dnszonezoneidrecords)). In `update record`, `record_type` and `name` are those that the record has, also if the request has others, because an update cannot change them. For an admin token the proxy only knows those in the request, and `name` is missing if there is none. `delete record` has no `name`. An empty `name` is the zone itself.

**Changes with an unknown result:** if the client disconnects, bunny.net does not answer in time, the connection breaks or bunny.net answers with an error of its own (5xx), with something that the proxy cannot use or with another record, a change may have been made all the same. For records, there is then a line `change not confirmed` (level `WARN`) with `action` and `zone_id`, and with `record_id`, `record_type` and `name` as in the lines above, if they are known. There is none if bunny.net refused the change, or if there was no connection to bunny.net. For other changes of zones, which only admin tokens can make, look for `Request completed` with a `status` of `499` or above. A deleted zone or a switched off DNSSEC can also have another `status`, if the proxy repeated the request after a 5xx: then there is a line `HTTP request failed, retrying` with the same `request_id`. Tokens and permissions are in the proxy's own database: their changes are completed also if the client disconnects, so each one has its own line.

```bash
# Every record that the token acme-client changed, or may have changed
docker logs bunny-api-proxy | jq -c 'select(.token_name=="acme-client" and (.msg | test("^(add|update|delete) record$|^change not confirmed$")))'
# All lines of one request
docker logs bunny-api-proxy | jq -c 'select(.request_id=="0b7e4c1a-5d0f-4f7e-9d0c-6a1c2f3e4d5b")'
```

#### Alerts on the log

Every request that is refused because of its key or its permissions has one line at level `WARN` with a `reason`. The metric `bunny_proxy_auth_failures_total` counts them by the same `reason`:

| `reason` | Meaning | Also in the line |
|----------|---------|------------------|
| `missing` | No key | |
| `invalid` | Unknown or deleted key, or the bunny.net key after the first setup | `token_id` and `token_name` if the token was deleted while its request was running |
| `expired` | The token has expired | `token_id`, `token_name`, `expired_at` |
| `permission_denied` | The token may not do this, or the bunny.net key was used for something other than the first setup | `token_id`, `token_name`; in the DNS API also `action`, `zone_id`, `record_type`, `name` and `fields` where they apply. For the bunny.net key only `master_key` |

All of them have `method`, `path` and `remote_addr`.

```bash
docker logs bunny-api-proxy | jq -c 'select(.reason)'
```

- **Alert on each `permission_denied` and `expired`.** They need a token that exists (or, before the first setup, the bunny.net key): it is configured wrongly, or someone else has it.
- **Alert on the rate of `missing` and `invalid`, not on each line.** Anyone who can reach the proxy can cause them, for example a scanner. Such a request writes at most two short lines at level `info`. Limit the number of requests [in the reverse proxy](#allow-list-and-rate-limiting), and the size of the log [in Docker](https://docs.docker.com/engine/logging/configure/).
- **Look at these lines (`WARN`) if clients get `503`.** They mean that the proxy is too busy, or that someone opens very many connections. See [Which Machine Do You Need?](#which-machine-do-you-need)
  - `no time left: too many requests at the same time`
  - `no time left: too many large answers of bunny.net at the same time`
  - `maximum number of connections reached`
- **Alert on level `ERROR`**: bunny.net or the proxy has a problem, for example `upstream authentication failed` (the bunny.net key is invalid).

## Troubleshooting

### Container Won't Start

**Check state and logs:**
```bash
# Docker, also with Docker Compose
docker ps -a
docker logs bunny-api-proxy

# systemd
sudo systemctl status bunny-api-proxy
sudo journalctl -u bunny-api-proxy -n 100

# Kubernetes
kubectl describe pod -l app=bunny-api-proxy
kubectl logs deployment/bunny-api-proxy
kubectl logs deployment/bunny-api-proxy --previous   # of the container before a restart
```

The image has no shell. To run the health check inside the container: `docker exec bunny-api-proxy /app/bunny-api-proxy health`, or `kubectl exec deployment/bunny-api-proxy -- /app/bunny-api-proxy health`.

**Common issues:**

| Error | Solution |
|-------|----------|
| `BUNNY_API_KEY environment variable is required` | Add `-e BUNNY_API_KEY=...` to docker run with your bunny.net API key |
| `bunny.net key is invalid, expired or deleted` (the proxy runs, but every request to bunny.net fails) | [Replace the key](SECURITY.md#bunnynet-master-api-key-management) |
| `bunny.net key is limited: it cannot list all zones` | Fine if you limited the key to the zones of your tokens and the same line has empty `zones_refused` and `zones_not_found`, and no `zones_not_checked` or `error`. Otherwise check the key's permissions, zones and IP allow-list at bunny.net; see [which key to use](SECURITY.md#bunnynet-master-api-key-management) |
| `address already in use` | Change port or stop the program that uses it: `sudo ss -tlnp \| grep 8080` |
| `permission denied` or `unable to open database file` | The container runs as UID 65532, which must own the data directory; see [Volume Permissions](SECURITY.md#44-container-security) |

### Database Errors

**Check database connectivity:**
```bash
curl http://localhost:8080/ready
```

**If database is locked:** only one proxy may use it. Stop the others.

**If database is corrupted:** [restore a backup](#recovery-procedure). If you have none:
1. Back up `/data/proxy.db`
2. Delete the file (database will be recreated)
3. Restart the container
4. Reconfigure scoped keys

### API Not Accessible

**Check if service is running:**
```bash
docker ps | grep bunny-api-proxy
curl http://localhost:8080/health
```

**If behind reverse proxy:**
- Verify reverse proxy is running
- Check reverse proxy configuration
- View reverse proxy logs
- Ensure correct hostname in requests

**Certificate problems on Kubernetes:**
```bash
kubectl describe certificate bunny-api-proxy-tls
kubectl logs -n cert-manager -l app=cert-manager

# Renew it now (cmctl: https://cert-manager.io/docs/reference/cmctl/)
cmctl renew bunny-api-proxy-tls
```

---

## Related Documentation

- [SECURITY.md](SECURITY.md) — Threat model, authentication, data protection
- [examples/](../examples/README.md) — The example files
- [ARCHITECTURE.md](../ARCHITECTURE.md) — Design decisions and technical architecture

**Key principle**: This proxy runs **behind a reverse proxy**. Rate limiting, TLS, and DDoS protection are infrastructure concerns handled by the reverse proxy, not by this application.

---

## Additional Resources

- [bunny.net API Docs](https://docs.bunny.net/reference/bunnynet-api-overview) - bunny.net API reference
- [GitHub Repository](https://github.com/sipico/bunny-api-proxy) - Source code and issues
- [Docker Documentation](https://docs.docker.com/) - Docker concepts and best practices

## Support

For issues or questions:
1. Check the [GitHub Issues](https://github.com/sipico/bunny-api-proxy/issues)
2. Review logs: `docker logs bunny-api-proxy` or `docker compose logs -f`
3. Test endpoints: `curl http://localhost:8080/health`
4. Open a new issue with reproduction steps
