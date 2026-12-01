#!/usr/bin/env bash
# Pins the Dockerfile's DB-IP Lite database (GEOIP_MONTH, GEOIP_SHA256) to
# the current month, the way its GeoIP stage checks it: SHA-256 of the
# decompressed .mmdb. Used by .github/workflows/geoip-pin.yml; also runs
# locally from the repo root.
#
#   .github/scripts/update-geoip-pin.sh [Dockerfile]
#
# Writes month=, sha256= and changed= to $GITHUB_OUTPUT when it is set.
set -euo pipefail

dockerfile="${1:-Dockerfile}"
month=$(date -u +%Y-%m)
name="dbip-country-lite-${month}.mmdb.gz"

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }
sha1() { if command -v sha1sum >/dev/null; then sha1sum "$1"; else shasum -a 1 "$1"; fi | cut -d' ' -f1; }

# Exactly one of each, or the edit below could miss or hit the wrong line.
[ "$(grep -cE '^ARG GEOIP_MONTH=[0-9]{4}-[0-9]{2}$' "$dockerfile")" = 1 ] &&
  [ "$(grep -cE '^ARG GEOIP_SHA256=[0-9a-f]{64}$' "$dockerfile")" = 1 ] ||
  { echo "expected one ARG GEOIP_MONTH and one ARG GEOIP_SHA256 line in $dockerfile" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --retry 3 --retry-delay 5 -o "$tmp/dbip.mmdb.gz" "https://download.db-ip.com/free/${name}"
gunzip -c "$tmp/dbip.mmdb.gz" > "$tmp/dbip.mmdb"

# A truncated or wrong file must never become the pin: it has to be a
# country database, and its SHA1 must be the one DB-IP's download page lists
# for this month (the check the Dockerfile comment asks for by hand).
LC_ALL=C grep -qa 'DBIP-Country-Lite' "$tmp/dbip.mmdb" ||
  { echo "${name} isn't a DB-IP Lite country database" >&2; exit 1; }
curl -fsSL --retry 3 --retry-delay 5 -o "$tmp/page.html" "https://db-ip.com/db/download/ip-to-country-lite"
sum1=$(sha1 "$tmp/dbip.mmdb")
grep -qF "$name" "$tmp/page.html" && grep -qF "$sum1" "$tmp/page.html" ||
  { echo "SHA1 ${sum1} of ${name} isn't on db-ip.com's download page; check it by hand (see the Dockerfile)" >&2; exit 1; }

sum256=$(sha256 "$tmp/dbip.mmdb")
sed -E -e "s/^ARG GEOIP_MONTH=.*/ARG GEOIP_MONTH=${month}/" \
  -e "s/^ARG GEOIP_SHA256=.*/ARG GEOIP_SHA256=${sum256}/" "$dockerfile" > "$tmp/Dockerfile"
grep -qx "ARG GEOIP_MONTH=${month}" "$tmp/Dockerfile" && grep -qx "ARG GEOIP_SHA256=${sum256}" "$tmp/Dockerfile" ||
  { echo "failed to update $dockerfile" >&2; exit 1; }

changed=false
if ! cmp -s "$tmp/Dockerfile" "$dockerfile"; then
  cat "$tmp/Dockerfile" > "$dockerfile" # keeps the file's mode
  changed=true
fi
echo "GEOIP_MONTH=${month} GEOIP_SHA256=${sum256} (changed: ${changed})"
if [ -n "${GITHUB_OUTPUT:-}" ]; then
  { echo "month=${month}"; echo "sha256=${sum256}"; echo "changed=${changed}"; } >> "$GITHUB_OUTPUT"
fi
