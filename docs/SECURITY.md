# Security Guide: Bunny API Proxy

This document provides comprehensive security documentation for the Bunny API Proxy, including threat models, authentication mechanisms, data protection strategies, and deployment best practices.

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

**Key assumption**: Infrastructure concerns (TLS, rate limiting, DDoS) are handled by the reverse proxy layer, not by this application. The proxy handles application logic: authentication, authorization, and API proxying. It also has [limits that protect its own memory](#too-many-large-or-slow-requests), but they do not replace a reverse proxy.

---

## 1. Security Model Overview

The Bunny API Proxy implements a **two-tier authentication architecture** designed to protect both administrative access and API key usage:

### Authentication Tiers

| Tier | Users | Purpose | Auth Method |
|------|-------|---------|-------------|
| **Admin** | Humans, automation | Manage proxy configuration | AccessKey tokens (admin tokens) |
| **Scoped Proxy Keys** | API clients (ACME, etc.) | Limited access to bunny.net API | AccessKey tokens with explicit permissions |

### Principle of Least Privilege

The proxy enforces **allowlist-based permissions** (deny by default):

- **bunny.net API Key**: Held in memory, used only by the proxy; can itself be [limited to DNS](#bunnynet-master-api-key-management)
- **Scoped Keys**: Limited to specific zones and actions
- **No Wildcards**: All permissions must explicitly name zone IDs
- **Granular Actions**: Can restrict to `add_record`, `update_record` and `delete_record`. Reading cannot be restricted this way: `list_zones`, `get_zone` and `list_records` exist too, but also without them a token sees its zones, and in them the records of its types and names (see [API.md](API.md#authorization))
- **Record Type Filtering**: Can limit record types (e.g., only `TXT` for ACME)
- **Record Name Filtering**: Can limit record names (e.g., only `_acme-challenge`), see [API.md](API.md#record-names)

Example of a token with one permission, as `GET /admin/api/whoami` shows it:
```json
{
  "token_id": 2,
  "name": "ACME Validator",
  "is_admin": false,
  "is_master_key": false,
  "permissions": [
    {
      "id": 1,
      "zone_id": 12345,
      "allowed_actions": ["list_records", "add_record", "delete_record"],
      "record_types": ["TXT"],
      "record_names": ["_acme-challenge", "_acme-challenge.*"]
    }
  ]
}
```

---

## 2. Authentication Methods

### 2.1 Bootstrap Authentication

**Flow**: bunny.net Master API Key → Create First Admin Token

#### Bootstrap Mechanism
- **Endpoint**: `POST /admin/api/tokens` with `is_admin: true`
- **Input**: bunny.net master API key in `AccessKey` header
- **Validation**: The proxy compares the SHA-256 of the key with the SHA-256 of `BUNNY_API_KEY`, computed in memory at startup (constant-time comparison)
- **Availability**: Master key authentication only works when no admin tokens exist, and only for this endpoint and `GET /admin/api/whoami`. All other routes refuse the key with `403` and say how to create the first admin token, also routes that are added to the proxy later. This is defense in depth, not a fix for a known leak: whoever has the key can use bunny.net directly
- **Prevention**: Once an admin token exists, master key is locked out

**Security notes**:
- Bootstrap requires the bunny.net master API key
- The master key is never written to the database; it only comes from the `BUNNY_API_KEY` environment variable
- Once an admin token exists, master key returns 401 Unauthorized, identical to any invalid key, and every request performs the same checks, so the master key cannot be identified by response or timing (CWE-208)

### 2.2 Admin API Authentication

**Flow**: AccessKey Token → Hash Validation → Request Processing

#### AccessKey Token Authentication
- **Endpoint**: Any `/admin/api/*` endpoint
- **Header format**: `AccessKey: <token>`
- **Token validation**:
  1. Token is hashed with SHA-256
  2. Hash is compared against stored admin token hashes in database
  3. If match found, token info is attached to request context

#### Token Management
- **Creation**: Via Admin API (admin generates new token, receives once)
- **Storage**: SHA-256 hash in database (plaintext never stored)
- **Expiry**: Scoped tokens can get an optional `expires_at`; after it they are rejected with `401 Token expired`. Admin tokens do not expire (an expired last admin token would lock everyone out); revoke them by deleting them via the API
- **Audit trail**: The log has the ID and name of the token for every request it makes (see [Audit Trail](#83-audit-trail))

**Security notes**:
- Token hashes cannot be reversed (SHA-256 is one-way)
- Requests with a missing, invalid or expired token are logged with the remote address
- Each API endpoint checks token before processing
- Before a change is made, the token is checked again, because a request can run for up to 30 seconds. If the token was deleted or has expired in the meantime, or a scoped token no longer has the permission, the change is not sent. Only a delete that the proxy repeated after a 5xx may have been made, the first time. A read that is already running, and a change that was already sent to bunny.net, are completed

### 2.3 Proxy API (Scoped Keys)

**Flow**: AccessKey Token → Key Validation → Permission Check → Proxying

#### Key Validation
- **Header format**: `AccessKey: <scoped-key>`
- **Validation process**:
  1. Extract key from `AccessKey` header
  2. Hash the key with SHA-256
  3. Look up the hash in the `tokens` table (unique index on `key_hash`, a single indexed query, no iteration over keys)
  4. If found, attach the token and its permissions to the request context

#### Permission Checking
The proxy validates each request against the key's permissions:

```
For each request:
  1. Parse action (list_zones, get_zone, list_records, add_record, update_record, delete_record)
  2. Extract zone_id (if applicable)
  3. Check if key has permission for this zone
  4. Check if action is in allowed_actions for that zone
  5. For add_record and update_record: check if the record type is in record_types, and
     the name in record_names, if the permission has them. A name that bunny.net could
     store as another one (such as one with the zone in it) is not allowed
  6. For update_record and delete_record: check the type and name of the existing record
     too (if one is not allowed: the same 404 as for a record that does not exist)
  7. For add_record and update_record: check that the body sets or changes no
     admin-only field (such as PullZoneId, see API.md). In an update, ScriptId and
     EnviromentalVariables are always refused, already before step 6
  8. Deny if any check fails
```

Some record types reach beyond the record itself: for a `Redirect` record, bunny.net creates a pull zone in your account. Give a scoped token the types `Redirect`, `PullZone` and `Script` only on purpose.

Six limits of these checks:
- **Changes at the same moment.** The proxy reads a record and then sends the change, and the API of bunny.net cannot make a change depend on what was read. If an admin updates the same record in between, the later update wins. The token still cannot reach a record with another type or name this way: an update at bunny.net changes neither of them (measured), and a record that is deleted and added again has another ID.
- **A token can see that something in its zone changed**, also in records that are hidden from it: `DateModified` of the zone is visible. It does not say what changed.
- **A list of records does not name its zone.** The proxy checks that a zone in an answer of bunny.net is the one that was asked for. The answer to `GET /dnszone/{id}/records` does not say which zone the records belong to, so the proxy cannot check it there. The limits to types and names still apply. This is not a known leak: bunny.net has never been seen to answer with another zone.
- **A token can notice that a name is in use.** bunny.net refuses a `CNAME` record next to a record of another type with the same name, and the reverse, except for the zone itself. It says only "The record with the same name already exists". A token that may add records can learn this way that a hidden record has that name, but not its value. If the token added another type than `CNAME`, it also knows that the hidden record is a `CNAME`. With `record_names`, it can only notice this for the names that it may use.
- **`A` and `AAAA` records with the same name share one TTL.** This is how bunny.net works (measured). A token that may update only one of the two types also changes the TTL of the other type, for records with the same name. If it adds a record and the answer has another TTL than it sent, without a record of its own with that name, it knows that there is a hidden one, and its TTL. It can neither see nor change the value. To prevent this, limit the token to [names](API.md#record-names) that have no record of the other type. `TXT` records have their own TTL, so a token for ACME challenges is not affected.
- **Error messages of bunny.net are passed on**, also to scoped tokens, if the status is 4xx: they explain what is wrong with the request. The proxy only removes its own bunny.net key from them. It gives its own text instead for a `404`, if bunny.net sends no message, if it refuses that key and if it limits the number of requests, see [API.md](API.md#upstream-api-errors).

#### Token Hashing
- **Algorithm**: SHA-256, the same as for admin tokens (see [3.3](#33-hashing-strategies))
- **Storage**: Only the hash is stored; it has a unique index for fast lookup
- **Brute-force resistance**: Comes from token entropy (256 bits), not from hash cost

**Security notes**:
- No reversible key transformation allows key recovery
- Requests with a missing, invalid or expired key are logged with the remote address

---

## 3. Data Protection

### 3.1 Stored Secrets

The proxy stores secrets with one-way hashing for security:

| Secret | Storage | Protection | Recovery |
|--------|---------|-----------|----------|
| **Master bunny.net API key** | `BUNNY_API_KEY` environment variable, held in memory (needed for upstream bunny.net calls). Never written to the database | SHA-256 hash computed in memory for the bootstrap comparison | Get it from the bunny.net dashboard |
| **Scoped proxy keys** | SQLite `tokens` table (`is_admin = 0`) | SHA-256 hashed | Cannot be recovered; key must be rotated via API |
| **Admin API tokens** | SQLite `tokens` table (`is_admin = 1`) | SHA-256 hashed | Cannot be recovered; token must be recreated via API |

### 3.2 Master API Key Storage

The master bunny.net API key is provided through the `BUNNY_API_KEY` environment variable and held in memory, because the proxy uses it for every upstream call to bunny.net. It is never written to the database. For bootstrap validation the proxy compares a SHA-256 hash of the provided key, computed in memory, against a hash of `BUNNY_API_KEY`.

#### Hash-Based Storage

- **Algorithm**: SHA-256 (one-way hash)
- **Purpose**: Validate the master key during bootstrap
- **Security**: The original key cannot be recovered from the hash
- **Note**: The proxy never writes the master key, or its hash, to the database

#### Key Recovery

The master key is not in the database:

1. **Lost bunny.net Master Key**: Create a new one at bunny.net and [replace it](#bunnynet-master-api-key-management)
   - All scoped keys and admin tokens remain functional
   - Bootstrap endpoint becomes available if no admin tokens exist

2. **Compromised Database**: Attacker cannot recover the master key
   - Neither the master key nor its hash is in the database
   - All tokens (admin and scoped) are SHA-256 hashed and cannot be recovered

### 3.3 Hashing Strategies

#### SHA-256 for All Tokens (Admin and Scoped)

All tokens, admin and scoped, are stored the same way: as a SHA-256 hash.

**Why SHA-256 and not a slow password hash?**
- Tokens are generated by the proxy with `crypto/rand`: 32 random bytes (256 bits), encoded as 64 hex characters. They are not user-chosen passwords.
- Brute-force resistance comes from that entropy, not from a slow hash. Guessing a 256-bit value is infeasible even with a fast hash, so the deliberate cost of a slow password-hashing algorithm would only add latency to every request.
- A deterministic hash allows a single indexed lookup (`key_hash` has a unique index), instead of comparing the provided key against every stored hash.

**Token Hashing Flow** (`internal/admin/api.go`, `internal/auth`):
```go
// Token creation:
plainToken, err := generateRandomKey(64) // 64 hex chars = 32 bytes = 256 bits from crypto/rand
keyHash := auth.HashToken(plainToken)    // hex(SHA-256(token))
// Store keyHash in the tokens table; plainToken is returned to the caller once

// Token validation:
keyHash := auth.HashToken(providedToken)
token, err := store.GetTokenByHash(ctx, keyHash) // single indexed lookup
```

#### SHA-256 for the Master Key

The master key comparison hashes the provided key with SHA-256 and compares it against the hash of `BUNNY_API_KEY` with `crypto/subtle.ConstantTimeCompare`. Every request performs the same checks whether or not the key is the master key (see section 2.1).

---

## 4. Best Practices

### 4.1 Deployment Security

#### Network Layer (Mandatory)

1. **Always Use HTTPS/TLS**
   - Never expose port 8080 directly to the internet
   - Run behind a reverse proxy (Traefik, nginx, Caddy, Cloudflare Tunnel)
   - Reverse proxy handles TLS termination
   - The proxy itself only speaks HTTP

   ```bash
   # Example: behind a reverse proxy on the same machine. It handles TLS on 443
   # and forwards to port 8080, which other machines cannot reach.
   docker run -p 127.0.0.1:8080:8080 bunny-api-proxy
   ```

2. **Network Isolation**
   - Restrict direct access to port 8080 using firewall rules
   - Only expose via reverse proxy port
   - Consider using private networks/VPCs in production

3. **DDoS & Rate Limiting**
   - Use reverse proxy or CDN (Cloudflare) for DDoS protection
   - Limit `/admin` to your own addresses and set rate limits in the reverse proxy: [working examples](DEPLOYMENT.md#allow-list-and-rate-limiting)
   - Also stop clients that open many connections or send slowly: [what only the reverse proxy can do](#ddos-attacks--rate-limiting)
   - Give the container a memory limit, and set `GOMEMLIMIT` with it. Without `GOMEMLIMIT` or `MAX_CONNECTIONS`, the proxy does not [limit its connections](#too-many-large-or-slow-requests)
   - Monitor for suspicious auth attempts

#### Environment Configuration

1. **bunny.net Master API Key**
   - **Use**: For every request to bunny.net, and once to create the first admin token
   - **Permissions**: Use a scoped bunny.net key with only `DnsZone` permissions (see [Master API Key Management](#bunnynet-master-api-key-management))
   - **Storage**: Keep in password manager, never commit to git

2. **Admin Tokens**
   - **Creation**: Via bootstrap or Admin API
   - **Storage**: Store securely after creation (shown only once)
   - **Rotation**: Create new tokens periodically and delete old ones

3. **Log Level**
   - **Default**: `info` (recommended for production)
   - **Options**: `debug`, `info`, `warn`, `error`
   - **Never use `debug` in production**: Logs the headers and bodies of requests, with the values of records
   - `warn` and `error` leave out who changed what
   - **Runtime change**: Via `/admin/api/loglevel` endpoint

### 4.2 Key Management

#### Creating Scoped Keys

1. **Principle of Least Privilege**
   - Create separate keys for each use case
   - Use descriptive names (e.g., "acme-letsencrypt", "backup-zone-123")
   - Document which service/client uses each key

2. **Permission Granularity**
   - **Zone restriction**: Limit to specific zone IDs only
   - **Action restriction**: Only grant needed actions
   - **Record type restriction**: Limit to necessary types
   - **Record name restriction**: Limit to necessary names. Without it, a token for ACME challenges can also change the SPF, DKIM and DMARC records of the zone

   The body of [`POST /admin/api/tokens`](API.md#post-adminapitokens) for such a key:

   ```json
   {
     "name": "ACME DNS Validator",
     "is_admin": false,
     "zones": [12345],
     "actions": ["list_records", "add_record", "delete_record"],
     "record_types": ["TXT"],
     "record_names": ["_acme-challenge", "_acme-challenge.*"]
   }
   ```

3. **Key Rotation Schedule**
   - Rotate quarterly or annually
   - Faster rotation for development/CI keys
   - Document last rotation date in key name

4. **Key Revocation**
   - Delete via Admin API immediately if leaked
   - Check what the token did: select the log lines with its `token_name`
   - After a leaked admin token, look for tokens (`GET /admin/api/tokens`) and permissions (`GET /admin/api/tokens/{id}`) that you did not create. In the log they are `token created` and `permission added`
   - Regenerate in consuming application

#### Admin Token Management

1. **One Token Per Service**
   - Separate tokens for CI/CD, monitoring, backup scripts
   - Makes revocation surgical (don't break all automation)

2. **Token Naming Convention**
   - Name should indicate purpose: `ci-cd-github-actions`, `monitoring-prometheus`
   - Helps identify which service's token was compromised

3. **Regular Audit**
   - Review active tokens monthly via Admin API
   - Delete unused tokens
   - Check the log for denied requests (`reason` is `permission_denied`) and unexpected changes

### 4.3 Operational Security

#### Database Backups

1. **Backup Strategy**
   - Make backups with `bunny-api-proxy backup <file>` (consistent while the proxy runs; a plain copy of `proxy.db` can miss recent writes, see `docs/DEPLOYMENT.md`) and store them securely (S3, Vault, encrypted drive)
   - Backups contain token hashes and permissions, not the master key. The proxy also writes `proxy.db.v<version>-backup-*` files next to the database before schema migrations; treat them like the database
   - Backup frequency: At least weekly
   - Test restore process quarterly

2. **Encrypted Backups**
   - Never store backups unencrypted
   - Use encryption at rest (S3 server-side, encrypted drive, etc.)
   - Consider encrypting backups before backup storage

3. **Backup Access Control**
   - Limit who can access backup files
   - Use separate credentials/IAM roles
   - Monitor backup access logs

#### bunny.net Master API Key Management

The "master key" is the bunny.net API key in `BUNNY_API_KEY`. The proxy uses it for **every** request to bunny.net and, once, to create the first admin token. It is read at startup and kept in memory only; neither the key nor a hash of it is stored.

1. **Which key to use**

   Use a [scoped bunny.net API key](https://bunny.net/docs/account/scoped-api-keys) with only DNS permissions instead of your account key. Someone who gets hold of the proxy can then change your DNS, but not the rest of your account. Which permissions it needs:

   | bunny.net key | Admin tokens can | Scoped tokens can |
   |---|---|---|
   | `DnsZone.Update` | Do everything except create zones, delete zones and read statistics | Do everything they were granted |
   | `DnsZone.Read` only | Only read, without statistics | Only read |
   | plus `DnsZone.Create`, `DnsZone.Delete` or `DnsZone.Statistics` | Also create zones, delete zones or read statistics | No difference |
   | Limited to selected zones | Use those zones by ID, and scan their domains. Not list or create zones, or check the availability of a domain | Do everything they were granted in those zones, also list them |

   So use `DnsZone.Update` for ACME and other record changes, and `DnsZone.Read` for read-only use. bunny.net accepts `DnsZone.Update` wherever it accepts `DnsZone.Read`: having both does nothing extra, but is harmless.

   These permissions are checked against the real bunny.net API: the end-to-end tests run with a DNS-only key, and a weekly check tries every combination.

   - Add no other products, and do not choose "Grant all permissions and resources".
   - **Selected zones:** you can limit the key to the zones of your scoped tokens. That is the safest choice: these tokens and the certbot hook work as with a key for all zones. But bunny.net does not let such a key list or create zones or check the availability of a domain, so admin tokens get `502` for that (requests for its zones by ID work), and the proxy logs a warning at startup. A zone of a scoped token that the key does not cover is missing from that token's list, with a warning in the log. **A zone that you make later is not covered** by such a key: create a new key that includes it.
   - **Expiry:** bunny.net keys cannot be edited. If you set an expiry date, plan the replacement before it; after it every request to bunny.net fails.
   - **IP allow-list:** this is optional. The address to allow is the one the proxy uses for outgoing connections, not the address of your ACME client.
   - The proxy cannot read the permissions of its key. At startup it lists zones once and logs the result (`bunny.net key works`, or an error or warning). If the key may not list zones, the proxy reads the zones of your tokens by ID (at most 20) and logs `bunny.net key is limited`, with `zones_ok`, `zones_refused` (tokens for these zones do not work with this key) and `zones_not_found` (bunny.net has no such zones). It also has bunny.net's `error_key`: a refusal of the key itself has the error key `scopedApiKey.forbidden`; anything else can come from a gateway. It only reads: whether changes work was not checked.
   - When you create a token or add a permission, the answer has a warning for a zone that the key cannot reach or that does not exist.
   - A permission that is missing for another endpoint shows up as `502 Bad Gateway` when it is used. The log line `bunny.net refused the proxy's API key` has the zone and the permissions of which the key needs one (`needs_any_of`). An admin token gets the same information in the answer. A scoped token does not: it only learns that the proxy's key is the problem.

2. **Storage**
   - Store in password manager or secrets management system
   - Never hardcode in configuration files or Docker images
   - Never commit to version control

3. **Replacing the key**

   It makes no difference whether the old and new key are account keys or scoped keys:

   1. Create the new key at bunny.net.
   2. Change `BUNNY_API_KEY`.
   3. Restart the proxy. In Docker, recreate the container: `docker restart` keeps the old value.
   4. Check the log for the line about the bunny.net key.
   5. Delete the old key at bunny.net.

   What to expect:
   - Admin tokens and scoped tokens keep working, with the same permissions.
   - The proxy does not accept the old or the new bunny.net key from clients: bootstrap stays locked while an admin token exists. If there is no admin token yet, only the new key can create the first one.
   - If the new key has fewer permissions or zones, requests that need the missing ones get `502 Bad Gateway`; the others work. The proxy does not change or limit your tokens because of its key.
   - **A key of a different bunny.net account:** scoped tokens refer to zone IDs, and that account does not have those zones. Create new scoped tokens.

#### Monitoring & Logging

1. **Log Aggregation**
   - Send logs to centralized system (ELK, Splunk, CloudWatch)
   - Use JSON format for parsing
   - Never pipe to insecure channels

2. **Log Analysis**
   - **Alert on**: Failed authentication, denied requests, errors: see [Alerts on the log](DEPLOYMENT.md#alerts-on-the-log)
   - **Investigate**: Unusual access patterns or high error rates

3. **What Gets Logged**
   - ✅ Every request: method, path, status, remote address, and the ID and name of its token
   - ✅ Failed authentication, with the reason: missing, invalid or expired
   - ✅ Denied requests, with the token and, in the DNS API, the action, zone and record type
   - ✅ Every change of a record, token or permission, with the token that made it. If bunny.net did not confirm the change of a record, a line `change not confirmed` says who tried what
   - ✅ Every other change of a zone, including imports, that bunny.net confirmed, with the token that made it. For one that was not confirmed, there is only the line about the request: token, method, path and status
   - ✅ Errors of the proxy and of bunny.net
   - ❌ Tokens and keys, not even in part (but do not put one into the path of a URL: paths are logged)
   - ❌ Values of records, headers, queries, bodies and bunny.net's error texts (only at level `debug`, and only of requests with a valid token)

   The remote address is the one of the connection. Behind a reverse proxy, that is always the reverse proxy: look up the client in its log.

4. **Log Levels**
   ```
   ERROR  → Failures of the proxy or of bunny.net
   WARN   → Failed authentication, denied requests, configuration problems
   INFO   → Every request, and who changed what (default; needed as audit trail)
   DEBUG  → Headers and bodies of requests with a valid token (troubleshooting only)
   ```

### 4.4 Container Security

#### Docker Image

1. **Base Image**
   - Uses Google's Distroless static:nonroot image (~2-5MB)
   - No shell, package manager, or unnecessary binaries
   - Reduced attack surface and fewer CVE alerts
   - [Verify that the image was built by this repository](DEPLOYMENT.md#verify-where-a-download-came-from) before you deploy it

2. **Multi-stage Build**
   - Reduces final image size
   - No Go compiler or build tools in runtime image
   - Source code not included in final image

3. **Volume Mounts**
   ```bash
   docker run \
     -v bunny-api-proxy-data:/data \
     bunny-api-proxy
   ```
   - Mounts SQLite database to persistent volume
   - Survives container restarts
   - Can be backed up independently

4. **Volume Permissions**
   - The SQLite database contains token hashes: restrict access to it
   - The container runs as the distroless `nonroot` user (UID/GID 65532), which must own the data directory
   - **Bind mounts:** `chown 65532:65532` and `chmod 700` the host directory before the first start
   - **Docker-managed volumes:** nothing to do; Docker gives a new volume to this user. With an image up to release 2026.11.1 it belongs to root: give it to UID 65532 once, for example `docker run --rm -v <volume>:/data alpine chown 65532:65532 /data`
   - **Another user (`--user`):** Docker also gives an empty volume that you prepared yourself to UID 65532. Prevent that with `-v <volume>:/data:nocopy`. This is also needed for root without capabilities (`--user 0 --cap-drop ALL`). If the proxy already failed on that volume, the owner has changed: set it again, or start with a new volume
   - **tmpfs:** name the owner, `--tmpfs /data:uid=65532,mode=700` (with `--user`, that user's UID). A plain `--tmpfs /data` or `--mount type=tmpfs` takes over mode 700 from the image but belongs to root, so the proxy cannot start. All tokens are gone when the container stops
   - Never share the database volume between multiple containers
   - See the comments in `docker-compose.yml` for both setups

#### Container Orchestration (Kubernetes)

1. **Secrets**
   ```yaml
   apiVersion: v1
   kind: Secret
   metadata:
     name: bunny-proxy-secrets
   type: Opaque
   stringData:
     bunny-api-key: your-bunny-net-master-api-key
   ```

2. **Environment Variables**
   ```yaml
   env:
   - name: BUNNY_API_KEY
     valueFrom:
       secretKeyRef:
         name: bunny-proxy-secrets
         key: bunny-api-key
   ```

3. **Network Policy**
   - Only expose via ingress (TLS termination)
   - Block direct port 8080 access
   - Limit outbound (only to bunny.net API)

4. **Resource Limits**
   ```yaml
   resources:
     limits:
       memory: "256Mi"
       cpu: "500m"
     requests:
       memory: "128Mi"
       cpu: "100m"
   ```

   With a memory limit, also set `GOGC` and `GOMEMLIMIT`, and with less than one core `GOMAXPROCS=1`: see [Which Machine Do You Need?](DEPLOYMENT.md#which-machine-do-you-need)

---

## 5. Threat Model

### 5.1 Threats Mitigated by the Proxy

#### Unauthorized Access to Master Key

**Threat**: Client application leaked or compromised, exposing master API key

**Mitigation**:
- Master key never given to clients
- Only scoped tokens with minimal permissions are distributed
- Scoped tokens can be revoked without affecting other clients
- Master key is provided via `BUNNY_API_KEY` environment variable (not stored in database)

#### Accidental Overprivileged Keys

**Threat**: API key grants more access than needed (lateral movement)

**Mitigation**:
- Allowlist-based permissions (deny by default)
- Each key restricted to specific zones
- Each zone permission restricted to specific actions and record types, and optionally to record names
- No wildcard permissions for zones, actions or types. A list of record names can end a name with `.*`; there are no other patterns

#### Key Exposure in Logs/Configs

**Threat**: API keys accidentally logged or committed to version control

**Mitigation**:
- The proxy does not log the keys and tokens that it gets as keys, not even in part (only the ID and name of a token). A key that a client pastes into the path of a URL is logged with the path
- Only shown once to user during creation
- Cannot be recovered from database (SHA-256 hashed)
- If exposed, revoke immediately via the Admin API (`DELETE /admin/api/tokens/{id}`)

#### Timing Attacks on Key Comparison

**Threat**: Attacker measures response time to guess key byte-by-byte

**Mitigation**:
- Master key: SHA-256 hash compared with `crypto/subtle.ConstantTimeCompare`; every request performs the same checks, so the master key cannot be identified by timing (CWE-208)
- Admin and scoped tokens: the SHA-256 hash of the provided key is looked up through the database index. An attacker never compares secret bytes directly, so there is no byte-by-byte timing signal

#### Timing Attacks on Hidden Records

**Threat**: A scoped token measures response times to find out about records that it may not see

**Mitigation**:
- The names, values and types of hidden records: the proxy does not send the `search` text of a scoped token to bunny.net, and a `type` only if the token may see all records of that type. For a token with only one type, the proxy always asks for that type. So the answer takes the same time whether a hidden record matches or not
- **Not hidden**: roughly how many records a zone has, and for a token with only one record type, how many of that type. bunny.net always sends a whole zone, also when the proxy only needs it to check a permission, and that takes longer for a large zone. Use a separate zone if this matters

#### SQL Injection

**Threat**: Malicious input in zone IDs or key names could alter database queries

**Mitigation**:
- All database queries use parameterized queries (?)
- No string concatenation in SQL
- SQLite driver enforces parameter binding
- Foreign key constraints enabled (protects referential integrity)

#### Admin Token Theft

**Threat**: Attacker steals admin token

**Mitigation**:
- Tokens are shown only once during creation
- Store tokens securely (password manager, secrets management)
- Use separate tokens per service for surgical revocation
- Regular token rotation

#### Unauthorized Zone Access via Missing Auth

**Threat**: API client makes request without API key or with invalid key

**Mitigation**:
- Middleware enforces AccessKey requirement
- All requests validated before reaching handlers
- Requests with a missing, invalid or expired key are logged with the remote address

#### Too Many, Large or Slow Requests

**Threat**: Clients send so many, such large or such slow requests that the proxy runs out of memory and is stopped

**Mitigation**: the proxy limits what it keeps in memory. This is extra safety that keeps the proxy running; it does not replace [what the reverse proxy must do](#ddos-attacks--rate-limiting).

| What | Limit | Above it |
|------|-------|----------|
| Body of a request | 64 KiB for a scoped token, 1 MiB for an admin token. Without a valid key, the proxy keeps at most the first 4 KB in memory | `413`, or `401` without a valid key |
| URL and headers of a request, together | About 32 KB | `431` |
| Time to send a request | 15 seconds. For a body above 4 KB in the DNS API, 15 seconds from the moment that the proxy starts to read it | An error (`400`, or `401` without a valid key) or no answer, and the connection is closed |
| Time for the whole request | 30 seconds, with all calls to bunny.net | `503` or `504`, see [API.md](API.md#503-or-504) |
| Connection without a request | 60 seconds after the last answer, 15 seconds for a new connection | It is closed |
| Requests of the DNS API at the same time | 256, or fewer with a low `GOMEMLIMIT` | The others wait for their turn |
| Bodies above 4 KB in the DNS API at the same time | 64 | The others wait |
| Large answers of bunny.net at the same time | Depends on `GOMEMLIMIT`, see [API.md](API.md#too-many-requests-at-the-same-time) | The others wait. A single answer above 32 MiB gives `502` |
| Connections | `GOMEMLIMIT` divided by 100 KB, or `MAX_CONNECTIONS` | The one that has waited longest for a request is closed. If all are busy, new ones get `503`; `/health` and `/ready` still work |

**Without `GOMEMLIMIT` and `MAX_CONNECTIONS`, there is no maximum number of connections.** The example files set `GOMEMLIMIT`; a plain `docker run`, as in the Quick Start, does not. See [Memory](DEPLOYMENT.md#memory).

### 5.2 Out-of-Scope Threats (User's Responsibility)

#### TLS/HTTPS Implementation

**Threat**: Man-in-the-middle attacks due to unencrypted communication

**Mitigation** (user's responsibility):
- Deploy behind reverse proxy with TLS termination
- Never expose port 8080 directly to internet
- Use valid HTTPS certificates (Let's Encrypt, commercial, etc.)
- Proxy example: `nginx`, `Traefik`, `Cloudflare Tunnel`

#### DDoS Attacks & Rate Limiting

**Threat**: High-volume traffic, many or slow connections, or brute-force attacks on authentication

**Mitigation** (user's responsibility):
- Deploy behind a reverse proxy with rate limiting enabled (see [DEPLOYMENT.md](DEPLOYMENT.md#allow-list-and-rate-limiting))
- Apply recommended limits: 10 req/s on `/admin/api/*`, 50 req/s on `/dnszone/*`
- Limit how many requests one address can have at the same time, and how long a client may take to send one (see below)
- Use a CDN or WAF for additional DDoS protection if needed
- Never expose port 8080 directly to the internet, so that nobody can go around the reverse proxy

**What the proxy cannot stop itself:** its [own limits](#too-many-large-or-slow-requests) keep it running, but are for all clients together. Someone who keeps opening connections and sends slowly can take all places, also without a key, and others then get `503`. The proxy cannot tell who does that: behind a reverse proxy, all connections come from the same address. So the reverse proxy has to do it:

| What | nginx | Traefik |
|------|-------|---------|
| Requests per second and address | [`limit_req`](https://nginx.org/en/docs/http/ngx_http_limit_req_module.html), in our example | [`rateLimit`](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/ratelimit/), in our examples |
| Requests at the same time per address | [`limit_conn`](https://nginx.org/en/docs/http/ngx_http_limit_conn_module.html) with `$binary_remote_addr` as the key, **not** in our example | [`inFlightReq`](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/inflightreq/), **not** in our examples. Set its `sourceCriterion.ipStrategy` too: without it, Traefik counts all clients together, and one of them can lock out the others |
| Clients that send slowly | nginx reads the whole request before it passes it on (`proxy_request_buffering`, on by default), so they do not reach the proxy. [`client_header_timeout` and `client_body_timeout`](https://nginx.org/en/docs/http/ngx_http_core_module.html#client_header_timeout) limit the time for all headers, and the time between two parts of the body | Traefik waits for the headers, but passes a body on while it comes in. [`readTimeout`](https://doc.traefik.io/traefik/reference/install-configuration/entrypoints/) of the entry point limits the time (60 seconds by default in version 3) |

These limits count requests, not connections on which not all headers have come in yet. For those, use the timeouts, a firewall, or a CDN. If many clients share one address, for example in an office, do not set the limits per address too low.

Rate limiting is implemented at the reverse proxy layer, not in the application, because it is an infrastructure concern that is best handled by battle-tested reverse proxy tooling.

#### Physical/Infrastructure Security

**Threat**: Physical access to server or storage

**Mitigation** (user's responsibility):
- Deploy in secure data center
- Use managed services (cloud provider responsibility)
- Encrypt drives at rest
- Limit physical access

#### Compromised bunny.net Master API Key

**Threat**: Attacker obtains the bunny.net master API key

**Mitigation** (user's responsibility):
- Store the master key securely in a password manager
- Give the proxy a scoped bunny.net key with only `DnsZone` permissions, so that a leaked key exposes DNS only
- [Replace the key](#bunnynet-master-api-key-management) if compromise is suspected

#### Compromised Reverse Proxy

**Threat**: If reverse proxy is compromised, attacker can intercept traffic

**Mitigation** (user's responsibility):
- Use reputable reverse proxy software
- Keep reverse proxy updated
- Monitor reverse proxy logs
- Use separate credentials for reverse proxy access

---

## 6. Security Headers

The Bunny API Proxy sets security-focused HTTP headers on every response, including errors (`internal/middleware/security_headers.go`):

```http
X-Content-Type-Options: nosniff
X-Frame-Options: DENY
Cache-Control: no-store
```

- `nosniff` prevents MIME type sniffing
- `DENY` prevents responses from being framed (clickjacking)
- `no-store` keeps API responses, which can contain tokens or zone data, out of caches

JSON responses also carry `Content-Type: application/json`.

### Recommended Reverse Proxy Headers

The proxy runs behind a reverse proxy. Repeating the headers above there is harmless; the reverse proxy should additionally set the transport and browser hardening headers the application cannot know about, such as HSTS:

```http
Strict-Transport-Security: max-age=31536000; includeSubDomains
X-Content-Type-Options: nosniff
X-Frame-Options: DENY
X-XSS-Protection: 1; mode=block
Referrer-Policy: no-referrer
Content-Security-Policy: default-src 'self'
```

Example nginx configuration:
```nginx
location / {
  add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;
  add_header X-Content-Type-Options "nosniff" always;
  add_header X-Frame-Options "DENY" always;
  add_header X-XSS-Protection "1; mode=block" always;
  add_header Referrer-Policy "no-referrer" always;
  proxy_pass http://bunny-proxy:8080;
}
```

---

## 7. Vulnerability Reporting

Report vulnerabilities privately, not in a public issue. The [security policy](../.github/SECURITY.md) says how to do that, which versions get fixes and what to expect.

---

## 8. Compliance Considerations

### 8.1 AGPL v3 License

The Bunny API Proxy is licensed under AGPL v3, which has security implications:

- **Source code**: Must be made available to users
- **Network use**: If you modify and use over network, you must provide source
- **Derivative works**: Any modifications must also be AGPL

**Security implication**: Be aware of license obligations when deploying modified versions.

### 8.2 Data Handled

The proxy does **not store** personally identifiable information (PII):

- ✅ No user data (emails, names, IP addresses, etc.)
- ✅ No DNS records in the database, only hashes of tokens, their names and their permissions
- ✅ No values of records in the log, unless its level is `debug`

**Privacy implications**:
- No GDPR/CCPA restrictions on data storage (no PII stored)
- Logs contain IP addresses and the names of zones and records; implement log retention policies
- Logs should be treated as sensitive (may leak usage patterns)

### 8.3 Audit Trail

The proxy provides audit capability via structured logs:

**What's logged** at level `info`, see [What Gets Logged](#monitoring--logging) and the [format of the lines](DEPLOYMENT.md#logging-best-practices):
- Every request, with the ID and name of its token and the remote address
- Failed authentication and denied requests, with the reason
- Changes of zones and records, with the token, the zone and record ID and the record type
- Changes of tokens and permissions, with the token that made them

All lines of one request have the same `request_id`, which is also in the `X-Request-ID` header of the answer.

**Audit strategy**:
1. Send logs to centralized system with tamper protection
2. Set log retention policy (minimum 90 days for audit)
3. Review logs regularly for anomalies
4. Archive logs for compliance (if required)

**Log format**: JSON (structured, parseable by SIEM systems)

---

## 9. Security Checklist

Use this checklist when deploying Bunny API Proxy to production:

### Pre-Deployment

- [ ] Create a scoped bunny.net API key with only `DnsZone` permissions (see [Master API Key Management](#bunnynet-master-api-key-management))
- [ ] Plan database backup strategy
- [ ] Set up reverse proxy with TLS termination, rate limits, and limits to [slow and simultaneous requests](#ddos-attacks--rate-limiting)
- [ ] Set a memory limit for the container, with `GOMEMLIMIT` (see [Which Machine Do You Need?](DEPLOYMENT.md#which-machine-do-you-need))
- [ ] Configure firewall rules (block direct port 8080 access)

### Deployment

- [ ] Deploy with reverse proxy in front
- [ ] Verify HTTPS/TLS is working
- [ ] Bootstrap: Create first admin token using bunny.net master key
- [ ] Store admin token securely (password manager, secrets management)
- [ ] Create first scoped key with minimal permissions
- [ ] Test API access with scoped key
- [ ] Configure log aggregation
- [ ] Set up monitoring/alerting for auth failures
- [ ] Document key rotation procedure
- [ ] Document disaster recovery procedure

### Post-Deployment

- [ ] Verify logs are being aggregated
- [ ] Monitor for unusual auth attempts
- [ ] Schedule quarterly key rotation review
- [ ] Monitor database size/growth
- [ ] Test database backup restore
- [ ] Review scoped keys monthly via API (remove unused)
- [ ] Update reverse proxy (security patches)
- [ ] Update Bunny API Proxy (security patches)

### Incident Response

- [ ] Verify leaked key: Check logs for unauthorized access
- [ ] Revoke leaked key immediately via Admin API
- [ ] Check bunny.net audit logs for suspicious API calls
- [ ] Rotate admin tokens if admin access was compromised, and delete tokens and permissions that you did not create
- [ ] Review all scoped keys; rotate if in doubt
- [ ] Post-incident review: How did key leak? How to prevent?

---

## 10. Security References

### Standards & Frameworks

- **OWASP Top 10**: https://owasp.org/www-project-top-ten/
- **OWASP API Security**: https://owasp.org/www-project-api-security/
- **NIST Cybersecurity Framework**: https://www.nist.gov/cyberframework
- **CWE/CAPEC**: https://cwe.mitre.org/

### Cryptography

- **SHA-256**: FIPS 180-4 (tokens are stored only as SHA-256 hashes)

### Go Security

- **govulncheck**: https://github.com/golang/vuln
- **Go crypto/subtle**: Timing-safe comparisons
- **Go crypto/rand**: Cryptographically secure randomness

### Related Projects

- **HashiCorp Vault**: https://www.vaultproject.io/ (secrets management)
- **OWASP ZAP**: https://www.zaproxy.org/ (security scanning)
- **Trivy**: https://github.com/aquasecurity/trivy (vulnerability scanning)

---

## Related Documentation

- [SECURITY.md](SECURITY.md) — Threat model, authentication, data protection
- [DEPLOYMENT.md](DEPLOYMENT.md) — Deployment patterns, configuration, monitoring
- [ARCHITECTURE.md](../ARCHITECTURE.md) — Design decisions and technical architecture

**Key principle**: This proxy runs **behind a reverse proxy**. Rate limiting, TLS, and DDoS protection are infrastructure concerns handled by the reverse proxy, not by this application.

---

## Questions?

For security questions or concerns:
1. Check this document first
2. Open an issue on GitHub (for non-sensitive questions)
3. Report vulnerabilities privately, as described in the [security policy](../.github/SECURITY.md)
4. Review the ARCHITECTURE.md for design decisions
