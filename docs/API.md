# Bunny API Proxy - API Reference

Complete API documentation for the Bunny API Proxy, which provides a secure, scoped API key proxy for the bunny.net DNS API.

## Overview

The Bunny API Proxy enables controlled access to bunny.net's DNS management APIs through scoped API keys. It sits between clients (like ACME clients, automation tools, etc.) and the bunny.net API, enforcing permission boundaries.

All APIs listen on port 8080 (configurable via `LISTEN_ADDR` environment variable).

### API Categories

1. **Admin REST API** - Bootstrap, master key, admin tokens, and scoped API key management
2. **DNS Proxy API** - Scoped access to bunny.net DNS endpoints (AccessKey required)
3. **Health Endpoints** - Service health and readiness checks (no auth)

## Base URL

```
http://localhost:8080
```

---

---

## Admin REST API

Endpoints for managing the proxy's master key, admin tokens, and scoped API keys.

### Authentication Methods

**AccessKey Token:**
```
AccessKey: <admin-token>
```

**Bootstrap (First Setup Only):**
```
AccessKey: <bunny.net-master-api-key>
```

For initial setup, use the bunny.net API key from `BUNNY_API_KEY` (called the master key in this document; it can be a [scoped bunny.net key](SECURITY.md#bunnynet-master-api-key-management)) with the bootstrap endpoint to create your first admin token. After that, use admin tokens for all admin API operations.

Before the first admin token exists, the master key can only be used for `POST /admin/api/tokens` and `GET /admin/api/whoami`. Every other request with it, also to the DNS API, gets `403`:

```json
{
  "error": "no_admin_token_exists",
  "message": "No admin token exists yet. The bunny.net key can only create the first one: send POST /admin/api/tokens with a name and is_admin set to true, then use the new token. See https://github.com/sipico/bunny-api-proxy#quick-start"
}
```

Once an admin token exists, the master key gets the same `401` as any invalid key, everywhere.

### Bootstrap (First Setup)

#### POST /admin/api/tokens (Bootstrap)

Create the first admin token using the bunny.net API key from `BUNNY_API_KEY`. During bootstrap (when no admin tokens exist), use your master key and set `is_admin: true`.

**Authentication:** bunny.net master API key in AccessKey header
**Response:** 201 Created, or 401 Unauthorized if the master key is used after an admin token exists (the same response as any invalid key, so the master key cannot be identified)

**Example Request:**
```bash
curl -X POST http://localhost:8080/admin/api/tokens \
  -H "AccessKey: your-bunny-net-api-key" \
  -H "Content-Type: application/json" \
  -d '{"name": "initial-admin-token", "is_admin": true}'
```

**Example Response:**
```json
{
  "id": 1,
  "name": "initial-admin-token",
  "token": "generated-admin-token-value",
  "is_admin": true
}
```

**Note:** The token is shown only once. Store it securely immediately - it cannot be retrieved later. If the connection breaks before you see it, and a second try gets `401`, see [If Admin Token is Lost](DEPLOYMENT.md#if-admin-token-is-lost).

---

### Managing Admin Tokens

#### GET /admin/api/whoami

Get information about the currently authenticated token or master key.

**Authentication:** AccessKey required: any valid token, or the bunny.net key as long as no admin token exists
**Response:** 200 OK

**Example Request:**
```bash
curl -X GET http://localhost:8080/admin/api/whoami \
  -H "AccessKey: <your-token-or-master-key>"
```

**Example Response (Master Key):**
```json
{
  "is_master_key": true,
  "is_admin": true
}
```

**Example Response (Admin Token):**
```json
{
  "token_id": 1,
  "name": "primary-admin",
  "is_admin": true,
  "is_master_key": false
}
```

**Example Response (Scoped Token):**
```json
{
  "token_id": 2,
  "name": "acme-client",
  "is_admin": false,
  "is_master_key": false,
  "permissions": [
    {
      "id": 1,
      "zone_id": 123456,
      "allowed_actions": ["list_records", "add_record", "delete_record"],
      "record_types": ["TXT"]
    }
  ]
}
```

This endpoint is useful for:
- Verifying token validity
- Checking token permissions before making requests
- Debugging authentication issues
- Confirming whether you're using the master key or a token

---

#### GET /admin/api/tokens

List all tokens, admin and scoped. The answer never has the tokens themselves. `expires_at` is only there for a token that expires.

**Authentication:** Admin token required
**Response:** 200 OK

**Example Request:**
```bash
curl -X GET http://localhost:8080/admin/api/tokens \
  -H "AccessKey: <admin-token>"
```

**Example Response:**
```json
[
  {
    "id": 1,
    "name": "my-ci-token",
    "is_admin": true,
    "created_at": "2025-01-20T10:30:00Z"
  },
  {
    "id": 2,
    "name": "my-webhook-token",
    "is_admin": false,
    "created_at": "2025-01-21T14:15:00Z"
  }
]
```

---

#### POST /admin/api/tokens

Create a new admin or scoped token.

**Authentication:** Admin token required. During bootstrap the bunny.net key works instead, but only to create an admin token
**Response:** 201 Created

**Request Body (Admin Token):**
```json
{
  "name": "token-name",
  "is_admin": true
}
```

**Request Body (Scoped Token):**
```json
{
  "name": "token-name",
  "is_admin": false,
  "zones": [123456, 789012],
  "actions": ["list_zones", "list_records", "add_record", "delete_record"],
  "record_types": ["TXT", "A", "AAAA"]
}
```

**Optional limit to record names (scoped tokens only):** add `"record_names": ["_acme-challenge", "_acme-challenge.*"]` to a scoped token request. See [Record names](#record-names).

**Optional expiry (scoped tokens only):** add `"expires_at": "2027-01-01T00:00:00Z"` (RFC 3339) to a scoped token request. The token is rejected with `401 Token expired` after that time. Omit it for a token that never expires (the default). An `expires_at` that is not in the future, or one on an admin token, gets `400 invalid_request`. Admin tokens cannot expire: if the last admin token expired, nobody could manage tokens, because the master key stays locked while an admin token exists. Revoke admin tokens by deleting them. Token list, detail and creation responses include `expires_at` when it is set.

**Example Request (Create Admin Token):**
```bash
curl -X POST http://localhost:8080/admin/api/tokens \
  -H "AccessKey: <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "backup-admin",
    "is_admin": true
  }'
```

**Example Request (Create Scoped Token):**
```bash
curl -X POST http://localhost:8080/admin/api/tokens \
  -H "AccessKey: <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "acme-client",
    "is_admin": false,
    "zones": [123456],
    "actions": ["list_records", "add_record", "delete_record"],
    "record_types": ["TXT"]
  }'
```

**Example Response:**
```json
{
  "id": 3,
  "name": "backup-admin",
  "token": "generated-token-value",
  "is_admin": true
}
```

**Note:** The `token` value is generated by the system and shown only once. Store it securely immediately - it cannot be retrieved later.

**Warnings:** for a scoped token, the proxy tries to read each zone with its own bunny.net key. If bunny.net refuses the key for a zone, or has no zone with that ID, the token is still created and the answer has a `warnings` list that says so, for example:

```json
"warnings": ["zone 789012: bunny.net has no zone with this ID. Check the ID."]
```

There is also a warning for each entry in `record_names` that has the name of the zone in it, such as `www.example.com`: names are [relative to the zone](#record-names), so the token cannot add a record for it.

`POST /admin/api/tokens/{id}/permissions` does the same for its zone. If bunny.net does not answer within 5 seconds, the zones that are not checked by then get no warning (the proxy's log says so). A missing warning is no proof that changes work: the proxy only reads.

**Unknown fields:** in `POST /admin/api/tokens` and `POST /admin/api/tokens/{id}/permissions`, a field that does not exist, or that is there twice, gets `400 invalid_request` with its name. So a typo such as `record_name` cannot make a token without the limit that you wanted.

**One permission per zone:** a token has at most one permission for a zone.
- `POST /admin/api/tokens` with the same zone twice in `zones` gets `400 invalid_request`, and no token is created.
- `POST /admin/api/tokens/{id}/permissions` for a zone that the token already has gets `409 duplicate_permission`, and nothing changes.

To change a permission, for example to allow another record type, delete it first and then add the new one with everything the token needs. **The token has no access to the zone in between.** The permission's ID is in `GET /admin/api/tokens/{id}`.

```bash
curl -X DELETE http://localhost:8080/admin/api/tokens/2/permissions/1 \
  -H "AccessKey: <admin-token>"

curl -X POST http://localhost:8080/admin/api/tokens/2/permissions \
  -H "AccessKey: <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "zone_id": 123456,
    "allowed_actions": ["list_records", "add_record", "delete_record"],
    "record_types": ["TXT", "A"]
  }'
```

Older versions stored more than one permission for a zone. Those stay as they are: only the one with the lowest ID counts, and the proxy logs a warning at startup with the token ID, the zone ID and the permission IDs. Delete the ones you do not need. If you delete the one with the lowest ID, the next one counts from then on.

---

#### GET /admin/api/tokens/{id}

Get one token with its permissions. The token itself is never returned.

**Authentication:** Admin token required
**Path Parameters:** `id` - The token ID
**Response:** 200 OK

**Example Request:**
```bash
curl -X GET http://localhost:8080/admin/api/tokens/2 \
  -H "AccessKey: <admin-token>"
```

**Example Response:**
```json
{
  "id": 2,
  "name": "acme-client",
  "is_admin": false,
  "created_at": "2025-01-21T14:15:00Z",
  "permissions": [
    {
      "id": 1,
      "zone_id": 123456,
      "allowed_actions": ["list_records", "add_record", "delete_record"],
      "record_types": ["TXT"]
    }
  ]
}
```

The answer also has `expires_at` if the token has an expiry date, and `warnings` if a permission has something to fix, such as the old record type `SPF`. An admin token, or a token without permissions, has no `permissions`.

---

#### DELETE /admin/api/tokens/{id}

Delete an admin or scoped token, with its permissions.

**Authentication:** Admin token required
**Path Parameters:** `id` - The token ID
**Response:** 204 No Content, or 409 `cannot_delete_last_admin` for the only admin token: create another one first

This also stops requests of the token that are still running: a change that has not been made yet is refused with `401`. Only a delete that the proxy repeated after a 5xx may have been made, the first time. A change that was already sent to bunny.net, and a read that is already running, are completed. The same is true if a token expires, or loses its permission for the zone (`403`).

**Example Request:**
```bash
curl -X DELETE http://localhost:8080/admin/api/tokens/1 \
  -H "AccessKey: <admin-token>"
```

---

#### POST /admin/api/tokens/{id}/permissions

Add a permission for another zone to a scoped token.

**Authentication:** Admin token required
**Path Parameters:** `id` - The token ID
**Response:** 201 Created, or 409 `duplicate_permission` if the token already has a permission for this zone: see [One permission per zone](#post-adminapitokens), also for how to change a permission

`record_names` is optional, see [Record names](#record-names).

**Example Request:**
```bash
curl -X POST http://localhost:8080/admin/api/tokens/2/permissions \
  -H "AccessKey: <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{
    "zone_id": 789012,
    "allowed_actions": ["list_records"],
    "record_types": ["A", "AAAA"]
  }'
```

**Example Response:**
```json
{
  "id": 2,
  "zone_id": 789012,
  "allowed_actions": ["list_records"],
  "record_types": ["A", "AAAA"]
}
```

---

#### DELETE /admin/api/tokens/{id}/permissions/{pid}

Remove a permission from a token. The token then has no access to that zone.

**Authentication:** Admin token required
**Path Parameters:** `id` - The token ID, `pid` - The permission ID, from `GET /admin/api/tokens/{id}`
**Response:** 204 No Content

**Example Request:**
```bash
curl -X DELETE http://localhost:8080/admin/api/tokens/2/permissions/1 \
  -H "AccessKey: <admin-token>"
```

---

### Changes Without an Answer

If the connection breaks, or your client stops waiting, before you get the answer to a change of a token or permission, the change may have been made. (After a `503` with the code `timeout`, it was not.) The proxy does not store a change if the 30 seconds are over, or if it notices that the client has disconnected. But the connection can also break just when the change is stored, or after it. Let your client wait longer than 30 seconds, for example 45. Here is how to check and correct it:

| Change | What to do |
|--------|------------|
| Create a token | Look for its name in `GET /admin/api/tokens`. If it is there, delete it and create the token again: nobody can see its value anymore. Use a different name for each token, so that you know which one it is |
| Create the first admin token | Send the request again. If you get `401`, a token was stored, and the bunny.net key does not work anymore. This cannot be corrected with the API: see [If Admin Token is Lost](DEPLOYMENT.md#if-admin-token-is-lost) |
| Delete a token | Send the request again. `404` means that it was deleted already. `401` if the token has deleted itself |
| Add a permission | Send the request again. `409` `duplicate_permission` means that the token has a permission for this zone: `GET /admin/api/tokens/{id}` shows if it is the one that you wanted |
| Delete a permission | Send the request again. `404` means that it was deleted already |

The proxy's log also has a line for each change that was made: `token created`, `token deleted`, `permission added` or `permission deleted`. These lines have the level `INFO`, so they are not there with `LOG_LEVEL=warn` or `error`.

---

### Log Level Management

#### POST /admin/api/loglevel

Change the runtime log level.

**Authentication:** Admin token required
**Response:** 200 OK

**Request Body:**
```json
{
  "level": "debug|info|warn|error"
}
```

**Example Request:**
```bash
curl -X POST http://localhost:8080/admin/api/loglevel \
  -H "AccessKey: <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{"level": "debug"}'
```

**Example Response:**
```json
{
  "level": "debug",
  "warning": "Debug logging will expose request/response bodies. Not recommended for production."
}
```

The `warning` field (and a `WARN` server log line) appears only when the level is set to `debug`. Debug logs mask admin API bodies with an allowlist, so a new token is not logged. The values of headers and query parameters are masked completely if their name contains `authorization`, `cookie`, `key`, `password`, `secret` or `token`. The proxy's own bunny.net key is masked everywhere if it has at least 16 characters, as the keys of bunny.net do. DNS record values and bunny.net payloads are logged. Of these, only the `EnviromentalVariables` of a record are masked, because they can be secrets of an edge script; if bunny.net repeats them inside an error text, they are not masked.

- **Before authentication** only the method, path and size of a request are logged (`HTTP Request received`). Headers and bodies are logged only for requests with a valid key (`HTTP Request`, `HTTP Response`), also when the token's permissions do not allow them.
- **Long bodies:** at most 64 KB of a request or response body is logged; the rest is replaced by `[cut off after 65536 bytes]`. Admin API bodies above 64 KB are not logged, because they cannot be masked reliably. The bunny.net payloads (`Bunny API request`, `Bunny API response`) are not cut off.

---

## DNS Proxy API (Scoped Access)

The DNS proxy API provides scoped, controlled access to bunny.net's DNS management APIs. All endpoints require a valid scoped API key or an admin token via the `AccessKey` header.

### Authentication

Each request must include an `AccessKey` header with a valid scoped API key or an admin token:

```
AccessKey: <scoped-api-key>
```

Requests without a valid key will be rejected with a `401 Unauthorized` response.

### Authorization

Each scoped API key has associated permissions that define:
- **Allowed zones** - Which DNS zones can be accessed
- **Allowed actions** - Which operations are permitted (see available actions below)
- **Record types** - Which DNS record types can be modified (A, AAAA, CNAME, TXT, MX, etc.)
- **Record names** (optional) - Which records can be seen and modified, by name; see [Record names](#record-names)

**Available Actions:**
- `list_zones` - List all zones
- `get_zone` - Get zone details
- `list_records` - List records in a zone
- `add_record` - Add DNS records
- `update_record` - Update DNS records
- `delete_record` - Delete DNS records

`list_zones` and `get_zone` are accepted but not required: any scoped token may list zones (it only sees zones it has a permission for), and any permission for a zone allows reading that zone. The record actions are checked per zone, together with the record type.

**Available Record Types** (case-sensitive, the names from bunny.net's API spec): `A`, `AAAA`, `CNAME`, `TXT`, `MX`, `Redirect`, `Flatten`, `PullZone`, `SRV`, `CAA`, `PTR`, `Script`, `NS`, `SVCB`, `HTTPS`, `TLSA`

**`SPF` is no longer accepted.** Older versions called bunny.net record type 5 "SPF"; bunny.net calls it `Redirect` (an HTTP redirect, served through a pull zone that bunny.net creates automatically). SPF records are `TXT` records. A new grant with `SPF` gets `400` with that explanation. Permissions that already contain `SPF` are kept, but `SPF` matches nothing, so it no longer grants access to type 5 records. They are listed under `warnings` in `GET /admin/api/tokens/{id}` and `GET /admin/api/whoami`, and logged once at startup. Grant `TXT` or `Redirect` explicitly, whichever was intended.

Both lists are validated when a token or permission is created: an unknown value, a different spelling or case, or an admin-only action gets `400 invalid_request`. The error message names the invalid value, and the hint lists the valid ones.

#### Record names

A permission can have an optional list `record_names`, in `POST /admin/api/tokens` and in `POST /admin/api/tokens/{id}/permissions`. The token can then only see, add, change and delete records with these names. For example, an ACME client that cannot touch the SPF, DKIM and DMARC records of the zone:

```json
{
  "name": "acme-client",
  "is_admin": false,
  "zones": [123456],
  "actions": ["add_record", "delete_record"],
  "record_types": ["TXT"],
  "record_names": ["_acme-challenge", "_acme-challenge.*"]
}
```

Names are relative to the zone, as in bunny.net's `Name`:

| Entry | Records |
|-------|---------|
| `_acme-challenge` | exactly that name |
| `_acme-challenge.*` | every name that starts with `_acme-challenge.`, such as `_acme-challenge.www` and `_acme-challenge.a.b`, but not `_acme-challenge` itself |
| `@` | the zone itself |
| `*`, `*.dev` | exactly the wildcard record with that name, not "everything" |

- Without `record_names`, or with `null`, all names are allowed. An empty list gets `400`.
- **Check that the answer has your `record_names`.** Releases up to 2026.12.1 do not have this limit and ignore the field: the token can then use all names.
- The type **and** the name must be allowed. A token has one permission per zone, so "`TXT` for `_acme-challenge` and `A` for `home`" needs two tokens.
- Upper and lower case are the same. Only letters (a-z), digits, `-`, `_` and dots are possible. Write other letters in punycode (`xn--...`).
- Every other record looks like one that does not exist: it is not in the lists and not counted, and changing or deleting it gets `404`. There are [two exceptions](SECURITY.md#permission-checking): bunny.net can refuse a new record because a hidden one has the same name, and `A` and `AAAA` records with the same name share one TTL. A new record with a name that is not allowed gets `403`, and so does an update with such a name in the body (bunny.net would [ignore the name](#post-dnszonezoneidrecordsrecordid)).
- **Send names relative to the zone.** bunny.net stores some spellings as another name: it removes the zone (`www.example.com` becomes `www`), a dot at the end and all spaces. So a token with a limit gets `403` for them.
- Adding a record costs one more request to bunny.net, to read the zone.

### Implemented Endpoints

The proxy implements 18 of the 19 DNS zone endpoints of bunny.net's API, at the same paths (`GET /dnszone/resolve` is not proxied). Scoped tokens can use the endpoints marked **scoped**, within their permissions (zone, action and record type). The others need an admin token. For the full request and response specifications, see the [Official bunny.net API Documentation](bunny-api-official-docs/).

| Operation | Method | Path | Access |
|-----------|--------|------|--------|
| List DNS Zones | GET | `/dnszone` | scoped (any scoped token; lists only zones it has a permission for) |
| Get DNS Zone Details | GET | `/dnszone/{zoneID}` | scoped (any permission for that zone) |
| List DNS Records | GET | `/dnszone/{zoneID}/records` | scoped (`list_records`) |
| Add DNS Record | PUT (POST also accepted) | `/dnszone/{zoneID}/records` | scoped (`add_record` + record type and name) |
| Update DNS Record | POST | `/dnszone/{zoneID}/records/{recordID}` | scoped (`update_record` + record type and name) |
| Delete DNS Record | DELETE | `/dnszone/{zoneID}/records/{recordID}` | scoped (`delete_record`) |
| Create DNS Zone | POST | `/dnszone` | admin |
| Update DNS Zone | POST | `/dnszone/{zoneID}` | admin |
| Delete DNS Zone | DELETE | `/dnszone/{zoneID}` | admin |
| Check Zone Availability | POST | `/dnszone/checkavailability` | admin |
| Import DNS Records | POST | `/dnszone/{zoneID}/import` | admin |
| Export DNS Records | GET | `/dnszone/{zoneID}/export` | admin |
| Enable DNSSEC | POST | `/dnszone/{zoneID}/dnssec` | admin |
| Disable DNSSEC | DELETE | `/dnszone/{zoneID}/dnssec` | admin |
| Issue Wildcard Certificate | POST | `/dnszone/{zoneID}/certificate/issue` | admin |
| Get DNS Query Statistics | GET | `/dnszone/{zoneID}/statistics` | admin |
| Trigger DNS Record Scan (`ZoneId` or `Domain`, not both) | POST | `/dnszone/records/scan` | admin |
| Get DNS Record Scan Result | GET | `/dnszone/{zoneID}/records/scan` | admin |

Admin-only endpoints answer a scoped token with `403`. Opening them to scoped tokens needs a permission model beyond record permissions; see "Permission Groups" in `.claude/dev/FUTURE_ENHANCEMENTS.md`.

For details on request/response formats and full specifications for all bunny.net endpoints, refer to the [Official bunny.net DNS Zone API Documentation](bunny-api-official-docs/).

---

### GET /dnszone

List all accessible DNS zones with optional filtering and pagination.

**Authentication:** AccessKey required
**Permissions Required:** none; a scoped token sees only the zones that it has a permission for

**Query Parameters:**
- `page` - Page number (default: 1)
- `perPage` - Items per page (default and maximum: 1000)
- `search` - Only zones whose name contains this text, in upper or lower case

**Admin tokens** get bunny.net's own list. If the proxy's bunny.net key is limited to selected zones, bunny.net refuses the list and the answer is `502`; the zones can still be opened by ID.

**Scoped tokens** only see their own zones, sorted by ID, with the records they may access. `TotalItems`, `HasMoreItems` and the pages count only those zones. The proxy reads each zone by ID, so this also works with a bunny.net key limited to these zones. A zone that is deleted at bunny.net is left out. So is a zone that the proxy's key may not use (with a warning in the proxy's log); if that leaves no zone at all, the answer is `502`. Each list costs one request to bunny.net per zone of the token. A `perPage` below 5, bunny.net's minimum, is accepted.

**Example Request:**
```bash
curl -X GET "http://localhost:8080/dnszone?page=1&perPage=10" \
  -H "AccessKey: your-scoped-api-key"
```

See [Official Documentation](bunny-api-official-docs/dnszone-list.md) for complete response schema.

---

### POST /dnszone

Create a new DNS zone.

**Authentication:** Admin token required (not available for scoped keys)

**Request Body:**
```json
{
  "Domain": "example.com"
}
```

**Example Request:**
```bash
curl -X POST http://localhost:8080/dnszone \
  -H "AccessKey: your-admin-token" \
  -H "Content-Type: application/json" \
  -d '{"Domain": "example.com"}'
```

See [Official Documentation](bunny-api-official-docs/dnszone-add.md) for complete request/response schema.

---

### GET /dnszone/{zoneID}

Retrieve a single DNS zone by ID, including all its records.

**Authentication:** AccessKey required
**Permissions Required:** any permission for this zone
**Path Parameters:** `zoneID` - The zone ID

**Scoped tokens** only see the records of their record types and, with a limit to them, [names](#record-names). They do not need `list_records` for that.

**Example Request:**
```bash
curl -X GET http://localhost:8080/dnszone/123456 \
  -H "AccessKey: your-scoped-api-key"
```

See [Official Documentation](bunny-api-official-docs/dnszone-get.md) for complete response schema.

---

### DELETE /dnszone/{zoneID}

Delete a DNS zone.

**Authentication:** Admin token required (not available for scoped keys)
**Path Parameters:** `zoneID` - The zone ID to delete

**Example Request:**
```bash
curl -X DELETE http://localhost:8080/dnszone/123456 \
  -H "AccessKey: your-admin-token"
```

**Response:** 204 No Content. Scoped tokens get `403 Forbidden` with `{"error":"admin_required"}`, even if a permission lists `delete_zone`.

See [Official Documentation](bunny-api-official-docs/dnszone-delete.md) for complete specifications.

---

### GET /dnszone/{zoneID}/records

List the DNS records of a zone, exactly like bunny.net's `GET /dnszone/{zoneId}/records`: a paginated list.

**Authentication:** AccessKey required
**Permissions Required:** `list_records` action for this zone
**Path Parameters:** `zoneID` - The zone ID
**Query Parameters (all optional):**
- `page` - page number, at least 1 (default 1)
- `perPage` - records per page, 5 to 1000 (default 1000)
- `type` - only records of this bunny.net record type (0-15, for example `3` for TXT)
- `search` - only records with this text in the full name (`www.example.com`) or in the value, in upper or lower case. A text of only spaces gets `400`

Invalid values get `400`.

**Scoped tokens** only see the records they may access, by type and by [name](#record-names). `TotalItems`, `HasMoreItems` and the pages count only those records, so the answers do not show how many hidden records there are. Asking for a `type` the token may not see returns an empty list. For a scoped token, the proxy does not send `search` to bunny.net, but reads the zone and its records and searches itself: the time that the answer takes says nothing about the names and values of hidden records.

**Large zones:** for each request, the proxy reads all matching records from bunny.net, 1000 at a time, also if you ask for one page. There is no maximum number of records, but everything together must be done within 30 seconds. If not, the answer is `504`, never a part of the list. `type` makes the list shorter, except for a token that is limited to record names. `search` makes it shorter only with an admin token; for a scoped token the proxy then also reads the zone in one answer, which fails with `502` above 32 MiB (about 70,000 records). For a token with only one record type, the proxy always lists only that type. bunny.net's [default limit](https://docs.bunny.net/dns/limits) is 5,000 records per zone.

**Example Request:**
```bash
curl "http://localhost:8080/dnszone/123456/records?type=3&perPage=50" \
  -H "AccessKey: your-scoped-api-key"
```

**Example Response:**
```json
{
  "Items": [
    {
      "Id": 789012,
      "Type": 3,
      "Name": "_acme-challenge",
      "Value": "validation-token",
      "Ttl": 300
    }
  ],
  "CurrentPage": 1,
  "TotalItems": 1,
  "HasMoreItems": false
}
```

---

### PUT /dnszone/{zoneID}/records

Create a new DNS record in the specified zone. `PUT` is bunny.net's method; `POST` to the same path works too, for clients of older proxy versions.

**Authentication:** AccessKey required
**Permissions Required:** `add_record` action, and the type of the new record must be among the token's record types. With a limit to [names](#record-names), its name must be allowed too
**Path Parameters:** `zoneID` - The zone ID

**Required Fields:**
- `Type` - DNS record type (A, AAAA, CNAME, TXT, MX, NS, SRV, CAA, etc.)
- `Name` - Subdomain name (e.g., "www" or "_acme-challenge"), relative to the zone; `@` is the zone itself. bunny.net stores it in lower case, without spaces, without a dot at the end and without the name of the zone (measured). The answer has the stored name
- `Value` - Record value (IP address, domain, text, etc.)

**Optional Fields:** all others of bunny.net's API: `Ttl`, `Priority`, `Weight`, `Port`, `Flags`, `Tag`, `Disabled`, `Comment`, `SmartRoutingType`, `LatencyZone`, `GeolocationLatitude`, `GeolocationLongitude`, and for admin tokens those below. The proxy sends bunny.net the fields that you send and adds none, so bunny.net uses its own default for a field that you leave out (measured for `Ttl`: `0`, if there is no [shared TTL](#shared-ttl)). `null` is the same as left out. Fields that bunny.net's API does not have are ignored.

**Fields for admin tokens only:** `PullZoneId`, `ScriptId`, `EnviromentalVariables` (bunny.net's spelling), `Accelerated`, `AutoSslIssuance` and `MonitorType`. They use or start something outside the record, such as a pull zone or an edge script of the account. A scoped token that sends one of them with a value that would change something gets `400`, and nothing is changed:

```json
{
  "error": "admin_only_field",
  "message": "Only an admin token may set these fields: PullZoneId. Leave them out."
}
```

A scoped token may send these fields with the value that the record has anyway, because bunny.net's Terraform provider and CLI do that. The proxy then accepts the request, but does not send the field to bunny.net:

| Field | New record | Update |
|-------|------------|--------|
| `Accelerated`, `MonitorType` | `false`, `0` | the value of the record |
| `AutoSslIssuance` | `true` (the default) | the value of the record |
| `PullZoneId` | `0` | for a record with `Accelerated: true`, its `AcceleratedPullZoneId`; otherwise refused |
| `ScriptId`, `EnviromentalVariables` | `0`, `[]` | always refused, because a scoped token cannot see what the record has |

If an admin changes one of these values in a record that Terraform manages with a scoped token, set the same value in the Terraform configuration (for example `monitor_type = "Ping"`). Otherwise Terraform tries to change it back and gets this `400`.

**In answers**, a scoped token always gets `null` for `LinkName` and `EnviromentalVariables`, because they can show names and settings of other resources in the account. `AcceleratedPullZoneId` is shown on purpose: it is only a number that says how this record is served.

**Example Request (ACME DNS-01):**
```bash
curl -X PUT http://localhost:8080/dnszone/123456/records \
  -H "AccessKey: your-scoped-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "Type": 3,
    "Name": "_acme-challenge",
    "Value": "validation-string",
    "Ttl": 300
  }'
```

`Type` is bunny.net's record type number (3 = TXT; see `DnsRecordTypes` in the [OpenAPI spec](bunny-api-official-docs/openapi-v3.json)). A name like `"TXT"` is rejected with `400`.

See [Official Documentation](bunny-api-official-docs/dnszone-add-record.md) for complete request/response schema.

#### Shared TTL

`A` and `AAAA` records with the same name share one TTL (measured). A new one gets the TTL that is already there, whatever you send, and the answer shows it. An update of the TTL changes it for all of them, also if the token may use only one of the two types. Other types have their own TTL (not measured: `Redirect`, `PullZone`, `Script`, `SVCB`, `HTTPS`).

---

### POST /dnszone/{zoneID}/records/{recordID}

Update an existing DNS record, like bunny.net's endpoint of the same path.

**Authentication:** AccessKey required
**Permissions Required:** `update_record` action. Both the record type in the request body, if there is one, and the type of the existing record must be among the token's record types (a TXT-only token cannot change an A record). An update cannot change the type or the name of a record. With a limit to [names](#record-names), the name in the body, if there is one, and the name of the existing record must be allowed too
**Path Parameters:** `zoneID` - The zone ID, `recordID` - The record ID
**Body:** the same fields as adding a record (`Type`, `Name`, `Value`, `Ttl`, `Priority`, ...), with the same rules. An `Id` in the body is ignored; the one in the path counts. To be sure, send every field that must keep its value, above all `Comment`: **bunny.net erases the comment of a record if the update leaves it out**. It keeps the other fields in the list of optional fields above, and `Value`, so a disabled record stays disabled. This was measured, but bunny.net does not document it. It keeps `AutoSslIssuance` too (measured for a TXT record); the other fields for admin tokens are not measured. The proxy adds no fields. A scoped token can send the fields for admin tokens only with the values that the record has, and bunny.net gets the update without them (see the table above). If it is important that such a record keeps special values in them, update it with an admin token, which sends them. A new `Ttl` of an `A` or `AAAA` record also changes other records, see [shared TTL](#shared-ttl).

**An update cannot change the name of a record.** bunny.net answers `204` for another `Name` in the body, also for an invalid one, but the record keeps its name and gets the other new values. This was measured, but bunny.net does not document it. The proxy sends the name on as it is. To rename a record, add a new one and delete the old one.

**Example Request (rotate an ACME challenge value):**
```bash
curl -X POST http://localhost:8080/dnszone/123456/records/789012 \
  -H "AccessKey: your-scoped-api-key" \
  -H "Content-Type: application/json" \
  -d '{"Type": 3, "Name": "_acme-challenge", "Value": "new-validation-token", "Ttl": 300}'
```

**Response:** `204 No Content` on success. `403` if the token lacks `update_record`, or the record type or name in the request body. `404` if the zone or record does not exist, or if the record has a type or name the token may not use: the answer is the same, so a token cannot find out which hidden records exist. The proxy's log has the reason (`record type not permitted for this token` or `record name not permitted for this token`).

---

### DELETE /dnszone/{zoneID}/records/{recordID}

Delete a DNS record from the specified zone.

**Authentication:** AccessKey required
**Permissions Required:** `delete_record` action, and the type of the record must be among the token's record types (a TXT-only token cannot delete an A record); with a limit to [names](#record-names), its name must be allowed too. The proxy looks the record up first. A record that the token may not use gets the same `404` as one that is not in the zone; the proxy's log has the reason, as for an update.
**Path Parameters:**
- `zoneID` - The zone ID
- `recordID` - The record ID to delete

**Example Request:**
```bash
curl -X DELETE http://localhost:8080/dnszone/123456/records/789012 \
  -H "AccessKey: your-scoped-api-key"
```

**Response:** 204 No Content

---

## Health Endpoints

Health check endpoints are available at both the root path and under `/admin` for compatibility with different deployment patterns.

### GET /health (or /admin/health)

Basic health check - indicates the process is alive.

**Authentication:** None
**Response:** 200 OK

**Example Request:**
```bash
# Either endpoint works
curl http://localhost:8080/health
# or
curl http://localhost:8080/admin/health
```

**Example Response:**
```json
{
  "status": "ok"
}
```

---

### GET /ready (or /admin/ready)

Readiness check - indicates the service is ready to serve requests (database connected).

**Authentication:** None
**Response:** 200 OK if ready, 503 Service Unavailable otherwise

**Example Request:**
```bash
# Either endpoint works
curl http://localhost:8080/ready
# or
curl http://localhost:8080/admin/ready
```

**Example Response (Ready):**
```json
{
  "status": "ok"
}
```

`/admin/ready` also has `"database": "connected"`.

**Use Cases:**
- Container orchestration (Kubernetes, Docker) liveness/readiness probes
- Load balancer health checks
- Monitoring systems

---

## Error Handling

### Common Error Responses

**DNS Proxy API:** `error` is a text that says what is wrong.

**400 Bad Request**
```json
{
  "error": "invalid request body"
}
```

**401 Unauthorized** (or `invalid API key`, or `token expired`)
```json
{
  "error": "missing API key"
}
```

**403 Forbidden** (the token's permissions do not allow this)
```json
{
  "error": "permission denied"
}
```

**404 Not Found**
```json
{
  "error": "resource not found"
}
```

**413 Content Too Large**
```json
{
  "error": "the request body is larger than 65536 bytes"
}
```

The largest request body depends on the token. Requests that need no body ignore it.

- **Scoped tokens:** 64 KiB (65,536 bytes). They only add and change single records, and those are much smaller.
- **Admin tokens:** 1 MiB (1,048,576 bytes), also in the admin API, where the answer is `{"error":"request_too_large","message":"the request body is larger than 1048576 bytes"}`. Split a larger zone file into several imports.

Nothing is changed.

**500 Internal Server Error**
```json
{
  "error": "internal server error"
}
```

Three errors have a code in `error` and the text in `message`: `admin_required` (`403`, the endpoint requires an admin token), [`admin_only_field`](#put-dnszonezoneidrecords) (`400`) and [`no_admin_token_exists`](#authentication-methods) (`403`, only for the bunny.net key before the first setup).

**Admin REST API:** `error` is a code, `message` is the text, and `hint` is an optional suggestion:

```json
{
  "error": "cannot_delete_last_admin",
  "message": "Cannot delete the last admin token. Create another admin first.",
  "hint": "Create a new admin token before deleting this one."
}
```

| Code | Status | Meaning |
|------|--------|---------|
| `invalid_request` | 400 | Malformed request body or invalid parameters |
| `invalid_credentials` | 401 | The key is missing (`missing API key`), unknown (`Invalid token`) or expired (`Token expired`) |
| `admin_required` | 403 | The endpoint requires an admin token |
| `not_found` | 404 | The token or permission does not exist |
| `cannot_delete_last_admin` | 409 | Cannot delete the only admin token |
| `duplicate_permission` | 409 | The token already has a permission for this zone |
| `request_too_large` | 413 | The request body is larger than 1 MiB (1,048,576 bytes) |
| `no_admin_token_exists` | 403 | The bunny.net key was used for something other than the first setup: [create an admin token first](#authentication-methods) |
| `no_admin_token_exists` | 422 | The first token must be an admin token (`"is_admin": true`) |
| `internal_error` | 500 | Server error |
| `timeout` | 503 | The time for the request was over, see [below](#too-many-requests-at-the-same-time). Nothing was changed |
| `too_many_connections` | 503 | The proxy has its maximum number of connections, see [below](#too-many-requests-at-the-same-time). Nothing was changed |

**Both APIs, 431 Request Header Fields Too Large**

The URL and headers of a request are together limited to about 32 KB. The answer is plain text, not JSON.

### 503 or 504?

| Answer | API | When | Was something changed? |
|--------|-----|------|------------------------|
| `503`, with `Retry-After` | Both | Too many requests or connections at the same time, or the database did not answer in time: [see below](#too-many-requests-at-the-same-time) | No. Send the request again after that number of seconds |
| `503`, without `Retry-After` | `/ready`, `/admin/ready` | The proxy cannot read its database | - |
| `504` | DNS | bunny.net did not answer in time, or the 30 seconds were over after the request had its turn: [see below](#upstream-api-errors) | Perhaps. The message says `Nothing was changed.` or `it may have been applied` |

The admin API never answers `504`. If its 30 seconds are over, it answers `503` with the code `timeout`, and nothing was changed.

**No answer at all** says nothing about the result, in both APIs. If the connection breaks, or your client stops waiting, the change may have been made just before that, or still be made. Check it before you try again: for tokens and permissions see [Changes Without an Answer](#changes-without-an-answer), for records list them. Let your client wait longer than 30 seconds, for example 45. A reverse proxy in front can also answer `502`, `503` or `504` itself, normally without the JSON of the proxy: that says nothing about the result either.

### Too Many Requests at the Same Time

The DNS API works on 256 requests at the same time, or on one for each MB of `GOMEMLIMIT` if that is less. More requests wait for their turn, in the order in which they came. A request does not count before the proxy tries bunny.net again, or while it waits for the rest of a body above 4 KB; after such a body, it waits for its turn once more. `/health`, `/ready` and the admin API do not wait.

With thousands of requests at the same time, a request can run out of its 30 seconds before its turn, or before the database has answered the lookup of its token. Both APIs then answer `503 Service Unavailable` with a `Retry-After` header, a number of seconds. Nothing was changed, so the request can be sent again. The DNS API answers:

```json
{
  "error": "The request took too long. Nothing was changed. Try again later."
}
```

The admin API answers:

```json
{
  "error": "timeout",
  "message": "The request took too long. Nothing was changed. Try again later."
}
```

The admin API also answers this if the time is over at a later lookup, or before a change of a token or permission is stored. If you see a `503` without many requests, the database may hang: the proxy's log has a line at level `ERROR` for each one.

Large zones and lists need much memory, so with `GOMEMLIMIT` the DNS API reads fewer of them at the same time: one answer of bunny.net above 64 KB (about 140 records) for each 8 MB, and of these one request with answers above 1 MB for each 80 MB, but at least one of both. Without `GOMEMLIMIT`, that is 640 and 64. The others wait and keep their turn, so very many of them (100 with `GOMEMLIMIT=100MiB`) also let the requests for small zones wait. If their time is over they get `503` with `Retry-After` and `Too many requests for large zones at the same time. Nothing was changed. Try again later.`

If the time is over later in a request to the DNS API, the answer is `504`, see [Upstream API Errors](#upstream-api-errors).

If the proxy has its [maximum number of connections](DEPLOYMENT.md#memory) and all are busy, requests on new connections to both APIs also get `503` with `Retry-After`, and `Too many connections. Nothing was changed. Try again later.` in `error`. In the admin API that text is in `message`, and `error` is `too_many_connections`.

### Upstream API Errors

When the proxy receives an error from the bunny.net API:
- **401 Unauthorized** (from bunny) → Returns `502 Bad Gateway` (the proxy's own bunny.net key is invalid, expired or deleted)
- **403 Forbidden** (from bunny) → Returns `502 Bad Gateway` with `the proxy's bunny.net key is not allowed to do this`: the proxy's own bunny.net key lacks a permission or a zone, or may not be used from the proxy's IP address. The proxy's log has the route, the zone, the permissions of which the key needs one, and bunny.net's error key. An admin token also gets the permissions and the zone in the answer; a scoped token does not. If bunny.net's `403` does not say that the key is the cause (it can come from a gateway), the answer to an admin token says so. A `403` always comes from the proxy itself and is about the client's token.
- **404 Not Found** (from bunny) → Returns `404 Not Found`
- **429 Too Many Requests** (from bunny) → Returns `429 Too Many Requests` with `bunny.net limits the number of requests. Wait before you try again.` The request was not carried out (a delete that the proxy repeated after a 5xx may have been, the first time). The answer has a `Retry-After` header if bunny.net sent a valid one of at most one day: a number of seconds or an HTTP date.
- **Other 4xx** (from bunny, e.g. validation errors) → Returns the same status with bunny.net's message. Without a message: `400`, `409`, `413`, `415` and `422` stay, with `bunny.net refused the request (HTTP 400).` and so on; the others become `502 Bad Gateway`
- **5xx** (from bunny), or bunny.net unreachable or the connection breaking → Returns `502 Bad Gateway`. bunny.net's own error text is only in the log at level `debug`. A status below 400 that the endpoint should not have also becomes `502`.
- **3xx** (from bunny) → Returns `502 Bad Gateway`. bunny.net's API does not redirect, and the proxy never follows a redirect, because its bunny.net key would go along. If you see this, check `BUNNY_API_URL`.
- **A single answer larger than 32 MiB** (from bunny) → Returns `502 Bad Gateway`, never a part of the answer. That is about 70,000 records. The limit is for each answer from bunny.net, not for the whole request to the proxy, which can need several (such as all pages of a record list). If a list of zones is too large, ask for fewer zones at a time with `perPage`.
- **A success status, but an answer that is not readable** (from bunny, for example no JSON) → Returns `502 Bad Gateway`. A change was probably applied.
- **Not finished within 30 seconds** → Returns `504 Gateway Timeout`. The 30 seconds are for the whole request to the proxy, including every call it makes to bunny.net (such as all pages of a record list) and its retries. Let your client wait longer than that, for example 45 seconds, or it will miss the answer.
- **Other errors** → Returns `500 Internal Server Error`

**A 502 or 504 does not mean nothing happened.** bunny.net may have applied a change without confirming it: measured against the real API, record additions whose answer timed out had created the record anyway. The message says so:

```json
{
  "error": "bunny.net did not answer in time. If this request changes data, it may have been applied: check before retrying."
}
```

For a scoped token, the proxy reads the zone first, before it changes or deletes a record, or adds one with a limit to names. If that fails, the message says `Nothing was changed.` instead.

The proxy retries reads and deletes itself when bunny.net answers with 5xx: up to 3 times, after 1, 2 and 4 seconds, as far as the 30 seconds allow. It never retries after a timeout, and never retries writes (adding a record twice creates two records). It does not retry after a `429` either: that would hold your request and add load. Before retrying a write, check whether it was applied, for example by listing the records (`GET /dnszone/{zoneID}/records?type=3&search=_acme-challenge`).

---

## API Key Security Best Practices

1. **Never expose API keys** - Store keys securely, never commit to version control
2. **Use scoped keys** - Create keys with minimal required permissions
3. **Limit zones** - Restrict keys to only the zones that need access
4. **Limit actions** - Use only required actions (e.g., just `add_record` and `delete_record` for ACME)
5. **Limit record types** - Restrict to needed types (e.g., just `TXT` for ACME DNS-01)
6. **Limit record names** - For ACME DNS-01, `_acme-challenge` and `_acme-challenge.*`, see [Record names](#record-names)
7. **Rotate regularly** - Delete and recreate keys periodically
8. **Monitor usage** - The log says which token did what, see [Audit Logging](#audit-logging)

---

## Example: ACME Client Setup

The README's [Quick Start](../README.md#quick-start) shows the whole setup: the first admin token, the ID of the zone, and a token that may only add and delete the TXT records for ACME challenges.

For certbot, use [`examples/certbot/bunny-proxy-hook.sh`](../examples/certbot/bunny-proxy-hook.sh): it adds the `_acme-challenge` TXT record for the domain (also subdomains and wildcards), waits for propagation, and removes exactly that record afterwards. The Quick Start and the hook are run as written by the tests in `cmd/bunny-api-proxy/getting_started_test.go`.

---

## Environment Variables

See [Configuration](../README.md#configuration) in the README.

---

## Rate Limiting

The proxy has no limit to the number of requests per second. It does limit [how many it works on at the same time](#too-many-requests-at-the-same-time). A `429` comes from bunny.net, see [Upstream API Errors](#upstream-api-errors): wait before you try again. Listing the zones of a scoped token costs one request to bunny.net per zone; a `429` for one of them gives `429` for the whole list. Consider deploying behind a reverse proxy with rate limiting for production use.

---

## Audit Logging

Every request is logged as JSON, with the ID and name of its token (`token_id`, `token_name`). The log also has:
- Requests with a missing, invalid or expired key
- Requests that a token's permissions do not allow
- Changes of zones, records, tokens and permissions

Each answer has an `X-Request-ID` header. All log lines of that request have the same ID as `request_id`, so give it to the administrator when you report a problem. You can also send your own in the same header: at most 128 letters, digits, `-`, `_` and `.`. Do not put a secret in it.

See [DEPLOYMENT.md](DEPLOYMENT.md#logging-best-practices) for the lines, examples and alerts.

---

## Reference: Official bunny.net API Documentation

For complete specifications of all bunny.net DNS Zone API endpoints (both implemented and future), see the dedicated documentation directory:

- **[Official API Docs](bunny-api-official-docs/)** - All 19 DNS zone endpoints with complete OpenAPI specifications and reference material
- **[OpenAPI Specification](bunny-api-official-docs/openapi-v3.json)** - Machine-readable format for tools and code generation

The proxy implements the DNS zone endpoints shown above. Other bunny.net APIs (pull zones, storage, ...) are out of scope. A new bunny.net DNS endpoint can be integrated by:

1. Adding the endpoint to the proxy's routing configuration
2. Applying permission checks (zone access, allowed actions, record types and names)
3. Forwarding the request to bunny.net's API
4. Returning the scoped response to the client

See the project architecture documentation for details on extending the proxy.

