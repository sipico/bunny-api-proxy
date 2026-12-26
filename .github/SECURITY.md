# Security policy

## Supported versions

Only the [latest release](https://github.com/sipico/bunny-api-proxy/releases/latest) gets security fixes. Please check that the problem still exists there.

## Report a vulnerability

Please do not open a public issue or pull request for a vulnerability.

1. Go to the [Advisories page](https://github.com/sipico/bunny-api-proxy/security/advisories) of this repository (tab **Security and quality**, then **Advisories**).
2. Choose **Report a vulnerability**. You need a GitHub account; only you and the maintainers can see the report.
3. Include:
   - the version or image digest, and how the proxy is configured
   - the steps to reproduce the problem
   - what an attacker needs and can do with it
   - your suggested fix, if you have one

Leave out real API keys and tokens. If one was exposed, replace it first.

## What to expect

| Step | Aim |
|---|---|
| Confirmation that we received the report | within 24 hours |
| First assessment | within 72 hours |
| Fix (counted from the first assessment), critical severity (for example: the bunny.net key leaks, code execution) | 1 to 2 days |
| Fix, high (authorization bypass, more rights than a token has) | 3 to 7 days |
| Fix, medium (information disclosure) | 7 to 14 days |
| Fix, low (denial of service, hardening) | 14 to 30 days |

We publish the advisory together with the release that has the fix, and name you in it if you like.

To run the proxy securely, see [docs/SECURITY.md](https://github.com/sipico/bunny-api-proxy/blob/main/docs/SECURITY.md).
