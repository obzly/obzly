# Obzly Helm chart

One chart for every role (Phase 14 item 10a, with the querier tier from 10b). It renders the same
pods as the plain manifests in `deploy/kubernetes/eks/`, so read those READMEs for the reasoning
behind each tier.

| `mode` | What runs |
| --- | --- |
| `ha` (default) | `broker` StatefulSet (NATS JetStream ingest buffer), `api` (UI, REST, OTLP, query coordination), `worker` (Parquet writes, compaction, retention, alert evaluation), `querier` (query executors) |
| `single` | one `SERVICE_MODE=all` pod on a PersistentVolumeClaim |
| `control-plane` | the multi-site control plane |

Postgres and object storage are always yours (RDS/Aurora, Cloud SQL, Azure Database; S3 or any
S3-compatible store, Google Cloud Storage, Azure Blob). Valkey runs in the release unless
`valkey.enabled: false` points at your own.

## Install

```bash
kubectl create namespace obzly
helm install obzly deploy/helm/obzly -n obzly \
  --set config.objectStorageUrl='s3://my-bucket?region=eu-west-1' \
  --set secrets.databaseDsn='host=... user=obzly password=... dbname=obzly port=5432 sslmode=require' \
  --set serviceAccount.annotations.eks\.amazonaws\.com/role-arn=arn:aws:iam::123456789012:role/obzly-s3 \
  --set broker.nodeSelector.karpenter\.sh/capacity-type=on-demand
```

Then find the bootstrap admin's token (`NOTES.txt` prints the command) and open the UI through
`kubectl port-forward` or `ingress.enabled`.

### Object storage

`config.objectStorageUrl` names the bucket. The api, worker and querier pods reach it as their
service account, without keys:

**AWS (IRSA).** The role in `serviceAccount.annotations` needs `s3:PutObject`,
`s3:PutObjectTagging`, `s3:GetObject`, `s3:ListBucket` and `s3:DeleteObject` on the bucket.

**Google Cloud (Workload Identity Federation for GKE).** Grant `roles/storage.objectUser` on the
bucket to an IAM service account and let the Kubernetes one act as it:

```bash
gcloud storage buckets add-iam-policy-binding gs://my-bucket \
  --member=serviceAccount:obzly@example-project.iam.gserviceaccount.com \
  --role=roles/storage.objectUser
gcloud iam service-accounts add-iam-policy-binding obzly@example-project.iam.gserviceaccount.com \
  --member='serviceAccount:example-project.svc.id.goog[obzly/obzly]' \
  --role=roles/iam.workloadIdentityUser
```

```yaml
config:
  objectStorageUrl: gs://my-bucket
serviceAccount:
  annotations:
    iam.gke.io/gcp-service-account: obzly@example-project.iam.gserviceaccount.com
```

Pods stop at start when they get no Google credentials.

**Azure (AKS workload identity).** The cluster needs the OIDC issuer and workload identity enabled.
Grant `Storage Blob Data Contributor` on the container to a managed identity and trust the
service account:

```bash
az role assignment create --assignee-object-id "$IDENTITY_PRINCIPAL_ID" \
  --assignee-principal-type ServicePrincipal --role 'Storage Blob Data Contributor' \
  --scope "$STORAGE_ACCOUNT_ID/blobServices/default/containers/my-container"
az identity federated-credential create --name obzly --identity-name obzly \
  --resource-group my-group --issuer "$AKS_OIDC_ISSUER" \
  --subject system:serviceaccount:obzly:obzly --audiences api://AzureADTokenExchange
```

```yaml
config:
  objectStorageUrl: azblob://my-container?storage_account=myaccount
serviceAccount:
  annotations:
    azure.workload.identity/client-id: 00000000-0000-0000-0000-000000000000   # the identity's
podLabels:
  azure.workload.identity/use: "true"
```

