# ========= BUILD FRONTEND =========
# --platform=$BUILDPLATFORM: static JS/HTML/CSS output isn't
# architecture-specific, so this stage should always run natively on
# whatever's actually building the image, not under QEMU emulation for
# the target platform (CI's GitHub-hosted runners are amd64, building
# linux/arm64 - see ci-release.yml). Without this, `npm run build` reruns
# under emulation, and esbuild's own native binary is genuinely flaky
# there - hit a real "[vite:esbuild] The service was stopped: write
# EPIPE" crash testing this, not just slow. Still correct even now that
# CI only targets one non-native platform (arm64) rather than a matrix -
# it's "run this stage natively" either way. BUILDPLATFORM is a global
# arg buildx predefines automatically, no explicit ARG declaration
# needed.
FROM --platform=$BUILDPLATFORM node:26.15.1-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS frontend-build

WORKDIR /frontend

# Add version for the frontend build
ARG APP_VERSION=dev
ENV VITE_APP_VERSION=$APP_VERSION

COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci
COPY frontend/ ./

# Copy .env.production.example to .env
RUN if [ -f .env.production.example ]; then \
    cp .env.production.example .env; \
    else \
    echo "Error: .env.production.example not found" && exit 1; \
    fi

# Also builds the RUM browser script (dist/rum/v1/) and fails when it is over
# its size limit.
RUN npm run build

# .br and .gz copies of the build's text files: the server sends those
# instead of gzipping every response again (backend/cmd/frontend_static.go).
COPY scripts/precompress-frontend.mjs /precompress-frontend.mjs
RUN node /precompress-frontend.mjs dist

# ========= BUILD BACKEND =========
# Backend build stage, always on the build machine's own architecture:
# the target's binary is cross-compiled, never built under emulation (the
# CI runner is arm64, and a CGO build under QEMU is several times slower).
# DuckDB is linked through CGO, so a target other than the build machine
# needs its C/C++ cross toolchain; duckdb-go-bindings ships prebuilt static
# libraries for linux-amd64 and linux-arm64.
#
# Pinned to bookworm, as is the runtime stage (glibc 2.36): a CGO binary
# built against a newer glibc fails there with "GLIBC_2.38 not found"
# (seen after the Phase 6 rebuild). Bookworm's cross toolchains target the
# same glibc.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS backend-build

ARG TARGETOS
ARG TARGETARCH
ARG BUILDARCH

