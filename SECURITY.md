# Security policy

## Report a vulnerability

Please don't open a public issue, pull request or discussion for a security problem. Report it privately through GitHub: [**Security → Report a vulnerability**](https://github.com/kimayatech/yaaf/security/advisories/new).

Include the version or commit, how yaaf was deployed (driver, authentication on or off), steps to reproduce, and what an attacker could gain. Leave out real API keys and customer data.

We'll reply in the private report, work on a fix with you there, and credit you in the advisory unless you'd rather not be named.

## Supported versions

yaaf is in alpha. Security fixes go into `main` and the newest release only.

## What to expect from a deployment

- **Authentication is off by default**, for local development. Anyone who can reach the port is then an admin. Set `YAAF_ENFORCE_AUTH=1` before exposing yaaf to other people.
- **The `process` driver is not a sandbox.** Use `docker` or `gke-gvisor` for agents you don't trust.

[Self-hosting](docs/self-hosting.md) covers both. Bypassing authentication, tenant separation, tool approvals or the sandboxed drivers, and leaking stored credentials to a worker, are vulnerabilities we want to hear about.
