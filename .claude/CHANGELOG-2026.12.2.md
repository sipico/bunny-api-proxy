# Release 2026.12.2

**Release Date:** December 29, 2026

This release can limit a scoped token to certain record names, logs which token did what, and handles many requests at the same time much better. It also fixes a security problem with deleted admin tokens. Some answers, log lines and metrics changed, so read "Before you upgrade" if you use scripts or alerts.

The [changelog](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/CHANGELOG.md) has all changes in detail.

## New
- **Limit a scoped token to record names** with `record_names`, for example `["_acme-challenge", "_acme-challenge.*"]` for an ACME client. The token then cannot see, change or delete other `TXT` records, such as those for your mail. Existing tokens keep working as before. See [API.md](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/API.md#record-names).
- **The log says which token did what**, and why a request was refused. Every line is JSON.
- **The metrics count refused requests** and show the version of the proxy.
- **New documentation:** [which tools work with the proxy](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/TOOLS.md) and [which machine you need](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/DEPLOYMENT.md#which-machine-do-you-need).

## Security
- **A deleted token could still finish a request that was already running** ([#563](https://github.com/sipico/bunny-api-proxy/issues/563), all earlier releases). With a stolen admin token, someone could create a new admin token up to 15 seconds after you deleted the stolen one. Now the proxy checks the token again at the moment of the change.
- **The bunny.net key only works for the first setup**, until there is an admin token. This is extra safety, not a known leak.

## Fixes
- **bunny.net's Terraform provider can add and update records with a scoped token again, and its CLI can update them.** 2026.12.1 refused this.
- **Many requests at the same time:** the proxy serves them in order and needs less processor time and memory. A 5-hour load test shortly before this release, against our own copy of the bunny.net API, had 39.2 million requests and no wrong answer.
- **Lists of more than 100,000 records are complete.** They were cut off without an error.

## New limits
A few ACME clients will not notice these.
- **A request with a scoped token can be at most 64 KiB.** Above that, the answer is `413`.
- **There is a maximum number of connections if `GOMEMLIMIT` is set:** 2,048 with the `200MiB` of our examples. `MAX_CONNECTIONS` changes it. If all are busy, new ones get `503`.
- **The DNS API works on at most 256 requests at the same time**, or fewer with a low `GOMEMLIMIT`. The others wait, and get `503` if their 30 seconds are over.

After such a `503`, nothing was changed and the client can try again.

## Before you upgrade
- **Make a backup.** The database changes, and going back to an older release needs a backup from before the upgrade. See [Upgrading](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/DEPLOYMENT.md#upgrading).
- **If you ever deleted a leaked admin token,** look for tokens (`GET /admin/api/tokens`) and permissions (`GET /admin/api/tokens/{id}`) that you did not create.
- **If you only use the bunny.net key,** create an admin token. Until then, all other requests with that key get `403`.
- **Scripts for the admin API:** the permissions of a token have other field names (`zone_id` instead of `ZoneID`), a field that does not exist gives `400`, and a wrong key gives an error in JSON.
- **Dashboards and alerts:** the label `status` in the metrics is now a code, `502` instead of `Bad Gateway`. An alert with the old text stays silent. Some [log lines](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/CHANGELOG.md#logging) changed too.
- **If you copied our Docker Compose or Kubernetes example,** add the new [memory](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/DEPLOYMENT.md#memory) and [processor](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/DEPLOYMENT.md#processor) settings.
- **If you make backups on Kubernetes with `kubectl cp`,** check them. The command in our older guide never worked. Use the [new steps](https://github.com/sipico/bunny-api-proxy/blob/2026.12.2/docs/DEPLOYMENT.md#backup-procedure).

## Get it
`ghcr.io/sipico/bunny-api-proxy:2026.12.2`, or a Linux binary below. Both are for amd64 and arm64.