RUN set -e; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      case "$TARGETARCH" in \
        amd64) pkgs="g++-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
        arm64) pkgs="g++-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
        *) echo "unsupported TARGETARCH $TARGETARCH" >&2; exit 1 ;; \
      esac; \
      apt-get update && apt-get install -y --no-install-recommends $pkgs && rm -rf /var/lib/apt/lists/*; \
    fi

# swag only runs here.
RUN go install github.com/swaggo/swag/cmd/swag@v1.16.6

# Set working directory
WORKDIR /app

# Install Go dependencies
COPY backend/go.mod backend/go.sum ./
RUN go mod download

# goose runs in the image (migrations at startup), so it's built for the
# target; pure Go. Built in a module of its own to give it the app's Postgres
# driver: both connect with DATABASE_DSN, and goose's releases pin an older one.
RUN set -e; \
    pgx=$(go list -m -f '{{.Version}}' github.com/jackc/pgx/v5); \
    mkdir /goose; cd /goose; \
    go mod init goose-build; \
    go get github.com/pressly/goose/v3/cmd/goose@v3.30.2 "github.com/jackc/pgx/v5@$pgx"; \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /go/bin/goose github.com/pressly/goose/v3/cmd/goose

# Create required directories for embedding
RUN mkdir -p /app/ui/build

# Copy frontend build output for embedding
COPY --from=frontend-build /frontend/dist /app/ui/build

# Generate Swagger documentation
COPY backend/ ./
RUN swag init -d . -g cmd/main.go -o swagger

# Compile the backend. CGO_ENABLED=1 for DuckDB (internal/storage/segments);
# natively the image's own gcc, otherwise the cross toolchain above.
# disable_grpc_modules leaves out the Cloud Storage client's gRPC transport
# (gs:// uses HTTP), 20 MB of the binary.
RUN set -e; \
    cc=gcc; cxx=g++; \
    if [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      case "$TARGETARCH" in \
        amd64) cc=x86_64-linux-gnu-gcc; cxx=x86_64-linux-gnu-g++ ;; \
        arm64) cc=aarch64-linux-gnu-gcc; cxx=aarch64-linux-gnu-g++ ;; \
      esac; \
    fi; \
    CC=$cc CXX=$cxx CGO_ENABLED=1 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -tags disable_grpc_modules -o /app/main ./cmd


# ========= GEOIP DATABASE =========
# DB-IP Lite country (https://db-ip.com, CC BY 4.0): Web analytics looks
# visitor IPs up in it when it summarises an hour (the UI shows the
# attribution the licence asks for, see NOTICE). Any GeoIP2-Country
# compatible .mmdb can replace it at runtime (WEB_ANALYTICS_GEOIP_DB), and
# a missing file only turns the Countries panel off.
# Pinned to one month and the SHA-256 of its decompressed .mmdb: DB-IP
# publishes no checksum file, only a SHA1 on its download page. It keeps
# just the current and previous month online, so bump both at least every
# other month (a gone month fails the build):
#   m=$(date -u +%Y-%m); curl -fsSL "https://download.db-ip.com/free/dbip-country-lite-$m.mmdb.gz" | gunzip > dbip.mmdb
#   sha1sum dbip.mmdb     # must equal SHA1SUM on db-ip.com/db/download/ip-to-country-lite
#   sha256sum dbip.mmdb   # -> GEOIP_SHA256, $m -> GEOIP_MONTH
# .github/workflows/geoip-pin.yml does this on the 3rd of each month and opens a PR.
# GEOIP_OPTIONAL=true builds without the database when it can't be
# downloaded or doesn't match (e.g. offline builds) instead of failing.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS geoip

ARG GEOIP_MONTH=2026-12
ARG GEOIP_SHA256=83d74f5ddede7aa8a842e4025318f5428e06db969593a9210b92c80b17c09c1d
ARG GEOIP_OPTIONAL=false

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

RUN set -eu; \
    mkdir -p /geoip; \
    url="https://download.db-ip.com/free/dbip-country-lite-${GEOIP_MONTH}.mmdb.gz"; \
    if curl -fsSL --retry 3 --retry-delay 5 -o /tmp/dbip.mmdb.gz "$url" && \
       gunzip -c /tmp/dbip.mmdb.gz > /tmp/dbip.mmdb && \
       echo "${GEOIP_SHA256}  /tmp/dbip.mmdb" | sha256sum -c -; then \
      mv /tmp/dbip.mmdb /geoip/dbip-country-lite.mmdb; \
      echo "dbip-country-lite-${GEOIP_MONTH}" > /geoip/VERSION; \
    fi; \
    rm -f /tmp/dbip.mmdb.gz /tmp/dbip.mmdb; \
    if [ ! -s /geoip/dbip-country-lite.mmdb ]; then \
      if [ "$GEOIP_OPTIONAL" = "true" ]; then \
        echo "Building without a GeoIP database: Web analytics shows no countries" >&2; \
      else \
        echo "DB-IP Lite ${GEOIP_MONTH} could not be downloaded or doesn't match GEOIP_SHA256; DB-IP keeps only the last two months, see the comment above to bump it" >&2; exit 1; \
      fi; \
    fi

# ========= RUNTIME =========
# Postgres, OpenSearch and Valkey used to be installed and orchestrated
# inside this image (see git history if you need the old approach). That's
# gone along with OpenSearch itself (ARCHITECTURE.md's Phase 2 storage
# engine rewrite — logs live in local Parquet files, no separate search
# service to run) and Postgres/Valkey are now external services the app
# connects to via DATABASE_DSN/VALKEY_HOST (docker-compose.yml.example),
# matching how local dev already worked. This image now holds only the app
# itself.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# Add version metadata to runtime image
ARG APP_VERSION=dev
LABEL org.opencontainers.image.version=$APP_VERSION
ENV APP_VERSION=$APP_VERSION

# Set production mode for Docker containers
ENV ENV_MODE=production

# ca-certificates: outbound HTTPS (OAuth providers, optional object storage).
# curl: container HEALTHCHECK.
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*

# A non-root user to run the app as (SECURITY_REVIEW.md #23: "container
# runs as root") - previously nothing here ever dropped root, so a
# container-escape-class bug in anything this process touches (the CGO
# DuckDB engine parsing untrusted Parquet-adjacent input, a future
# dependency vulnerability, ...) would hand an attacker root inside the
# container for free, one less thing standing between that and the host.
# Fixed uid/gid 1000 (not `useradd`'s next-available default) so it's
# predictable across rebuilds and matches the common convention other
# widely-used images (e.g. node:*) already use. The container still
# STARTS as root (no static USER instruction here) - start.sh below fixes
# up LOGS_DATA_DIR's ownership and drops to this user itself before ever
# running the app, so an existing deployment's root-owned data needs no
# manual chown on upgrade; a bind mount replaces whatever this image has
# at that path, which is why that happens at start rather than here.
# Root at start is only for Docker Compose and `docker run`: the Kubernetes
# manifests run as 1000 from the start (fsGroup makes volumes writable) with
# a read-only root filesystem, and set RUNTIME_CONFIG_FILE to a path in /tmp.
RUN groupadd --system --gid 1000 obzly && \
    useradd --system --uid 1000 --gid obzly --no-create-home --shell /usr/sbin/nologin obzly

WORKDIR /app

# Copy Goose from build stage (installed via go install to /go/bin) — the
# app shells out to it at startup to run migrations against DATABASE_DSN.
COPY --from=backend-build /go/bin/goose /usr/local/bin/goose

# Copy app binary
COPY --from=backend-build /app/main .

# Copy go.mod for BackendRootPath detection
COPY backend/go.mod ./go.mod

# Copy migrations directory
COPY backend/migrations ./migrations

# Copy UI files
COPY --from=backend-build /app/ui/build ./ui/build

# The licence and the notices of what the image includes.
COPY LICENSE NOTICE ./

# DB-IP Lite country database (CC BY 4.0) for Web analytics, at
# WEB_ANALYTICS_GEOIP_DB's default path.
COPY --from=geoip /geoip ./geoip

# Non-secret defaults only (no DSN or passwords): those come from the
# deployment, so a missing one fails at startup.
COPY backend/.env.production.example /app/.env

# The runtime-config.js generator lives as a real script file (scripts/
# generate-runtime-config.sh), not inlined into the heredoc below - see
# that file's own doc comment for why: this COPY's heredoc does its own
# build-time variable/backslash substitution, and getting a nested
# escaping scheme through that correctly is easy to get subtly, silently
# wrong (confirmed firsthand while fixing this).
COPY scripts/generate-runtime-config.sh /app/generate-runtime-config.sh
RUN chmod +x /app/generate-runtime-config.sh

# Create startup script: inject runtime frontend config (only known at
# container start, e.g. OAuth client IDs) then hand off to the app, which
# runs its own migrations and connects to DATABASE_DSN/VALKEY_HOST itself.
COPY <<EOF /app/start.sh
#!/bin/bash
set -e

echo "Generating runtime configuration..."
/app/generate-runtime-config.sh

echo "Starting Obzly..."

# Drop root only after making the data directory writable for uid 1000: a
# fresh bind mount is root-owned, and so are files from images that ran as
# root. With --user or a Kubernetes runAsUser there's nothing to fix up.
# Only LOGS_DATA_DIR itself (every signal, cache and the embedded broker live
# under it) is chowned, never its parent: the mount may also hold another
# container's data (the old standalone layout kept pgdata and valkey-data in
# it), and a recursive chown there takes Postgres's files away from it.
if [ "\$(id -u)" = "0" ]; then
    DATA_DIR="\${LOGS_DATA_DIR:-/obzly-data/segments}"
    if [ -n "\$DATA_DIR" ] && [ "\$DATA_DIR" != "/" ]; then
        mkdir -p "\$DATA_DIR"
        chown -R obzly:obzly "\$DATA_DIR"
    fi
    exec setpriv --reuid=obzly --regid=obzly --clear-groups ./main
fi

exec ./main
EOF

RUN chmod +x /app/start.sh

# /app (binary, UI, migrations, goose) stays root-owned, so the app can't
# overwrite its own code. The runtime user owns only the data directory and
# runtime-config.js, which start.sh regenerates on every start (also when
# the container is run as uid 1000 from the start; with a read-only root
# filesystem RUNTIME_CONFIG_FILE moves it to a writable path).
RUN mkdir -p /obzly-data && touch /app/ui/build/runtime-config.js && \
    chown obzly:obzly /app/ui/build/runtime-config.js && \
    chown -R obzly:obzly /obzly-data

# Main HTTP port (UI, API, OTLP/HTTP). HTTP_PORT overrides the port itself,
# not this declaration - update both if you change it.
EXPOSE 4005
# OTLP gRPC logs receiver (ARCHITECTURE.md, Phase 3) - separate listener
# from the main HTTP port above, since gRPC and Gin can't share one
# net.Listener. OTLP_GRPC_PORT overrides the port itself, not this
# declaration - update both if you change it.
EXPOSE 4317
# Prometheus /metrics (internal; METRICS_ADDR, default :9464, "off" disables).
# Don't publish it on a public load balancer.
EXPOSE 9464

# Health check. Not /system/health, which fails while Postgres is down: Swarm
# would replace every replica, though ingest goes on without it for a while.
HEALTHCHECK --interval=5s --timeout=5s --start-period=60s --retries=30 \
    CMD curl -f "http://localhost:${HTTP_PORT:-4005}/api/v1/system/ready" || exit 1

# Volume for the logs storage engine's local (hot-tier) Parquet segments —
# see LOGS_DATA_DIR in docker-compose.yml.example.
VOLUME ["/obzly-data"]

ENTRYPOINT ["/app/start.sh"]
CMD []