`obzly/obzly` and `obzly:obzly` above are the namespace and the service account
(`<fullname>`); with `serviceAccount.perTier`, trust each tier's account. Keys work too, through
`secrets.extra` (e.g. `AZURE_STORAGE_KEY`). `Storage Blob Data Contributor` may also delete the
container itself: turn on container soft delete, or use a custom role with only the blob `read`,
`write`, `add/action` and `delete` data actions. Account settings worth checking on Google Cloud and
Azure (soft delete, storage class, account type) are in
[docs/configuration.md](../../../docs/configuration.md#object-storage).

### Service accounts

The api, worker and querier tiers (and the single or control-plane pods) share `<fullname>` (or
`serviceAccount.name`), the account an IRSA or Pod Identity trust policy names. Brokers run as
`<fullname>-broker`, without annotations: they never touch object storage. With
`serviceAccount.perTier: true` (ha mode) the api, worker and querier get `<fullname>-api`,
`-worker` and `-querier`, each with `serviceAccount.annotations` merged with
`serviceAccount.tierAnnotations.<tier>` (e.g. a querier role that can only read the bucket); add
those names to the role's trust policy before switching it on. The shared account stays, so pods of
the previous revision keep their credentials while the rollout replaces them.

Obzly never calls the Kubernetes API, so no pod mounts an API token
(`automountServiceAccountToken: false`, Valkey included). IRSA, EKS Pod Identity and Azure workload
identity mount their own token and keep working. Set `serviceAccount.automountToken: true` only for
a sidecar that needs one. With `serviceAccount.create: false` every tier runs as
`serviceAccount.name`, as before.

### Secrets per tier

By default the chart creates the Secrets from `secrets.*`; NATS and querier tokens left empty are
generated on install and kept on upgrade. In ha mode each tier gets a Secret with only the keys it
reads, so a node running a broker never receives the database password:

| Key | api | worker | querier | broker |
| --- | --- | --- | --- | --- |
| `DATABASE_DSN` | yes | yes | yes (cache warm-up lists recent segments) | no |
| `NATS_TOKEN` | yes | yes | yes | yes |
| `QUERIER_TOKEN` | yes, with `querier.enabled` | no | yes | no |
| `VALKEY_PASSWORD` (`secrets.valkeyPassword`, or the bundled Valkey's `<release>-valkey`) | yes | yes | yes | yes (every process connects to Valkey at start) |
| `secrets.extra` keys | by `secrets.extraTiers` (default yes) | by `extraTiers` (default yes) | by `extraTiers` (default yes) | never |

`secrets.extraTiers` narrows an extra key to the tiers that read it, e.g. `GITHUB_CLIENT_SECRET:
[api]` (sign-in runs on api pods), `ALERT_SMTP_PASSWORD: [api, worker]`, while object storage keys
such as `AWS_SECRET_ACCESS_KEY` are read by all three. The tier Secrets are
`<release>-api-secrets`, `-worker-secrets`, `-querier-secrets` and `-broker-secrets`.
`<release>-secrets` still holds every value: it is where generated tokens are kept, and the single
and control-plane pods read it. In ha mode no pod mounts it.

Prefer Secrets you manage (External Secrets, Sealed Secrets, ...)? Either:

- **One Secret:** create it with the keys `DATABASE_DSN`, `NATS_TOKEN` and `QUERIER_TOKEN` (ha
  mode), optionally `VALKEY_PASSWORD` (for an external Valkey), the `GITHUB_*` / `GOOGLE_*` OAuth
  settings and anything else from [`docs/configuration.md`](../../../docs/configuration.md), and set
  `secrets.existingSecret`. api, worker and querier pods read all of it, as before; brokers read
  only `NATS_TOKEN` (and `VALKEY_PASSWORD` for an external Valkey) from it. Their node may still
  fetch the whole Secret, since a pod references it: use one per tier to keep the rest off broker
  nodes.
- **One per tier** (ha mode): `secrets.existingSecretPerTier.api`, `.worker`, `.querier` and
  `.broker`, each holding the keys in the table above. A tier left empty reads
  `secrets.existingSecret`; with neither set for a tier the chart refuses to render. Brokers read
  only `NATS_TOKEN` and `VALKEY_PASSWORD` from theirs.

The chart creates no Secret (only the bundled Valkey's) once any of these is set.

The bundled Valkey requires a password (`valkey.auth.enabled`), generated the same way into
`<release>-valkey` and passed to every Obzly pod, also with `existingSecret`. Valkey reads it from a
config file written at start (never its command line) and runs as its image's non-root user with a
read-only root filesystem (`valkey.podSecurityContext`, `valkey.securityContext`). It keeps no
snapshots and evicts above `valkey.maxmemory` (about 75% of its 512Mi limit; change both together)
instead of being OOM-killed: only keys with a TTL, least recently used first
(`valkey.maxmemoryPolicy: volatile-lru`), so cold query caches go before the leases, rate-limit
counters and delta-metric totals that are refreshed all the time.

NetworkPolicies let only this release's pods reach Valkey (`valkey.networkPolicy`) and the brokers'
client and cluster ports (`broker.networkPolicy`), only api pods the querier result port
(`querier.networkPolicy`), and only `metrics.scrapers` (default: any pod in the cluster) the
metrics ports and the brokers' NATS monitoring port 8222. Set `metrics.scrapers` to your Prometheus
(a `namespaceSelector` and `podSelector`), or an `ipBlock` for a scraper outside the cluster;
kubelet probes are never blocked. They need a CNI that enforces NetworkPolicy.

Obzly containers run as the image's `obzly` user (uid/gid 1000) from the start, with no
privilege escalation, seccomp `RuntimeDefault`, every capability dropped and a read-only root
filesystem (`podSecurityContext`, `securityContext`). `/tmp`, and `/obzly-data` on pods without a
data volume, are emptyDirs, and the UI's `runtime-config.js` is written to `/tmp`
(`RUNTIME_CONFIG_FILE`). `fsGroup: 1000` with `fsGroupChangePolicy: OnRootMismatch` makes volumes
writable by the app; a volume is re-owned once, only when its top directory isn't group 1000 yet.

Upgrading from v1.3.4 or earlier: those containers started as root, chowned `LOGS_DATA_DIR` to
uid 1000 and then dropped to it, so the data on broker, querier and single-mode volumes is already
owned by 1000 and nothing is migrated. A file written into a volume as root by hand (`kubectl cp`,
a debug shell) stays unwritable for the app; chown it to 1000. Values overriding
`podSecurityContext` or `securityContext` replace these defaults as before; the previous behaviour
is `runAsNonRoot`, `runAsUser` and `runAsGroup` null, `readOnlyRootFilesystem: false` and
`capabilities.add: [CHOWN, DAC_OVERRIDE, SETUID, SETGID]`. The image and chart move together: an
older image on this chart can't write `runtime-config.js` to its read-only root filesystem.

## Things to set for production

- `broker.nodeSelector` / `tolerations`: on-demand nodes only. Brokers hold acknowledged batches
  until a worker writes them; size `broker.storage.size` for about an hour of ingest and keep
  three `broker.streamMaxBytes` inside it. `broker.replicas` is 3 (R3 streams, one pod per zone)
  or 1 (no failover); 2 is refused.
- Spreading: brokers spread over zones (`broker.zoneSpread`) and nodes (`broker.hostSpread`), both
  required with a skew of 1. With three or more usable nodes that is one broker per node, so losing
  a node never takes two brokers (and quorum) with it, and a descheduler's `RemoveDuplicates` has
  nothing to evict. One- and two-node clusters still install (all three on one node, or 2+1);
  nodes the brokers can't use (taints they don't tolerate, `broker.nodeSelector`) don't count, which
  needs Kubernetes 1.26 or later. Queriers prefer one per node (`querier.hostSpread`, never blocks
  scheduling). Set either to `false` only if you spread the pods yourself with `affinity`. Pod
  topology constraints replace the scheduler's default node spreading, which is why the chart
  states it. Each broker requests a full CPU; on busy nodes give them
  Guaranteed QoS (`broker.resources` requests equal to limits, CPU included), since a starved
  broker misses heartbeats and moves stream leaders while ingest stalls. Brokers default to a 4Gi
  memory limit: a broker replays its streams' Raft logs into memory when it starts, and one that
  runs out of memory before the replay ends crash-loops. Alert on `obzly_broker_raft_log_bytes`
  well before it reaches a third of the limit; a stuck broker recovers with a higher limit (see
  [the broker runbook](../../../docs/runbooks/broker-memory.md)).
- Zones: with three brokers on Kubernetes 1.31 or later, `api` and `worker` pods use the broker in their own
  zone (`broker.followZone`) and return to it after a broker restart, which saves cross-zone traffic. It only
  helps pods in a zone that has a broker, so run them in the brokers' three zones. Some network plugins need a
  setting to honor a Service's `trafficDistribution`; without it nothing changes.
- Valkey: the bundled one is a single pod without persistence. Ingest rides out a Valkey outage
  (projects and API keys come from each replica's memory, rate limits from its own bucket, shard
  workers keep consuming), but sign-in, live tail, query caches and leader-locked tasks wait for
  it. For production set `valkey.enabled: false` and point `valkey.external` at a managed Valkey
  or Redis with automatic failover behind one endpoint (ElastiCache Multi-AZ, Azure Cache for
  Redis), or keep the bundled one on an on-demand node.
- `config.trustedProxies`: your load balancer's CIDRs, so client IPs are real.
- `tls.otlpGrpc.secretName`: a `kubernetes.io/tls` Secret (e.g. from cert-manager) when OTLP/gRPC
  on 4317 is reachable without a TLS-terminating proxy; plaintext otherwise.
  `tls.queryResults.secretName` (`tls.crt`, `tls.key`, `ca.crt`) encrypts the querier result port;
  its certificate must cover `tls.queryResults.serverName` (default
  `<fullname>-querier.<namespace>.svc`) as a DNS name. Renewed certificates apply without a restart.
- `tls.broker.secretName`: TLS between the brokers and their clients - see [Broker TLS](#broker-tls).
- `api.autoscaling` and `querier.autoscaling` (HPA on CPU), `querier.networkPolicy` (needs a CNI
  that enforces NetworkPolicy), `metrics.serviceMonitor` (a Prometheus Operator PodMonitor for
  every tier).
- Queriers run as many fragments at once, and give their DuckDB as many threads, as their CPU
  limit (`querier.resources`, rounded up, at least 2); `querier.concurrency` and `querier.threads`
  set them.
- Postgres connections: each pod keeps up to 20 (`database.maxOpenConns`, per tier with
  `api.database`, `worker.database`, ...), so `max_connections` must exceed 20 times the replicas
  of every tier. Statements are cancelled after 5 minutes (`database.statementTimeoutSeconds`).
- Pod memory: the defaults suit a small Site. Size `api` up (4-8 GiB, requests equal to limits)
  when users run SQL mode over long windows; each `api` replica runs the SQL queries it receives.
  See [`docs/MEMORY_AND_SIZING.md`](../../../docs/MEMORY_AND_SIZING.md) for sizes per tier, the
  memory gate (`QUERY_MEMORY_FRACTION`) and the metrics to watch.
- `config.extra` for any other setting, e.g. `QUERY_MAX_SCAN_GB`, or `SITE_ID`,
  `CONTROL_PLANE_ISSUER` to enroll the Site in a control plane.

## Broker TLS

Off by default: NATS traffic (ingest batches, query fragments, live tail) stays inside the
release's pods, behind `broker.networkPolicy` and `NATS_TOKEN`. `tls.broker.secretName` turns on
TLS 1.2+ on the brokers' client port (4222) and on the routes between them (6222), from a Secret
with `tls.crt`, `tls.key` and `ca.crt`. Brokers present their certificate to each other on routes
and verify the peer against `ca.crt`; api, worker and querier pods mount only `ca.crt` and refuse a
broker it didn't sign. The certificate needs both server auth and client auth usages and covers
the Service clients dial and every route host. A cert-manager example for release `obzly` in
namespace `obzly`:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: obzly-broker-tls
  namespace: obzly
spec:
  secretName: obzly-broker-tls
  issuerRef: {name: obzly-ca, kind: Issuer}   # a CA issuer, so ca.crt is filled in
  usages: [server auth, client auth]
  dnsNames:
    - obzly-broker.obzly.svc
    - obzly-broker.obzly.svc.cluster.local
    - "*.obzly-broker-headless.obzly.svc"
    - "*.obzly-broker-headless.obzly.svc.cluster.local"
```

`tls.broker.clientSecretName` adds client certificates: a Secret (`tls.crt`, `tls.key`) from the
same CA that api, worker and querier pods present, and brokers then require (`NATS_TLS_VERIFY_CLIENTS`;
the token is still checked). Renewed certificates (the broker's and the client's) apply to new
connections without a restart; a new CA is read when pods restart.

**Turning it on (or off) on a running release** isn't a seamless rolling change: TLS and plaintext
brokers can't route to each other, and TLS brokers refuse plaintext clients. A plain `helm
upgrade` converges (brokers roll one at a time, clients reconnect as their pods are replaced), but
while the brokers are mixed the cluster is split and loses its quorum for about one broker
restart, and old pods can't publish. The shortest pause is to restart every broker at once right
after the upgrade:

```bash
helm upgrade obzly deploy/helm/obzly -n obzly -f values.yaml --set tls.broker.secretName=obzly-broker-tls
kubectl -n obzly delete pod -l app.kubernetes.io/instance=obzly,app.kubernetes.io/component=broker
```

Ingest answers errors (collectors retry) for the minute or two the brokers take to come back;
acknowledged batches stay on their volumes. Pick a quiet hour.

## Visitor data (RUM)

Optional. Visitors' browsers load the RUM script from Obzly and send their data to it, so a few
paths must be reachable from the internet. Which ones, and what the load balancer must not do, is in
[Publishing RUM to website visitors](../../README.md#publishing-rum-to-website-visitors).

If Obzly itself is public, add the RUM host to the chart's Ingress; Obzly answers only the RUM paths
on it:

```yaml
config:
  rumPublicHosts: rum.example.com
ingress:
  enabled: true
  hosts:
    - host: obzly.example.com
    - host: rum.example.com
```

If Obzly is private (VPN, internal load balancer), leave the chart's Ingress as it is, set
`config.rumPublicHosts`, and apply a second Ingress on a public load balancer. `obzly` is the
release's Service (`kubectl get svc`). The annotations are for the AWS Load Balancer Controller; with
another one, use its own and set up TLS as it expects. Visitors need HTTPS: a page on `https` can't
load the script over `http`.

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: obzly-rum
  annotations:
    alb.ingress.kubernetes.io/scheme: internet-facing
    alb.ingress.kubernetes.io/target-type: ip # the chart's Service is ClusterIP
    alb.ingress.kubernetes.io/listen-ports: '[{"HTTPS":443}]'
    alb.ingress.kubernetes.io/certificate-arn: <your certificate>
    alb.ingress.kubernetes.io/healthcheck-path: /api/v1/system/ready # not /system/health: it fails on every pod while Postgres is down
spec:
  ingressClassName: alb
  # No defaultBackend and no rule without a host: other names must not reach Obzly.
  rules:
    - host: rum.example.com
      http:
        paths:
          - {path: /rum/v1, pathType: Prefix, backend: {service: {name: obzly, port: {name: http}}}}
          # A control plane. On a single install or a Site use /v1/rum instead.
          - {path: /ingest, pathType: Prefix, backend: {service: {name: obzly, port: {name: http}}}}
```

## Settings and operations

- Any setting from [`docs/configuration.md`](../../../docs/configuration.md) goes in
  `config.extra` (or `secrets.extra` for credentials), for example:
  ```yaml
  config:
    extra:
      ALERT_EGRESS_DENYLIST: 172.20.0.0/16
  ```
  Email (SMTP) and notification channels are set up in Obzly settings, not here.
- `config.publicUrl`: the address users reach Obzly at, for MCP clients' OAuth.
- A control plane serves SCIM at `/scim/v2` for your identity provider; keep it reachable through
  the Ingress if you provision users that way.
- After a Postgres restore, reconcile the catalog with the bucket
  ([backup-restore runbook](../../../docs/runbooks/backup-restore.md)):
  `kubectl -n obzly exec deploy/obzly-worker -- ./main reconcile`.

## Architectures

Releases from v0.47.0 are published for `linux/arm64` and `linux/amd64`, so the chart pins no
architecture. Earlier releases are arm64 only: on amd64 nodes use v0.47.0 or later (the chart's
default), or add `nodeSelector: {kubernetes.io/arch: arm64}` for an older tag.

## Not in v1

Migration Job (the app migrates at startup under a lock), in-cluster Postgres (CNPG) and
Valkey operator modes, `small` / `medium` / `enterprise` presets (item 11's capacity model).
