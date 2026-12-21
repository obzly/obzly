#!/bin/sh
# Installs obzly-probe on Linux (amd64/arm64) as a systemd service.
#
#   curl -fsSL <release>/install.sh | sudo OBZLY_CONTROL_PLANE_URL=https://obzly.example.com \
#     OBZLY_PROBE_TOKEN=obz_prb_... sh
#
# OBZLY_PROBE_VERSION picks a release (default: the latest); OBZLY_RELEASES
# is where releases are downloaded from; OBZLY_PROBE_ENV_ALLOW is written to
# the service's environment file. OBZLY_PROBE_CHROMIUM_PATH names a Chromium,
# Chrome or Edge installed here, for browser monitors.
#
# checksums.txt must be signed by obzly/obzly's release workflow (releases
# from v1.2.5), checked with cosign: without cosign on the PATH nothing is
# installed. OBZLY_PROBE_SKIP_SIGNATURE=1 skips the signature (only the
# checksums are checked), e.g. for an older release or a host without cosign.
set -eu

: "${OBZLY_CONTROL_PLANE_URL:?set OBZLY_CONTROL_PLANE_URL to the control plane address}"
: "${OBZLY_PROBE_TOKEN:?set OBZLY_PROBE_TOKEN to the token shown when the probe was added}"
RELEASES="${OBZLY_RELEASES:-https://github.com/obzly/obzly/releases}"

if [ -n "${OBZLY_PROBE_CHROMIUM_PATH:-}" ] && [ ! -x "$OBZLY_PROBE_CHROMIUM_PATH" ]; then
  echo "no browser at $OBZLY_PROBE_CHROMIUM_PATH: install Chromium first, or leave OBZLY_PROBE_CHROMIUM_PATH out" >&2
  exit 1
fi
[ "$(id -u)" -eq 0 ] || { echo "run as root (sudo)" >&2; exit 1; }
command -v systemctl >/dev/null || { echo "systemd is required; use the Docker image otherwise" >&2; exit 1; }

case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

if [ -n "${OBZLY_PROBE_VERSION:-}" ]; then
  version="${OBZLY_PROBE_VERSION#v}"
  base="$RELEASES/download/v$version"
else
  base="$RELEASES/latest/download"
  version=latest
fi

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT
echo "Downloading obzly-probe ($version, linux/$arch)..."
curl -fsSL -o "$workdir/checksums.txt" "$base/checksums.txt"
curl -fsSL -o "$workdir/obzly-probe" "$base/obzly-probe_linux_$arch"
curl -fsSL -o "$workdir/obzly-probe.service" "$base/obzly-probe.service"

# The signature ties checksums.txt, and so everything below, to the release
# workflow rather than to whoever serves the download: a changed download
# can come with a matching checksums.txt.
issuer=https://token.actions.githubusercontent.com
workflow=https://github.com/obzly/obzly/.github/workflows/release.yml
if [ "${OBZLY_PROBE_SKIP_SIGNATURE:-}" = 1 ]; then
  echo "Not checking the checksums.txt signature (OBZLY_PROBE_SKIP_SIGNATURE=1)"
elif command -v cosign >/dev/null; then
  curl -fsSL -o "$workdir/checksums.txt.sigstore.json" "$base/checksums.txt.sigstore.json" || {
    echo "this release has no checksums.txt signature (releases before v1.2.5 don't); set OBZLY_PROBE_SKIP_SIGNATURE=1 to install it anyway" >&2
    exit 1
  }
  if [ "$version" = latest ]; then
    identity="--certificate-identity-regexp=^https://github\.com/obzly/obzly/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+\$"
  else
    identity="--certificate-identity=$workflow@refs/tags/v$version"
  fi
  cosign verify-blob --bundle "$workdir/checksums.txt.sigstore.json" "$identity" \
    --certificate-oidc-issuer "$issuer" "$workdir/checksums.txt" ||
    { echo "checksums.txt isn't signed by the obzly/obzly release workflow, not installing" >&2; exit 1; }
else
  echo "cosign not found, so the release signature can't be checked: install cosign" \
    "(https://docs.sigstore.dev/cosign/system_config/installation/), or set" \
    "OBZLY_PROBE_SKIP_SIGNATURE=1 to install checking only checksums.txt" >&2
  exit 1
fi

# Both run as root-installed code, so neither is installed unless it matches
# the release's checksums.txt.
verify() { # verify <local file> <name in checksums.txt>
  expected=$(grep " \*\{0,1\}$2\$" "$workdir/checksums.txt" | cut -d' ' -f1 || true)
  actual=$(sha256sum "$1" | cut -d' ' -f1)
  [ -n "$expected" ] && [ "$expected" = "$actual" ] || { echo "checksum mismatch for $2, not installing" >&2; exit 1; }
}
verify "$workdir/obzly-probe" "obzly-probe_linux_$arch"
verify "$workdir/obzly-probe.service" obzly-probe.service

install -m 0755 "$workdir/obzly-probe" /usr/local/bin/obzly-probe
id obzly-probe >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin obzly-probe

umask 077
cat > /etc/obzly-probe.env <<CONFIG
OBZLY_CONTROL_PLANE_URL=$OBZLY_CONTROL_PLANE_URL
OBZLY_PROBE_TOKEN=$OBZLY_PROBE_TOKEN
# Monitors' \${env:NAME} placeholders read OBZLY_SECRET_* variables set here,
# and the names OBZLY_PROBE_ENV_ALLOW lists (comma-separated, a trailing *
# is a prefix); never OBZLY_PROBE_*, AWS_*, AZURE_* or GOOGLE_*.
OBZLY_PROBE_ENV_ALLOW=${OBZLY_PROBE_ENV_ALLOW:-}
# The browser of browser monitors; none when empty.
OBZLY_PROBE_CHROMIUM_PATH=${OBZLY_PROBE_CHROMIUM_PATH:-}
CONFIG
chmod 0600 /etc/obzly-probe.env

# JavaScript engines write the code they run, and Chromium's sandbox needs its
# own namespaces: only a probe with a browser gets this.
override=/etc/systemd/system/obzly-probe.service.d/browser.conf
if [ -n "${OBZLY_PROBE_CHROMIUM_PATH:-}" ]; then
  mkdir -p "${override%/*}"
  (umask 022 && printf '[Service]\nMemoryDenyWriteExecute=false\n' > "$override")
  chmod 0755 "${override%/*}"
else
  rm -f "$override"
fi

install -m 0644 "$workdir/obzly-probe.service" /etc/systemd/system/obzly-probe.service
systemctl daemon-reload
systemctl enable --now obzly-probe
systemctl restart obzly-probe
echo "obzly-probe $(/usr/local/bin/obzly-probe version) is running: journalctl -u obzly-probe -f"
