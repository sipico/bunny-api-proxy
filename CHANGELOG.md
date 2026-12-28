# Changelog

## Release 2026.12.2

**Release Date:** December 29, 2026

This release can limit a scoped token to certain record names, logs which token did what, and handles many requests at the same time much better. It also fixes a security problem with deleted admin tokens. Some answers, log lines and metrics changed: see **Upgrading**.

### Upgrading
What you may have to do. The sections below say more.

**Everyone**
- **Make a backup.** An older release cannot use a database that this version has opened. The proxy also writes a backup itself before it changes the database, see [DEPLOYMENT.md](docs/DEPLOYMENT.md#database-migrations). Restoring a backup makes tokens work again that you deleted after it was made: [what to do then](docs/DEPLOYMENT.md#recovery-procedure).

**If this is about you**
- **You deleted an admin token because it was leaked:** look for tokens (`GET /admin/api/tokens`) and permissions (`GET /admin/api/tokens/{id}`) that you did not create. See [Security](#security).
- **You use the proxy with the bunny.net key and never made a token:** create an admin token. Without one, every other request with that key gets `403`, and the answer says how to create the token.
- **You have dashboards or alerts on the metrics:** the label `status` is now the code. An alert with the old text stays silent. If you copied our example alerts, replace them. See [Metrics](#metrics).
- **You have alerts or scripts that read the log:** see the table under [Logging](#logging).
- **You copied our example files for Docker Compose or Kubernetes:** add `GOGC` and `GOMEMLIMIT`, see [Memory](docs/DEPLOYMENT.md#memory). If you allow less than one processor core, also add `GOMAXPROCS=1`, see [Processor](docs/DEPLOYMENT.md#processor).
- **You make backups on Kubernetes:** check them. The `kubectl cp` command in older versions of the guide never worked with the image of the proxy, so there may be no backup. The guide has [new steps](docs/DEPLOYMENT.md#backup-procedure) for backup, restore and going back.
- **You go back to an older release on Kubernetes:** name the old version. `kubectl rollout undo` can start the new version again if the old image was `latest`. See [DEPLOYMENT.md](docs/DEPLOYMENT.md#kubernetes-upgrade).

**Scripts that use the admin API**
- **An unknown field gives `400`** with its name, in `POST /admin/api/tokens` and `POST /admin/api/tokens/{id}/permissions`. Remove such fields. The same is true for a field that is there twice, and for anything after the JSON object. Before, a typo such as `record_name` was ignored, and the token had more access than intended.
- **The permissions of a token have the documented names** in `GET /admin/api/whoami` and `GET /admin/api/tokens/{id}`, as they already had in `POST /admin/api/tokens/{id}/permissions`:

  | Before | Now |
  |--------|-----|
  | `ID` | `id` |
  | `ZoneID` | `zone_id` |
  | `AllowedActions` | `allowed_actions` |
  | `RecordTypes` | `record_types` |
  | `TokenID` | Removed: it is `token_id` or `id` of the token itself |
  | `CreatedAt` | Removed: it was always `0001-01-01T00:00:00Z` |
- **A missing, invalid or expired key gets an answer in JSON**, like all other errors. The status codes are the same:

  | Before (plain text) | Now |
  |--------|-----|
  | `401`: `missing API key`, `Invalid token` or `Token expired` | `401`: `{"error":"invalid_credentials","message":"Invalid token"}`, with the same three texts in `message` |
  | `500`: `Internal error` | `500`: `{"error":"internal_error","message":"Internal error"}` |

### Added
- **A scoped token can be limited to record names** with the new optional field `record_names`, for example `["_acme-challenge", "_acme-challenge.*"]` for an ACME client. The token cannot see, change or delete other records, such as the `TXT` records for mail. Existing tokens keep working without a limit; to limit one, replace its permission or make a new token. See [API.md](docs/API.md#record-names).
- **The setting `MAX_CONNECTIONS`** for the maximum number of connections, see [Speed, memory and limits](#speed-memory-and-limits).
- **Two example alerts about refused requests**, see [DEPLOYMENT.md](docs/DEPLOYMENT.md#alerting-rules-example).
- **New documentation:** [which tools work with the proxy](docs/TOOLS.md) and [which machine you need](docs/DEPLOYMENT.md#which-machine-do-you-need).

### Security
- **Deleting a token now also stops its requests that are still running** ([#563](https://github.com/sipico/bunny-api-proxy/issues/563), all earlier releases). The proxy checked a token only at the start of a request. Someone with a stolen admin token could keep a request open, and still create a new admin token with it up to 15 seconds after the stolen one was deleted. Any deleted token could also finish a change in the DNS that had already started, within 30 seconds. Now the token is checked again when the change is made, also whether it has expired and still has its permission.
- **Response times no longer say whether a hidden record matches a search.** `GET /dnszone/{zoneID}/records` never showed hidden records to a scoped token, but took slightly longer if there were any: less than 0.1 ms for one record. By trying many texts, a token could in theory find out their names and values, and estimate how many there are of a type. Now the proxy searches itself for scoped tokens, with the same result as bunny.net, and what it asks bunny.net for no longer depends on a `type` with hidden records. Roughly how many records a zone has can still be guessed, see [SECURITY.md](docs/SECURITY.md#timing-attacks-on-hidden-records).
- **An error message no longer shows internal addresses** ([#634](https://github.com/sipico/bunny-api-proxy/issues/634), also in 2026.12.1). If a scoped token added or updated a record and the body did not arrive within 15 seconds, the answer had the IP addresses and ports of both ends of the connection, for example those of the proxy and the reverse proxy in Docker. It had no keys, records or addresses of other clients. Now the reason is only in the log.
- **Not even a part of a token or key is logged.** At level `debug`, the last four characters were visible, and for bunny.net's key also the first four.
- **Debug logs also hide the environment variables of edge scripts in an unusual form**: if a client writes the name with escaped characters, or sends something other than a list. Only the level `debug` logs bodies.

Extra safety, not known leaks:
- **Before the first admin token exists, the bunny.net key can only be used for the first setup**, that is for `POST /admin/api/tokens` and `GET /admin/api/whoami`. All other requests with it, also to the DNS API, get `403` with the code `no_admin_token_exists`. Whoever has the key can use bunny.net directly, so this is defense in depth. Nothing changes once there is an admin token.
- **The proxy's bunny.net key is replaced by `[REDACTED]` in error texts of bunny.net** before they go to a client. There is no sign that bunny.net ever repeats a key.
- **The proxy checks that an answer of bunny.net is about what was asked for** ([#548](https://github.com/sipico/bunny-api-proxy/issues/548)). We have never seen bunny.net send a wrong one. If the answer has another zone, or if a scoped token adds or updates a record and the answer has one that the token may not see, the client now gets `502`. A record without a type is no longer read as an `A` record.

### Fixed
- **Scoped tokens work with bunny.net's Terraform provider again.** Since 2026.12.1, adding or updating a record failed with `Only an admin token may set these fields: Accelerated, MonitorType`, because the provider always sends these fields. Updates with bunny.net's own CLI had the same problem. The proxy now accepts admin-only fields with the value that the record has anyway, and does not send them to bunny.net. A value that would change something still gets `400`. See [API.md](docs/API.md).
- **A list of more than 100,000 records is no longer cut off without an error** (`GET /dnszone/{zoneID}/records`). Now the list is complete, or the answer is `504` if reading it takes longer than 30 seconds. This only concerns accounts with a higher limit than bunny.net's default of 5,000 records per zone.
- **The last admin token can no longer be deleted by two requests at the same time.** When two admin tokens deleted each other, both could disappear. The proxy was then back in its first-setup state, in which it accepts the bunny.net key of its configuration. Now one request succeeds and the other gets `409` or `401`.
- **The first setup creates exactly one admin token.** Several requests with the bunny.net key at the same time could each create a token, also a scoped one. Now one succeeds, and the others get the same `401` as after the setup.
- **A token is stored with all of its permissions or not at all.** If a client disconnected while it created a token, a token with only some of them, or none, could stay behind. Leftovers of earlier versions stay in the list of tokens. Nobody received their value, so you can delete them.
- **A change of a token or permission is not made anymore after its client has got no answer.** With very many requests at the same time, such a change could wait for the database without a limit, also when its client had left, and was then made. A new token was then stored, but nobody received its value. Now a change that is not stored yet when its 30 seconds are over gets `503`, and nothing is changed. The same is true if the proxy notices before that moment that the client has disconnected. If the connection breaks at the moment of the change itself, it may still have been made: [API.md](docs/API.md#changes-without-an-answer) says how to check and correct that.
- **`/ready` answers `503` if the proxy cannot read the tokens in its database**, for example because the file is damaged. It said `ok`, while every request with a token failed.
- **A client that sends its request too slowly is told so.** If the body does not arrive within 15 seconds, the answer is now `400` with `failed to read request body`, also from the admin API. ([#636](https://github.com/sipico/bunny-api-proxy/issues/636), [#638](https://github.com/sipico/bunny-api-proxy/issues/638))
- **Adding a permission to a token that is deleted at that moment gets `404`** instead of `500`.

### Speed, memory and limits
A few ACME clients will not notice the new limits.

**New limits**

| Limit | Value | Above it |
|--------|-----|-----|
| Body of a request with a scoped token | 64 KiB (65,536 bytes). It was 1 MiB, as it still is for admin tokens | `413` |
| Connections | 2,048 with the `GOMEMLIMIT=200MiB` of the examples. `MAX_CONNECTIONS` changes it. Without both there is no maximum, as before | The connection that has waited longest for a request is closed. If all are busy, new ones get `503`; `/health` and `/ready` still work |
| Requests that the DNS API works on at the same time | 256, or 200 with `GOMEMLIMIT=200MiB` | The others wait for their turn, and get `503` if their 30 seconds are over before that. The log then says `no time left: too many requests at the same time` (`WARN`) |
| Large zones that are read at the same time | Fewer with less memory (`GOMEMLIMIT`) | The other requests for large zones wait, and get `503` if their 30 seconds are over before that |

- **After each such `503`, nothing was changed.** It has a `Retry-After` header, and the client can try again. See [API.md](docs/API.md#too-many-requests-at-the-same-time) and [DEPLOYMENT.md](docs/DEPLOYMENT.md#memory).
- The same `503` now comes instead of `500` if the time is over before the proxy has looked up the token, for example because the database hangs. The admin API gives the code `timeout`, also if the time is over at a later lookup, or before it starts to change a token or permission.
- 64 KiB is enough for normal use: a scoped token sends one record per request, and bunny.net allows at most 4,000 characters in a TXT record.

**Many requests at the same time**
- **Single requests no longer fail by bad luck.** The proxy uses its database for one request at a time, and now serves the others in the order in which they came. Before, it picked one at random, so a few waited until their 30 seconds were over and got `500` or `504`. We tested this with up to 16,384 clients; with still more, all requests can become too slow.
- **`/ready` no longer waits behind all other requests**, so a busy proxy is not taken for a broken one.
- **The proxy is much faster on a small machine**, because it no longer starts thousands of requests at once and then uses most of its processor time to clean up memory. A token is checked when it is the turn of its request.
- **Over HTTP/1.1, a busy proxy now reuses its connections to bunny.net.** Before, it kept only two unused ones. That can make requests slower, and under extreme load the proxy could run out of ports and answer `502`. We did not measure whether bunny.net uses HTTP/1.1 or HTTP/2, which does not have this problem.

**Less processor time and memory**
- **Processor:** the proxy reads the text of bunny.net's answers once instead of up to three times. That takes more than a third less processor time, and made it about 15% faster in our load test. It also prepares its database queries only once, and many tokens no longer make every request slower. Every request still looks up its token in the database, so a deleted token is refused at once, as before.
- **Memory:** the proxy reads answers of bunny.net above 1 MB, and writes all of its own, in parts. For a scoped token, it no longer has all records of the zone in memory together. To add, change or delete a record, such a token does not wait for the memory that large zones need. An answer above 32 MiB still gives `502`.
- **The example files set `GOGC` and `GOMEMLIMIT`**, two settings of Go that make the proxy faster and keep its memory under the limit of 256 MB. Without them, it reached that limit with about 2,000 clients at the same time, and could be stopped.
- **The example files set `GOMAXPROCS=1`**, because they allow half a processor core. In our tests, the proxy then answered 3 to 15% more requests. Do not add it if you allow one core or more.

### Logging
- **The log says which token did what.** All lines of a request now have `request_id`, `token_id` and `token_name`, also warnings and errors. Before, no line said which token changed a record. The setup with the bunny.net key has `master_key` instead of a token.
- **Requests with a missing, invalid or expired key, and requests that a token may not do, are logged** at level `WARN` with a `reason`. In the DNS API they were not logged at all. [DEPLOYMENT.md](docs/DEPLOYMENT.md#alerts-on-the-log) says how to alert on them.
- **Every line is JSON.** One line per request was coloured plain text and ignored the log level. Errors that end the proxy were plain text too.
- **A client that disconnects no longer looks like a failure of bunny.net.** It was logged as `bunny.net unreachable` at level `ERROR` and counted as status `502`.
- **Changes of records with an unknown result are logged** as `change not confirmed` at level `WARN`, with the token: for example if the client disconnects or bunny.net does not answer. A change of a token or permission that has started is completed if the client disconnects, so that the log always says what happened.
- **The text of an error from bunny.net is only in the log at level `debug`**, without the proxy's bunny.net key. bunny.net, or a gateway, can repeat a request in it, with the values of records. Where the proxy logs such an error at another level, the line has the status or `error_key`. A 4xx answer that is passed on to the client has no line of its own, only the status in `Bunny API call` and `Request completed`.
- **The log says why `/ready` or `/admin/ready` answers `503`**: `database unavailable` (`ERROR`) with the reason, once and not for every check, and `database available again` (`INFO`) when it works. The answers are the same as before.
- **A body that arrives too slowly is logged** as `the request body did not arrive in time` (`INFO`). At level `debug`, which reads the body of every request with a valid key for the log, `Failed to read request body` now has level `DEBUG` instead of `ERROR`, because it is not a failure of the proxy.
- Long texts are cut off after 500 bytes, so that a request without a token cannot write long lines.
- `/health`, `/ready` and unknown paths now also answer with an `X-Request-ID` header.

**If you have alerts or scripts that read the log, check these changes.** Message texts that are not in the list are the same.

| Before | Now |
|--------|-----|
| Plain text line per request (`"GET http://... HTTP/1.1" from ... - 200 ...`) | `Request completed` with `method`, `path` (without the query), `status`, `duration_ms`, `size`, `remote_addr` |
| `bunny.net unreachable` for a client that disconnects | `client disconnected before the answer` (`INFO`). `Request completed` has status `499` |
| `Bunny API call failed` for a call that was cancelled | `Bunny API call cancelled` (`INFO`), and no `HTTP request failed after retries` |
| `Server failed: <error>`, plain text on standard error | `Server failed` (`ERROR`) with `error`, on standard output |
| Order of the attributes | `request_id`, `token_id` and `token_name` come directly after `msg` |
| `Server starting`: `logLevel`, `listenAddr` | `log_level`, `listen_addr` |
| `list zones`: `perPage` | `per_page` |
| `create zone`: `zoneID` | `zone_id` |
| `add record`, `update record`: `type` (a number) | `record_type` (a name such as `TXT`, as in permissions). `add record` also has `record_id` |
| `add record`, `update record`: `name` is `null` if the request has none | `add record`: `""`. `update record`: the name of the record for a scoped token, no `name` for an admin token |
| `update record`: `name` is the one in the request | For a scoped token the name of the record, which an update cannot change |
| `list zones`: `search` | Not logged |
| `trigger DNS scan`: `zone_id` and `domain`, one of them `null` | Only the one that was given |
| `permission added`, `permission deleted` and errors about the permissions of a token: `token_id` was the token that is changed | `target_token_id`. `token_id` is now always the token that made the request |
| `url` of `HTTP request failed` and the URL in error texts, with the query | Without the query: a search text can be the value of a record |
| `HTTP request failed, retrying`: `reason` (`server error: 502 502 Bad Gateway`) | `status` (`502`). Only refused requests have a `reason` |
| `error_message` in `bunny.net refused the proxy's API key`, `bunny.net refused a request, ...` and `bunny.net key is limited: ...` | Not logged, see above |
| `error` with bunny.net's text (`bunny: key: text`) | Without the text, with the status (`bunny: key (status 500)`) |
| `log level changed` (`INFO`), not logged if the new level hides it | `WARN`, always logged |
| `invalid admin token attempt` when the database fails, with answer `401` | `failed to look up the token` (`ERROR`), with answer `500` |
| `headers` at level `debug`: `****1234`, `abcd...1234` | `[REDACTED]`, also for other names with `key` or `token`. The same for `query_params` |

New messages: `could not read the request body`, `the request body did not arrive in time`, `bunny.net key used for something other than the first setup`, `authentication failed` (DNS API), `missing admin token`, `permission denied`, `change not confirmed`. If the database fails, the DNS API now logs `failed to check bootstrap state`, `failed to look up the token` or `failed to get permissions` (`ERROR`). `invalid admin token attempt`, `expired token used`, `record type not permitted for this token` and `master API key used after bootstrap; ...` keep their text and get the new attributes.

### Metrics
- **The label `status` is now the status code**, `502` instead of `Bad Gateway`. A query with the old text finds nothing and gives no error. This is about `bunny_proxy_requests_total` and `bunny_proxy_request_duration_seconds`:

  | Before | Now |
  |--------|-----|
  | `rate(bunny_proxy_requests_total{status="Bad Gateway"}[5m])` | `rate(bunny_proxy_requests_total{status="502"}[5m])` |
  | `rate(bunny_proxy_requests_total{status=~"Internal Server Error\|Bad Gateway\|Service Unavailable\|Gateway Timeout"}[5m])` | `rate(bunny_proxy_requests_total{status=~"5.."}[5m])` |
  | `status="Bad Gateway"` for a client that disconnected | `status="499"` |
  | `status="UNKNOWN"` for another code without a text | Its code |

  For a graph that also shows the time before the upgrade, use both: `status=~"Bad Gateway|502"`.
- **`bunny_proxy_auth_failures_total` now counts.** It never did. It counts every request that is refused because of its key or its permissions, by the same `reason` as in the log.
- **`bunny_proxy_info` has the version of the proxy.** It always said `1.0.0`.
- **The example alerts in [DEPLOYMENT.md](docs/DEPLOYMENT.md#alerting-rules-example) use metrics that exist.** `BunnyAPIProxyNotReady` and `HighErrorRate` used metrics that do not exist, so they never fired. `HighErrorRate` now also fires when one short run of a certificate client fails. Prometheus cannot see the first errors of a kind after a start of the proxy, so also alert on level `ERROR` in the log.

## Release 2026.12.1

**Release Date:** December 26, 2026

A security release: please upgrade. It fixes three problems that need no token, and brings the proxy much closer to bunny.net's API. Some answers changed, so read **Fixes** if you use the proxy with your own scripts.

### Security
- **Anyone who could reach the proxy could fill its memory**, without a token, until it was killed ([GHSA-p99c-vjrq-f5hx](https://github.com/sipico/bunny-api-proxy/security/advisories/GHSA-p99c-vjrq-f5hx), 2026.02.2 and 2026.11.1). The request metrics kept every URL and method that was ever requested. Now the label `path` is the route (`/dnszone/:id`, as before) or `unmatched`, and an unknown method counts as `other`. The URL and headers of a request are together limited to about 32 KB (`431` above it).
- **Requests that were broken off could switch off database settings** until the next restart ([GHSA-8wjr-jqrv-x6vg](https://github.com/sipico/bunny-api-proxy/security/advisories/GHSA-8wjr-jqrv-x6vg), all earlier releases). After that, deleting a token left its permissions in the database, with which a later version could refuse to start, and lock conflicts failed at once. Nobody gained access. Now every database connection gets its settings, and leftover permissions are removed at startup; the log says how many.
- **With log level `debug`, large requests without a token could fill the memory and the log** ([GHSA-j4wr-qf6w-f2q4](https://github.com/sipico/bunny-api-proxy/security/advisories/GHSA-j4wr-qf6w-f2q4), 2026.02.2 and 2026.11.1). The default level `info` is not affected. Now headers and bodies are logged only after authentication, at most 64 KB of each body. Before authentication there is one new line, `HTTP Request received`, with method, path and size.
- **Debug logs no longer show the environment variables of edge scripts** (`EnviromentalVariables` of a record), cookies or `Proxy-Authorization`. If you used debug logging with such records, check your old logs and change the values that were secret.
- **An empty record type in a permission matches nothing.** Up to 2026.11.1 the API accepted `""` as record type, and such a permission matched records of a type that the proxy does not know. The admin API now refuses empty record types and actions with `400`.

### Fixes
- **Importing records (`POST /dnszone/{id}/import`) answers the real counts.** The answer now has bunny.net's fields `RecordsSuccessful`, `RecordsFailed` and `RecordsSkipped`. Before, it had `TotalRecordsParsed`, `Created`, `Failed` and `Skipped`, which bunny.net does not send, so they were always 0, also when records were imported or failed. A client that reads the old names must change to the new ones.
- **Slow answers from bunny.net no longer end in a closed connection.** The proxy closed the connection to the client after 15 seconds but waited 30 seconds for bunny.net, so a client could miss that its record was added, or never see the `504`. Now each request has one deadline of 30 seconds, for all calls to bunny.net and all retries together, and the proxy keeps the connection open for 40 seconds. If a reverse proxy or client in front of it gives up earlier, raise that timeout (45 seconds in the nginx example in `docs/DEPLOYMENT.md`).
- **A read or delete that keeps getting 5xx from bunny.net returns `502`**, as documented, instead of `500`. So does a connection that breaks in the middle of bunny.net's answer.
- **Creating a token with a zone ID of 0 or below gets `400`**, like adding a permission, instead of `500`.
- On shutdown the proxy waits up to 45 seconds (was 30) for requests in progress. Docker kills it after 10 seconds and Kubernetes after 30, unless you allow more (see `docs/DEPLOYMENT.md`).
- **The Docker image starts with a new volume**, as in the README's Quick Start. Before, the volume belonged to root, the image runs as another user (UID 65532), and the proxy stopped with `unable to open database file`. Existing volumes with data do not change. Three less common setups need a change, or the proxy stops with that same error (see `docs/SECURITY.md`, section 4.4):
  - `--user` with a new, empty volume that you prepared yourself: mount it with `:nocopy`.
  - Root without capabilities (`--user 0 --cap-drop ALL`) with a new, empty volume: also `:nocopy`.
  - A tmpfs on `/data`: `--tmpfs /data:uid=65532,mode=700`, or the UID you give to `--user`.
- **The example files for Docker Compose, systemd and Kubernetes work as written**, also those in `docs/DEPLOYMENT.md`. CI now checks and starts them. If you copied one, change your own file:
  - Docker Compose: `reservations:` instead of `requests:` under `deploy.resources`; a health check with `["CMD", "/app/bunny-api-proxy", "health"]`, because the image has no `wget` or `curl`, and Traefik sends nothing to an unhealthy container; add `stop_grace_period: 50s`.
  - systemd: remove `WatchdogSec=`, which makes systemd kill the proxy again and again; use `ProtectProc=invisible` and `PrivateDevices=true` instead of `ProtectProc=strict` and `NoDevices=true`, which systemd ignores; put no comment after the path in `EnvironmentFile=`, and none after a value in that file; add `TimeoutStopSec=50s`.
  - Kubernetes: remove `imagePullPolicy` at pod level (it belongs to the container) and the `preStop` hook, which needs a shell that the image does not have; use the strategy `Recreate`, so that two pods never use the same database; add `terminationGracePeriodSeconds: 50` and, if you copied the example in `docs/DEPLOYMENT.md`, `fsGroup: 65532`. The metrics annotations pointed to port 8080, which has no metrics; the example now shows how to scrape port 9090. In a new volume claim, leave out `storageClassName: ""`: it turns automatic provisioning off, so the claim stays `Pending` on most clusters. Do not edit a claim that already works: this field cannot be changed later.
- **The examples no longer open the API to the whole network without encryption.** Nothing changes in the proxy itself. If you followed an earlier version, check your own setup:
  - Publish the port as `127.0.0.1:8080:8080`, and use `LISTEN_ADDR=127.0.0.1:8080` with systemd. For other machines, put a reverse proxy with TLS in front of it. Do not publish the metrics port 9090.
  - **Replace Traefik 2.10 and Ingress NGINX**: both get no more security fixes, and they see every token. The examples use Traefik 3.8. Read [Traefik's migration guide](https://doc.traefik.io/traefik/migrate/v2-to-v3/) first if other services use the same Traefik.
    - Docker Compose: run `docker compose -f examples/docker-compose.traefik.yml down` with the old file first, because the network is now called `traefik`. Add `PROXY_HOSTNAME`, `ACME_EMAIL` and `ADMIN_ALLOWED_IPS` to `.env`, and start with `--env-file .env`. Certificates now use the HTTP challenge, for which port 80 must be reachable from the internet; to keep the DNS challenge, see the comments in the file.
    - Kubernetes: install Traefik with `externalTrafficPolicy: Local`, or the allow list sees the wrong address. Apply the new `ingress.yaml` and point your DNS record to Traefik. From then until the new certificate (`bunny-api-proxy-tls`) is ready, usually a few minutes, clients get a certificate error. After that, delete the old route: `kubectl delete ingress bunny-api-proxy-ingress`. It names the class `nginx`, so Traefik does not use it. If other certificates use the old `ClusterIssuer`, change its solver from `class: nginx` to `ingressClassName: traefik`, or their renewal fails later.
  - Limit `/admin` to your own addresses and set rate limits. The Traefik, Kubernetes and nginx examples now do both (see [Allow List and Rate Limiting](docs/DEPLOYMENT.md#allow-list-and-rate-limiting)). With nginx, also copy the check of `$request_uri`: without it, a path such as `/dnszone/../health` goes around them.
- **DNS scans and DNSSEC answer with all fields of bunny.net.** Starting a scan (`POST /dnszone/records/scan`) returns its `JobId`, and no longer a `Records` field that bunny.net does not send. The result (`GET /dnszone/{id}/records/scan`) also has `JobId`, `ZoneId`, `Domain`, `AccountId`, `CreatedAt`, `CompletedAt` and `Error` (why a scan failed), and each record found has `Priority`, `Weight`, `Port` and `IsProxied`. Values that are `null` at bunny.net stay `null`: for example `DsRecord`, `Digest`, `DigestType` and `PublicKey` after DNSSEC is switched off were an empty text before.
- **An exported zone file has its file name.** `GET /dnszone/{id}/export` passes on bunny.net's `Content-Disposition` header.
- **A crash in the proxy's code is visible.** For most requests a panic was not logged and counted as `status="OK"` in the metrics. Now it is one `ERROR` entry in the JSON log ("Panic while handling a request", with stack and request ID, without headers, query or body), counts as `Internal Server Error`, and the client gets `500` with `{"error":"internal server error"}`. If part of the answer was already sent, the connection is closed.
- **A very large `page` in `GET /dnszone/{id}/records` returns an empty list**, like any page past the end, instead of `500`.
- **`GET /dnszone` shows a scoped token all of its zones.** The proxy filtered one page of bunny.net's list, so a zone on another page was missing. And with a bunny.net key limited to selected zones, which may not list zones, the answer was `502`. Now the proxy reads the token's zones by ID, five at a time, and applies `search`, `page` and `perPage` itself. A zone that is deleted at bunny.net, or that the proxy's key may not use, is left out (the second with a warning in the log); any other failure gives an error, never an incomplete list. So the bunny.net key can now be limited to the zones of your tokens, also for the certbot hook. Nothing changes for admin tokens.
- **Clear messages when the proxy's bunny.net key is limited.** Every such refusal was the same `502`, and the log did not say what was missing.
  - The log line `bunny.net refused the proxy's API key` now has the method, route, zone and `needs_any_of` (the bunny.net permissions of which the key needs one). Admin tokens get the same information in the answer. Scoped tokens still get only the general message. A 403 that does not name the key, for example from a gateway, now has its own log text: `bunny.net refused a request, without naming the proxy's API key as the cause`. If you have an alert on the first text, add the second.
  - At startup, a key that may not list zones is tried on the zones of your tokens (at most 20, only reading). The log message is now `bunny.net key is limited: it cannot list all zones` (was `bunny.net key cannot list all zones`), with `zones_ok`, `zones_refused`, `zones_not_found`, and bunny.net's `error_key` and `error_message`.
  - Creating a token or adding a permission returns `warnings` when the key cannot reach the zone, or when bunny.net has no zone with that ID, for example after a typing error. The token is created anyway. Creating a token can take up to 5 seconds longer when bunny.net does not answer.
- **The proxy never follows a redirect from bunny.net**, because its bunny.net key would go along to the new address. bunny.net's API does not redirect; every 3xx answer now gives `502`. If you see this, check `BUNNY_API_URL`.
- **A single answer from bunny.net larger than 32 MiB (about 70,000 records) gives `502`.** Before, the proxy read answers of any size into memory. The limit is per answer: a request that needs several, like a long record list, can use more in total.
- With debug logging, a connection to bunny.net no longer stays open after an answer that cannot be read. An answer that breaks off is now treated the same at every log level; with debug logging, its status was ignored and a read was not tried again after a 5xx.
- **When bunny.net limits the number of requests, the client gets `429`** with a fixed text and, if bunny.net sent a valid one, `Retry-After`. Before, `Retry-After` was lost, and a `429` without an error message became `500`. The proxy logs a warning and does not retry.
- **A successful answer from bunny.net that the proxy cannot read gives `502`** and says that a change may have been applied. Before, it was `500` without that hint, so a client that tried again could add a record twice.
- **An error from bunny.net without a message no longer becomes `500`.** `400`, `409`, `413`, `415` and `422` keep their status. Any other unexpected status gives `502` and says that a change may have been applied.
- **Adding and updating a record passes on all fields of bunny.net, and only those you send.** `PullZoneId`, `ScriptId`, `Accelerated`, `MonitorType`, `GeolocationLatitude`, `GeolocationLongitude`, `LatencyZone`, `SmartRoutingType`, `EnviromentalVariables` and `AutoSslIssuance` were dropped without an error. And fields you left out were sent as `0`, `""` or `false`, so an update could reset them. What changes for clients:
  - When you add a record, bunny.net uses its own default for a field you leave out. For the `Ttl` that is `0`, the value the proxy sent before.
  - When you update a record, bunny.net erases a `Comment` that you leave out, so send it again to keep it. That was so before too, because the proxy sent an empty one. All other fields that a scoped token may set now keep their value when you leave them out, so a disabled record stays disabled. Before, the proxy sent `0`, `false` or an empty text for most of them.
  - Scoped tokens get `400 admin_only_field` for `PullZoneId`, `ScriptId`, `EnviromentalVariables`, `Accelerated`, `AutoSslIssuance` and `MonitorType`, whatever the value. A client that reads a record and sends the whole record back must leave them out.
  - Scoped tokens need a `Type` to add a record (`400` without). Before, it counted as `0`, an A record. An update without a `Type` is allowed when the token may change the existing record.
- **Records in answers have all fields of bunny.net:** also `LinkName`, `IPGeoLocationInfo`, `GeolocationInfo`, `EnviromentalVariables`, `AutoSslIssuance` and `AccelerationStatus`. Values that are `null` at bunny.net stay `null`, for example `Comment` and `LatencyZone`, which were an empty text before. Scoped tokens always get `null` for `LinkName` and `EnviromentalVariables`, which are about other resources of the account.
- **acme.sh (`dns_bunny`) now removes its TXT record** when it is used with the proxy. It looks for the fields of a record in bunny.net's order, but the proxy sent `Name` before `Value`, so acme.sh found nothing and left the record in the zone without an error. Records now have bunny.net's order. Check your zones for old `_acme-challenge` records.
- **`POST /dnszone/records/scan` accepts `ZoneId`** as well as `Domain`. Both together get `400`.
- **A scoped token can no longer find out which hidden records exist.** Changing or deleting a record of a type that the token may not use gives the same `404` as a record that does not exist, instead of `403`. If a delete or update fails with `404` for a record that does exist, look for `record type not permitted for this token` in the proxy's log. A request that asks for a forbidden type in its body still gets `403`.
- **A second permission for the same zone is refused** with `409 duplicate_permission`. Before, it was stored but had no effect. The same zone twice in the `zones` of a new token gets `400`. To change a permission, delete it first and then add the new one; the token has no access to the zone in between. Existing second permissions still have no effect, and the proxy logs a warning at startup for each token and zone. If you delete the first permission of such a zone, the next one counts.
- **A permission for zone 0 or without record types allows nothing.** The API never accepted such a permission, so this only matters if you wrote one into the database yourself. Zone 0 listed every zone of the account, and a permission without record types showed and deleted all records of its zone.
- Timeouts are not retried. The notes for 2026.11.1 said that reads and deletes were, but the 30 seconds always covered all attempts together. Only 5xx answers to reads and deletes are retried.
- **A second Ctrl-C (or SIGTERM) stops the proxy at once.** Before, it was ignored while the proxy waited for requests in progress. And if one of the two listeners fails while the proxy runs, the proxy now finishes the requests on the other one before it stops with an error. The log line `Received signal, shutting down` now has `"signal":"terminated signal received"` (was `"terminated"`).
- **A request body larger than 1 MiB (1,048,576 bytes) gets `413`** and a text with the limit. Before, it was `400 invalid request body`, or `502` for an import, of which bunny.net then had received a part. In the admin API the error code is `request_too_large`.
- **The startup log shows a version for your own build too**, instead of `dev`: `make build` and `go build` in a clone of the repository log the commit. For your own Docker image, give the version yourself: `docker build --build-arg VERSION="$(git rev-parse --short HEAD)" .`
- **certbot hook** (`examples/certbot/bunny-proxy-hook.sh`): other users on the machine can no longer see the token in the process list, and Python no longer loads modules from the current directory. Replace your copy of the hook. It now needs curl 7.55 or newer.

## Release 2026.11.1

**Release Date:** November 5, 2026

Everything since 2026.02.2. Read **Breaking changes** and **Upgrading** before you upgrade.

### Breaking changes
- **Failures of bunny.net itself get `502` or `504`** instead of `500` (or bunny.net's 5xx status): `502 Bad Gateway` for a 5xx answer or when bunny.net cannot be reached, `504 Gateway Timeout` when it does not answer within 30 seconds. The message says that a change may have been applied anyway; check before retrying a write. bunny.net's 5xx text is no longer passed to clients, only logged. 4xx errors are unchanged.
- **`/metrics` moved off the public port.** Prometheus metrics are served by a separate listener, `METRICS_LISTEN_ADDR` (default `localhost:9090`); `GET /metrics` on the proxy port now returns 404. Inside a container `localhost` is not reachable from outside: set `METRICS_LISTEN_ADDR=:9090` and expose that port only to your monitoring network.
- **The admin API requires an admin token.** Scoped tokens get `403 admin_required` on `/admin/api/tokens...` and `/admin/api/loglevel`; `/admin/api/whoami` stays available to every token. In 2026.02.2 any valid token could manage tokens (see **Security**).
- **`GET /dnszone/{id}/records` returns bunny.net's paginated list** (`Items`, `CurrentPage`, `TotalItems`, `HasMoreItems`) instead of a plain array, and supports `page`, `perPage`, `type` and `search` like bunny.net's endpoint. Scoped tokens only see, and only count, their permitted record types.
- **Record type `SPF` no longer grants anything.** bunny.net's API names type 5 `Redirect` (an HTTP redirect with an automatically created pull zone), not SPF; SPF records are `TXT` records. Existing permissions containing `SPF` are kept but match nothing (fail closed, no silent conversion to `Redirect`). They are logged as a warning at startup and listed under `warnings` in the admin API. New grants with `SPF` are rejected with an explanation. Grant `TXT` or `Redirect` explicitly.
- **Invalid permission values are rejected.** Creating a token or permission with an unknown action or record type (including a different spelling or case) now gets `400 invalid_request` that names the value. Before, it was stored and silently matched nothing.
- **The master key gets `401 Invalid token` after bootstrap**, exactly like an unknown key, on every admin endpoint. Before, token creation answered `403 master_key_locked`, which told an attacker that the key was the real master key. The reason is logged on the server.

### New features
- **Update DNS records** (`POST /dnszone/{id}/records/{recordId}`, action `update_record`). The record type in the request must be permitted to the token.
- **Add records with `PUT /dnszone/{id}/records`**, bunny.net's method, so clients written for bunny.net work unchanged. `POST` keeps working.
- **Record types `Redirect`, `SVCB`, `HTTPS` and `TLSA`** (bunny.net types 5, 13, 14, 15) can be granted.
- **Optional token expiry** for scoped tokens (`expires_at`, RFC 3339). An expired token gets `401 Token expired`. Admin tokens cannot expire.
- **Admin-only DNS endpoints:** update zone, check availability, import and export records, enable and disable DNSSEC, issue a wildcard certificate, zone statistics, trigger and read a record scan. See `docs/API.md`.
- **Raspberry Pi and other arm64 hosts:** the image is published for `linux/amd64` and `linux/arm64`, and releases attach binaries for both with a `SHA256SUMS` file (see `docs/DEPLOYMENT.md`). The release workflow runs the tests on arm64 and starts each binary on its own architecture before publishing.
- **The startup log shows the real version** (`main-<commit>` for images built from `main`). It was fixed at `2026.01.2`.
- **certbot hook** (`examples/certbot/bunny-proxy-hook.sh`) for DNS-01 with a scoped token: finds the zone for the domain (subdomains and wildcards too), waits for propagation and removes exactly the record it added. Needs bash, curl and python3.
- **`bunny-api-proxy backup <file>`** writes a consistent copy of the database while the proxy runs (`docker exec bunny-api-proxy /app/bunny-api-proxy backup /data/proxy-backup.db`). A plain file copy can miss recent writes.

### Security
- **Record types were not enforced on delete, and not on listing zones.** In 2026.02.2 a scoped token limited to, say, `TXT` could delete records of any type in its zones (`DELETE /dnszone/{id}/records/{recordId}` names no type and the proxy did not look it up), and `GET /dnszone` showed it every record of its zones. Now the proxy checks the type of the existing record before a delete or update (one extra lookup for scoped tokens with a type limit; a record outside the zone gets `404`), and filters the records inside listed zones like `GET /dnszone/{id}` does. Found by a new authorization test that checks every endpoint for every kind of token.
- **Scoped tokens could use the admin API in 2026.02.2**, including creating tokens and permissions. Admin rights are now checked on every admin endpoint except `whoami`. If you gave scoped tokens to clients you do not fully trust, review your tokens after upgrading (`GET /admin/api/tokens`).
- Deleting a permission checks that it belongs to the token in the URL; before, any permission ID could be deleted through any token's URL.
- A client-supplied `X-Request-ID` is only used when it has at most 128 characters from `A-Z a-z 0-9 - _ .`; otherwise a new ID is generated (prevents log injection).
- Security headers on every response: `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Cache-Control: no-store`.
- The master key cannot be recognised by response time or error message after bootstrap (see above).
- `DELETE /dnszone/{id}` is explicitly admin-only.
- Token hashes are only read from the database where authentication needs them.
- Enabling debug logging through the admin API returns a warning that request and response bodies will be logged.
- Go 1.27.3; GitHub Actions pinned to commit SHAs; weekly `govulncheck` on `main`.

### Fixes
- Requests to bunny.net time out after 30 seconds. Reads and deletes (GET, HEAD, OPTIONS, DELETE) are retried on 5xx responses and timeouts with exponential backoff (1s, 2s, 4s). Writes (POST, PUT, PATCH) are never retried: bunny.net may already have applied them, and adding a record twice creates two records.
- SQLite memory mapping is disabled, which fixes crashes (SIGBUS) on Docker bind mounts.
- The readiness check (`/ready`) uses a lightweight database ping.
- The container health check uses the port from `LISTEN_ADDR` instead of always `:8080`.
- **The README Quick Start works as written**: it was missing `BUNNY_API_KEY`, without which the proxy does not start, and the certbot example in `docs/API.md` sent `"Type": "TXT"` (rejected; bunny.net uses numbers) and added the record only in the cleanup hook. Both are now run as written by the tests.
- Documentation: SHA-256 instead of bcrypt in the security docs, environment variable names in `.env.example` and the examples, data volume permissions, safe backups.

### Upgrading
- **Any release can be upgraded directly to this one**; there is no need to upgrade release by release. The database schema is migrated automatically on start, in one transaction.
- **A backup is written first**, next to the database: `proxy.db.v<old version>-backup-<UTC time>`. If it cannot be written, nothing is migrated.
- **Downgrading is refused** by this and later versions. Releases 2026.02.x cannot detect a newer database: to go back, restore the backup instead of starting the old image on the migrated database. See `docs/DEPLOYMENT.md`.
- **Check the log** after upgrading for `permission contains a record type that no longer exists` (the `SPF` change).
- **Metrics:** if you scrape `/metrics`, point Prometheus at `METRICS_LISTEN_ADDR` (see **Breaking changes**).

## Release 2026.02.2

**Release Date:** February 4, 2026

### New Features
- **Prometheus metrics endpoint** (`GET /metrics`) - Monitor request counts, latencies, and auth failures
- **Request IDs for tracing** - `X-Request-ID` header in all responses
- **Two-level logging** - `LOG_LEVEL=debug` for full request/response details (sensitive data masked)

---

## Release 2026.02.1 - First Public Release

**Release Date:** February 3, 2026

### DNS API Proxy
- List, create, get, and delete DNS zones
- List, add, and delete DNS records

### Scoped Tokens
- Restrict tokens to specific zones
- Limit allowed actions (list_zones, create_zone, get_zone, delete_zone, list_records, add_record, delete_record)
- Restrict to specific record types (A, AAAA, TXT, etc.)

### Admin API
- `GET /admin/api/whoami` - Current token info
- `GET/POST/DELETE /admin/api/tokens` - Token management
- `POST/DELETE /admin/api/tokens/{id}/permissions` - Permission management
- `POST /admin/api/loglevel` - Change log level at runtime

### Health Endpoints
- `GET /health` - Liveness probe
- `GET /ready` - Readiness probe

### Configuration
- `BUNNY_API_KEY` *(required)* - bunny.net API key for master authentication
- `LOG_LEVEL` - Log level: debug, info, warn, error (default: info)
- `LISTEN_ADDR` - Server listen address (default: :8080)
- `DATABASE_PATH` - SQLite database path (default: /data/proxy.db)
- `BUNNY_API_URL` - bunny.net API endpoint (default: https://api.bunny.net)
