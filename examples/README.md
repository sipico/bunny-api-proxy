# Example Files

[docs/DEPLOYMENT.md](../docs/DEPLOYMENT.md) explains how to install the proxy with these files, and also backup, upgrades, monitoring and troubleshooting.

| File | For | How to use it |
|------|-----|---------------|
| [`../docker-compose.yml`](../docker-compose.yml) | Docker Compose, reachable from this machine only | [Docker Compose](../docs/DEPLOYMENT.md#docker-compose) |
| [`docker-compose.traefik.yml`](docker-compose.traefik.yml) | Docker Compose with Traefik: HTTPS, an allow list for `/admin` and rate limits | [Docker Compose with a reverse proxy](../docs/DEPLOYMENT.md#production-docker-compose-with-reverse-proxy) |
| [`systemd/bunny-api-proxy.service`](systemd/bunny-api-proxy.service) | Linux without Docker, also a Raspberry Pi with a 64-bit OS | [systemd service](../docs/DEPLOYMENT.md#pattern-2-systemd-service-bare-metal). For HTTPS, add [nginx](../docs/DEPLOYMENT.md#pattern-3-nginx-reverse-proxy) |
| [`kubernetes/`](kubernetes/) | Kubernetes, with HTTPS from Traefik and cert-manager | [Kubernetes](../docs/DEPLOYMENT.md#pattern-1-kubernetes-deployment) |
| [`certbot/bunny-proxy-hook.sh`](certbot/bunny-proxy-hook.sh) | Certificates from Let's Encrypt with a scoped token | [README](../README.md#3-get-certificates-acme-dns-01) |

After the installation, [create your tokens](../docs/DEPLOYMENT.md#initial-setup). `.env.example` in the root of the repository has [all settings of the proxy itself](../docs/DEPLOYMENT.md#configuration-reference).
