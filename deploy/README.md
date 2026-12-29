# Deployment

Three supported ways to run Obzly, depending on your target:

- **[`docker/`](docker/)** - Docker Compose: one VM (app, Postgres, Valkey), the HA shape with
  every role, and multi-site examples. What [`install-obzly.sh`](../install-obzly.sh) automates,
  or set up by hand for more control.
- **[`helm/obzly/`](helm/obzly/)** - the Helm chart: a Site (`mode: ha` with brokers, `api`,
  `worker` and `querier`, or `mode: single`) or a control plane, on any Kubernetes. Postgres and
  object storage are yours; Valkey can run in the release.
- **[`kubernetes/eks/`](kubernetes/eks/)** - plain manifests for `kubectl apply -k`, written for
  AWS EKS with a Graviton nodepool, externally-hosted Postgres, and S3 access via IRSA.

Also here:

- **[`helm/obzly-probe/`](helm/obzly-probe/)** - the Synthetics probe (`obzly-probe`) as a probe
  group: 3 replicas sharing one token by default, spread across zones, with a service account for
  IRSA or Azure workload identity when it scans cloud connections, and
  `browsers.chromium.enabled` for a browser container that runs browser monitors (see
  [`../docs/SYNTHETICS.md`](../docs/SYNTHETICS.md)).
- **[`cloud/`](cloud/)** - read-only CloudFormation and Bicep templates for cloud connections; the
  wizard in Settings → Cloud connections fills them in.

Images are published for `linux/amd64` and `linux/arm64` (from v0.47.0). Every setting is in
[`../docs/configuration.md`](../docs/configuration.md); backups, DR and upgrades are in
[`../docs/runbooks/`](../docs/runbooks/). See each folder's own README for setup steps.

To monitor Obzly itself (Prometheus `/metrics` on `METRICS_ADDR`, SLO alert rules, a Grafana
dashboard), see [`observability/`](observability/).

## Scaling out

Every setup starts as one app process (`SERVICE_MODE=all`). The same image also runs each role on
its own: `api` (UI, query API, ingest), `worker` (writing, compaction, retention), `broker` (the
NATS JetStream ingest buffer) and `querier` (query executors). See the main README's
"Enterprise-grade logging and monitoring" section for what each role does,
[`docker/`](docker/) for the HA Compose file, and the Helm chart or
[`kubernetes/eks/ha/`](kubernetes/eks/ha/) for Kubernetes. Running more than one replica needs
object storage (`OBJECT_STORAGE_URL`).

## Publishing RUM to website visitors

Optional, only for [real user monitoring](../docs/RUM.md). Visitors' browsers must reach these paths,
and nothing else of Obzly:

| Path | Method | Where |
| --- | --- | --- |
| `/rum/v1/*` | `GET` | The script, wherever the data goes |
| `/ingest/<siteId>/v1/rum`, `/ingest/<siteId>/v1/rum/config` | `POST`, `GET`, `OPTIONS` | A control plane, for the Sites with *Visitor data (RUM)* turned on |
| `/v1/rum`, `/v1/rum/config` | `POST`, `GET`, `OPTIONS` | A single install, or a Site that visitors reach directly |

1. Use a host name of its own, for example `rum.example.com`, and set `RUM_PUBLIC_HOSTS` to it (Helm:
   `config.rumPublicHosts`). On that host Obzly answers these paths and `/api/v1/system/health`;
   everything else, sign-in included, is `404`.
2. **On a public load balancer, route only that host name to Obzly.** Obzly goes by the host name in
   the request, which the sender chooses. If the load balancer passes on any host name (a default
   backend, a `*` rule, a catch-all server), a stranger can ask for Obzly's own name and reach
   sign-in. Answer every other name at the load balancer. Limiting it to the paths above as well is a
   good second lock.
   Its own health check should ask for `/api/v1/system/ready` by the instance's address, not with the
   RUM host name (a `404` there). `/api/v1/system/health` also fails while Postgres is down, on every
   instance at once.
3. Pass the `Host` header on unchanged, or send the original in `X-Forwarded-Host`.
4. Set `TRUSTED_PROXIES` to the load balancer's CIDRs. Otherwise all visitors look like one address,
   share its rate limit, and have no country.
5. Use HTTPS, and exclude these paths from WAF rules that challenge browsers or block unknown sites:
   the data comes from other websites' pages. A rule that limits how many requests arrive is fine, and
   the way to stop a flood ([limits](../docs/RUM.md#limits)).

An nginx example for a control plane:

```nginx
server {                       # any other name: no answer
    listen 443 ssl default_server;
    ssl_reject_handshake on;
}
server {
    listen 443 ssl;
    server_name rum.example.com;
    ssl_certificate     /etc/nginx/tls/rum.crt;
    ssl_certificate_key /etc/nginx/tls/rum.key;
    client_max_body_size 64k;

    location /rum/v1/ { proxy_pass http://127.0.0.1:4005; include /etc/nginx/obzly-proxy.conf; }
    # A single install: location ~ ^/v1/rum(/config)?$
    location ~ ^/ingest/[^/]+/v1/rum(/config)?$ {
        proxy_pass http://127.0.0.1:4005;
        include /etc/nginx/obzly-proxy.conf;
    }
    location / { return 404; }
}
# obzly-proxy.conf:
#   proxy_set_header Host $host;
#   proxy_set_header X-Forwarded-For $remote_addr;
#   proxy_set_header X-Forwarded-Proto https;
```

To check it from outside: `https://rum.example.com/` and `https://rum.example.com/api/v1/users/me`
must be `404`, and so must (or fail to connect) a request that asks this load balancer for Obzly's
own name: `curl --connect-to obzly.example.com:443:rum.example.com:443 https://obzly.example.com/`.

## Multi-site (control plane + Sites)

Optional (ARCHITECTURE.md "Multi-site: control plane and Sites") - one
centrally-deployed control plane (UI + identity) fronting one or more
independently-deployed Sites, each still just a normal single-site
deployment from the list above with a few extra env vars set. Every
Site-facing file above documents its own commented multi-site block:

- Docker: [`docker/docker-compose.multisite.yml.example`](docker/docker-compose.multisite.yml.example)
  is a full local reference (control plane + a Site, one compose file);
  [`docker/docker-compose.control-plane.yml.example`](docker/docker-compose.control-plane.yml.example)
  is the production shape for a standalone control plane. Enroll an
  EXISTING `docker-compose.yml`/`docker-compose.ha.yml` install as a Site by
  uncommenting its own multi-site env block instead of switching files.
  `install-obzly.sh --help`-equivalent env vars: `OBZLY_ROLE=control-plane`
  (with `PUBLIC_URL`) or `OBZLY_ROLE=site` (with `SITE_ID`/
  `CONTROL_PLANE_ISSUER`).
- Kubernetes: the Helm chart's `mode: control-plane`, or
  [`kubernetes/eks/control-plane/`](kubernetes/eks/control-plane/), a separate Kustomization
  for the control plane. A Site enrolls through the chart's `config.extra` (`SITE_ID`,
  `CONTROL_PLANE_ISSUER`), or by the "Enroll as a Site" section of `kubernetes/eks/`'s and
  `kubernetes/eks/ha/`'s READMEs.
