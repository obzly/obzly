# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub: the repository's **Security** tab →
**Report a vulnerability**. Don't open a public issue or pull request for a security problem.

Include what you can of: the affected version (`Settings → Upgrade status`, or the image tag), the
deployment shape (single container, HA, control plane), steps to reproduce, and the impact you
expect. We aim to acknowledge a report within three working days and to agree a disclosure date
with you once a fix is ready.

## Supported versions

Fixes go into the latest release. Upgrade to it to receive them - releases are cut from `main`
and published as `ghcr.io/obzly/obzly:<version>` for `linux/amd64` and `linux/arm64`; the
[upgrade runbook](docs/runbooks/upgrade.md) lists any release that needs action.

## Verifying a release

From v1.2.5, the release workflow ([`.github/workflows/release.yml`](.github/workflows/release.yml),
run on a `vX.Y.Z` tag) signs what it publishes with keyless [Sigstore](https://www.sigstore.dev)
signatures: there is no long-lived key, the signing certificate names this repository's release
workflow and the tag, and every signature is recorded in the public Rekor transparency log. It
publishes:

- **Images** `ghcr.io/obzly/obzly` and `ghcr.io/obzly/obzly-probe`: a cosign signature on the
  multi-platform index digest, a GitHub build provenance attestation, and, inside the index, an
  SPDX SBOM and a SLSA provenance (`mode=max`) for each platform.
- **Release files**: `checksums.txt` (SHA-256 of every other file) with its signature bundle
  `checksums.txt.sigstore.json`; build provenance attestations for the probe binaries, the
  installers, the systemd unit, the browser's Compose file and seccomp profile, and `checksums.txt`; SPDX SBOMs of the probe binaries
  (`obzly-probe_linux_*.spdx.json`), also attested.

The commands use [cosign](https://docs.sigstore.dev/cosign/system_config/installation/) v3 or
later and, optionally, the [GitHub CLI](https://cli.github.com) (`gh attestation verify` needs
`gh auth login`).

An image (by tag, or better by the digest you deploy):

```bash
VERSION=v1.2.5
cosign verify "ghcr.io/obzly/obzly:${VERSION}" \
  --certificate-identity-regexp '^https://github\.com/obzly/obzly/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify "oci://ghcr.io/obzly/obzly:${VERSION}" --repo obzly/obzly \
  --signer-workflow obzly/obzly/.github/workflows/release.yml --source-ref "refs/tags/${VERSION}"
# One platform's SBOM (inside the index the cosign signature covers):
docker buildx imagetools inspect "ghcr.io/obzly/obzly:${VERSION}" \
  --format '{{ json (index .SBOM "linux/amd64").SPDX }}'
```

The same works for `ghcr.io/obzly/obzly-probe`. To accept exactly one release, pass
`--certificate-identity "https://github.com/obzly/obzly/.github/workflows/release.yml@refs/tags/${VERSION}"`
instead of the regexp.

The VM installer, or any other release file, before running it:

```bash
VERSION=v1.2.5
curl -fsSL --remote-name-all \
  "https://github.com/obzly/obzly/releases/download/${VERSION}/"{checksums.txt,checksums.txt.sigstore.json,install-obzly.sh}
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/obzly/obzly/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing checksums.txt
gh attestation verify install-obzly.sh --repo obzly/obzly   # optional: its build provenance
sudo bash install-obzly.sh
```

The probe's `install.sh` checks the binary against `checksums.txt` and verifies the `checksums.txt`
signature with `cosign`; without `cosign` on the `PATH` it installs nothing (from v1.3.5).
`OBZLY_PROBE_SKIP_SIGNATURE=1` skips the signature and checks only `checksums.txt`, e.g. for a
release older than v1.2.5. A probe binary's SBOM:
`gh attestation verify obzly-probe_linux_amd64 --repo obzly/obzly --predicate-type https://spdx.dev/Document/v2.3`.

## Scope

In scope: the Obzly server (every `SERVICE_MODE`), its web UI, the published image and the
deployment files in [`deploy/`](deploy/). Out of scope: your own Postgres, Valkey, object storage,
identity provider and reverse proxy - though a way Obzly could be made to misuse them is in scope.

## Hardening notes for operators

- Keep the metrics port (`METRICS_ADDR`, `:9464`) and the query executors' result port (`:4319`)
  internal; the Kubernetes manifests and Helm chart do (a NetworkPolicy for the executors). The
  result port is plaintext gRPC; executors run only fragments signed with `QUERIER_TOKEN`, so use
  a long random value, different from `NATS_TOKEN`.
- Give Valkey a password and keep it and the NATS brokers (`:4222`) reachable only from Obzly:
  Valkey holds the API-key cache, token revocations and Live Tail. The Helm chart does both by
  default (`valkey.auth`, `valkey.networkPolicy`, `broker.networkPolicy`).
- The server sends a script-restricting `Content-Security-Policy` (scripts only from its own
  origin). A reverse proxy that injects scripts or rewrites `index.html` has to allow for it.
- Set `TRUSTED_PROXIES` to your load balancer's addresses, never `0.0.0.0/0`. Only those peers'
  `X-Forwarded-For/Host/Proto` are honoured; set `PUBLIC_URL` too, so OAuth/MCP metadata and
  invite links never depend on request headers.
- Restrict alert webhooks with `ALERT_EGRESS_DENYLIST` (e.g. your cluster's service range).
- `/api/v1` request bodies are capped at `API_MAX_BODY_MB` (5 MiB); raise it only if an API
  client needs larger requests.
- Encrypt database backups with a key held outside the database: they contain `secret_keys`, the
  root of trust for sessions, SSO secrets and MFA seeds ([backup runbook](docs/runbooks/backup-restore.md#key-material-secret_keys)).
- Admin accounts must use MFA. An SSO connector's MFA trust decides when its sign-ins skip
  Obzly's: `off` (never, the default), `amr` (only when the ID token's `amr` shows a second factor)
  or `always` (every sign-in through it - only for a provider that requires MFA for every user).
  Changes are audit-logged; password sign-ins always need Obzly's MFA.
