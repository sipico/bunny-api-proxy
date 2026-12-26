# Use It with Your Tools

A tool can use the proxy if you can set the address of the bunny.net API in it. Then give it two things:

- the address of the proxy instead of `https://api.bunny.net`
- a token of the proxy instead of a bunny.net key

If the tool runs on another machine, put HTTPS in front of the proxy ([DEPLOYMENT.md](DEPLOYMENT.md#production-docker-compose-with-reverse-proxy)) and use that address. Otherwise everyone on the way can read the token.

## Which tools work

Checked on 2026-12-26. "Tried" means that we ran it with a scoped token against the proxy and our mock of bunny.net, not against the real bunny.net. "Only read" means that we only looked at its source code.

**Release 2026.12.1 of the proxy is too old for two of them:** with a scoped token, Terraform and `dns record update` of bunny.net's CLI fail there with `Only an admin token may set these fields`. Use a newer release, or the `latest` image.

| Tool | Setting for the address | Status |
|------|-------------------------|--------|
| certbot | `BUNNY_PROXY_URL` of [our hook](../examples/certbot/bunny-proxy-hook.sh) | The hook is tried by our tests, without certbot itself. See [below](#certbot) |
| [bunny.net's CLI](https://github.com/BunnyWay/cli) (`@bunny.net/cli`) | `BUNNYNET_API_URL`, or `api_url` in the profile | Tried with 0.25.1. See [below](#bunnynets-cli) |
| [bunny.net's Terraform provider](https://github.com/BunnyWay/terraform-provider-bunnynet) | `BUNNYNET_API_URL`, or `api_url` | Tried with 0.21.1 and Terraform 1.17.3. See [below](#terraform) |
| [built-fast/bunny-cli](https://github.com/built-fast/bunny-cli) (unofficial) | `BUNNY_API_URL`, with the token in `BUNNY_API_KEY` | Tried with commit `c48451c`: list zones; list, add, update and delete records. The address setting is meant for its own tests and is not in its documentation. The proxy itself reads variables with the same two names, so set them in another shell than the one that starts the proxy |
| [BunnyWay/external-dns-bunny](https://github.com/BunnyWay/external-dns-bunny) (Kubernetes) | `BUNNYNET_API_URL` | Only read. Its authors call it work in progress and unsupported; last change March 2025 |

The bunny.net support of these tools **cannot use the proxy** without a change, because `https://api.bunny.net` is fixed in the source code (only read):

- **Certificates:** [lego](https://github.com/go-acme/lego) and what is built on it, such as Traefik; [acme.sh](https://github.com/acmesh-official/acme.sh); [certbot-dns-bunny](https://github.com/mwt/certbot-dns-bunny); [libdns/bunny](https://github.com/libdns/bunny), which Caddy uses; the cert-manager webhooks of [aardbol](https://github.com/aardbol/cert-manager-webhook-bunny) and [cvandesande](https://github.com/cvandesande/cert-manager-webhook-bunny)
- **DNS records:** [DNSControl](https://github.com/DNSControl/dnscontrol), [octodns-bunny](https://github.com/relkian/octodns-bunny), [ddns-updater](https://github.com/qdm12/ddns-updater), the external-dns webhooks of [contaimlabs](https://github.com/contaimlabs/external-dns-bunny-webhook) and [MengiCloud](https://github.com/MengiCloud/external-dns-bunny-webhook)

## A token for the examples

The examples use `PROXY`, `ADMIN_TOKEN` and `ZONE_ID` from the [Quick Start](../README.md#quick-start), and the zone `example.com`. Create a token that may add, update and delete `A` and `TXT` records in this zone:

```bash
export BUNNYNET_API_URL=$PROXY
export BUNNYNET_API_KEY=$(curl -sf -X POST "$PROXY/admin/api/tokens" \
  -H "AccessKey: $ADMIN_TOKEN" -H "Content-Type: application/json" \
  -d "{\"name\": \"tools\", \"is_admin\": false, \"zones\": [$ZONE_ID],
       \"actions\": [\"add_record\", \"update_record\", \"delete_record\"],
       \"record_types\": [\"A\", \"TXT\"]}" | jq -r .token)
echo "Token: $BUNNYNET_API_KEY"
```

Both the CLI and Terraform read these two variables. **Always set both.** With only the token, they send it to bunny.net instead of the proxy, unless the address is in your Terraform file. The names start with `BUNNYNET`; `BUNNY_API_KEY` is the bunny.net key of the proxy itself.

These tools read the records together with the zone (`GET /dnszone/{zoneID}`). Every token may do that for its zones and sees the records of its record types and, if it is limited to them, [names](API.md#record-names), so the examples need no action for reading. A tool that uses the separate list of records (`GET /dnszone/{zoneID}/records`) needs `list_records`.

## bunny.net's CLI

```bash
npm install -g @bunny.net/cli

bunny dns zone list
bunny dns record add example.com www A 192.0.2.1
bunny dns record list example.com
```

A record type that the token does not have is refused with `Forbidden`:

```bash
bunny dns record add example.com blog CNAME example.net
```

The CLI then advises you to run `bunny login`. **Do not do that:** it saves a key of bunny.net itself and removes the address of the proxy from your profile. Without `BUNNYNET_API_URL`, the CLI then goes around the proxy. Give the token the missing permission instead.

To change or remove a record, use its ID from the list:

```bash
bunny dns record update example.com 12345 --value 192.0.2.2
bunny dns record remove example.com 12345
```

| Command | The token needs |
|---------|-----------------|
| `dns zone list`, `dns zone show`, `dns record list` | Any permission for the zone |
| `dns record add` | `add_record` and the record type |
| `dns record update` | `update_record` and the record type |
| `dns record remove` | `delete_record` and the record type |
| Create, delete or change a zone, scan (`dns record scan`), import, export, DNSSEC, statistics | An admin token |

The commands for other products of bunny.net (storage, scripts, apps and so on) do not work: the proxy is only for DNS.

You do not need `bunny login`. To keep the settings, write them in `~/.config/bunnynet.json` yourself, because `bunny login` does not save the address:

```json
{
  "profiles": {
    "default": {
      "api_key": "your-proxy-token",
      "api_url": "http://localhost:8080"
    }
  }
}
```

**With this file, set both variables or neither.** If only `BUNNYNET_API_KEY` is set, the CLI ignores the whole profile, also `api_url`, and sends the token to bunny.net. Only you should be able to read it: `chmod 600 ~/.config/bunnynet.json`.

## Terraform

Save this as `main.tf`. With the two variables above, no key has to be in the file. You can also set the address in the file, with `api_url = "http://localhost:8080"` in a `provider "bunnynet"` block.

```terraform
terraform {
  required_providers {
    bunnynet = {
      source  = "BunnyWay/bunnynet"
      version = "~> 0.21.1"
    }
  }
}

data "bunnynet_dns_zone" "example" {
  domain = "example.com"
}

resource "bunnynet_dns_record" "home" {
  zone  = data.bunnynet_dns_zone.example.id
  name  = "home"
  type  = "A"
  value = "192.0.2.1"
  ttl   = 300
}
```

```bash
terraform init
terraform apply
```

- **The token needs all three actions**, `add_record`, `update_record` and `delete_record`, and every record type in your configuration. The provider updates each record directly after it adds it. Without `update_record`, `terraform apply` fails, but the record stays in the zone and Terraform does not know about it.
- **Give the token a new record type before you use it.** To change the type of a record, Terraform usually deletes it and adds a new one. If the token does not have the new type, the old record is gone and the new one is refused.
- **Zones need an admin token**: a scoped token can use `data "bunnynet_dns_zone"`, but not `resource "bunnynet_dns_zone"`.
- Some fields of a record are only for admin tokens, such as `pullzone_id` and `accelerated`. See [API.md](API.md#put-dnszonezoneidrecords).

## certbot

[`bunny-proxy-hook.sh`](../examples/certbot/bunny-proxy-hook.sh) adds the TXT record for a certificate and removes it afterwards. Its token needs only `add_record`, `delete_record` and `TXT`. Also limit it to the names of the challenges with `"record_names": ["_acme-challenge", "_acme-challenge.*"]`, like the one in the Quick Start. The [README](../README.md#3-get-certificates-acme-dns-01) has the commands.
