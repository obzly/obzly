#!/usr/bin/env bash
# Starts the probe and its browser as deploy/probe/compose.browser.yaml ships them, and checks what the
# probe says about the browser, that it finds it again after either restarts, and that the browser
# tests pass against it:
#
#   .github/scripts/test-browser-sidecar.sh <probe image> [<compiled internal/synthetics/browser test>]
#
# No control plane is needed: the browser is tested at start, whatever the config poll gets.
set -euo pipefail

image="${1:?usage: $0 <probe image> [<test binary>]}"
tests="${2:+$(cd "$(dirname "$2")" && pwd)/$(basename "$2")}"
source="$(cd "$(dirname "$0")/../.." && pwd)/deploy/probe"
directory=$(mktemp -d)
cp "$source/compose.browser.yaml" "$source/seccomp-browser.json" "$directory/"
printf 'OBZLY_CONTROL_PLANE_URL=http://127.0.0.1:9\nOBZLY_PROBE_TOKEN=obz_prb_test\n' > "$directory/.env"
cd "$directory"

override() { # override [<more of services.chromium>]
  {
    printf 'services:\n  probe:\n    image: %s\n' "$image"
    # The browser tests use ::1 as an address that must stay out of reach.
    printf '    sysctls: {net.ipv6.conf.lo.disable_ipv6: 0}\n'
    [ $# -eq 0 ] || printf '%b' "$1"
  } > override.yaml
}
compose() { docker compose -p obzly-probe-test -f compose.browser.yaml -f override.yaml "$@"; }
trap 'compose down -v --timeout 2 > /dev/null 2>&1; rm -r "$directory"' EXIT

expect() { # expect <what> <text> [<times>]: the probe logs text, at least so many times
  local count=0
  for _ in $(seq 90); do
    count=$(compose logs --no-log-prefix probe 2>&1 | grep -cF -- "$2" || true)
    if [ "$count" -ge "${3:-1}" ]; then
      echo "ok: $1"
      return
    fi
    sleep 1
  done
  echo "failed: $1 (expected \"$2\")" >&2
  compose logs >&2
  exit 1
}

override
compose up -d --quiet-pull
expect "the browser works, with its sandbox" "Browser checks are on"
compose restart --timeout 2 probe 2> /dev/null
expect "the browser follows a restarted probe" "Browser checks are on" 2
if [ -n "$tests" ]; then
  # Skipped: the tests that read the chart and Compose file, which aren't in this container.
  docker run --rm --network "container:$(compose ps -q probe)" -e OBZLY_TEST_BROWSER_URL=http://127.0.0.1:9223 \
    -v "$(dirname "$tests"):/tests:ro" debian:bookworm-slim \
    "/tests/$(basename "$tests")" -test.timeout 5m -test.skip ChartAndComposeFile
fi
compose down -v --timeout 2 2> /dev/null

override '  chromium:\n    security_opt: !override [no-new-privileges:true]\n'
compose up -d 2> /dev/null
expect "without our seccomp profile there is no browser, never an unsandboxed one" "no browser answers"
compose down -v --timeout 2 2> /dev/null

override '    environment: {OBZLY_PROBE_CHROMIUM_URL: "http://127.0.0.1:9224"}\n  chromium:\n    command: [--headless, --no-sandbox, --enable-automation, --remote-debugging-port=9224, --user-data-dir=/tmp/profile]\n'
compose up -d 2> /dev/null
expect "a browser without its sandbox is refused" "the browser runs without its sandbox"
