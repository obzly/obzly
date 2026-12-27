{{- define "obzly.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "obzly.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else if contains (include "obzly.name" .) .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "obzly.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Selector labels for one tier: (dict "root" $ "component" "api") */}}
{{- define "obzly.selectorLabels" -}}
app.kubernetes.io/name: {{ include "obzly.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "obzly.labels" -}}
{{ include "obzly.selectorLabels" . }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- end -}}

{{- define "obzly.image" -}}
{{- printf "%s:%s" .Values.image.repository (default (printf "v%s" .Chart.AppVersion) .Values.image.tag) -}}
{{- end -}}

{{/* The shared account (api, worker, querier unless serviceAccount.perTier). */}}
{{- define "obzly.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "obzly.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* One tier's account: (dict "root" $ "tier" "api"). The broker gets its own,
without annotations: it never touches object storage. */}}
{{- define "obzly.tierServiceAccountName" -}}
{{- $sa := .root.Values.serviceAccount -}}
{{- $fullname := include "obzly.fullname" .root -}}
{{- if not $sa.create -}}
{{- include "obzly.serviceAccountName" .root -}}
{{- else if eq .tier "broker" -}}
{{- printf "%s-broker" $fullname -}}
{{- else if and (eq .root.Values.mode "ha") $sa.perTier (has .tier (list "api" "worker" "querier")) -}}
{{- printf "%s-%s" $fullname .tier -}}
{{- else -}}
{{- include "obzly.serviceAccountName" .root -}}
{{- end -}}
{{- end -}}

{{/* The chart-created Secret holding every credential: single and
control-plane pods read it; in ha mode it keeps the generated tokens and
each tier reads its own Secret cut from it. */}}
{{- define "obzly.secretName" -}}
{{- printf "%s-secrets" (include "obzly.fullname" .) -}}
{{- end -}}

{{/* Non-empty when the chart creates the Secrets: neither
secrets.existingSecret nor (ha mode) an existingSecretPerTier entry is set. */}}
{{- define "obzly.createsSecrets" -}}
{{- $own := .Values.secrets.existingSecret -}}
{{- if eq .Values.mode "ha" -}}
{{- range $tier, $name := (.Values.secrets.existingSecretPerTier | default dict) -}}
{{- if $name }}{{ $own = $name }}{{ end -}}
{{- end -}}
{{- end -}}
{{- if not $own }}true{{ end -}}
{{- end -}}

{{/* The Secret one tier's pods read: (dict "root" $ "tier" "api"). */}}
{{- define "obzly.tierSecretName" -}}
{{- $secrets := .root.Values.secrets -}}
{{- if include "obzly.createsSecrets" .root -}}
{{- if eq .root.Values.mode "ha" -}}
{{- printf "%s-%s-secrets" (include "obzly.fullname" .root) .tier -}}
{{- else -}}
{{- include "obzly.secretName" .root -}}
{{- end -}}
{{- else -}}
{{- $perTier := "" -}}
{{- if eq .root.Values.mode "ha" -}}
{{- $perTier = get ($secrets.existingSecretPerTier | default dict) .tier | default "" -}}
{{- end -}}
{{- required (printf "secrets.existingSecret or secrets.existingSecretPerTier.%s is required" .tier) (default $secrets.existingSecret $perTier) -}}
{{- end -}}
{{- end -}}

{{- define "obzly.natsUrl" -}}
{{- printf "nats://%s-broker.%s.svc:4222" (include "obzly.fullname" .) .Release.Namespace -}}
{{- end -}}

{{/* "true" when api and worker pods should use the broker in their zone: several
brokers, and a Kubernetes whose Services have trafficDistribution. */}}
{{- define "obzly.followZone" -}}
{{- if and .Values.broker.followZone (ge (int .Values.broker.replicas) 3) (semverCompare ">=1.31-0" .Capabilities.KubeVersion.Version) -}}
true
{{- end -}}
{{- end -}}

{{- define "obzly.jetstreamReplicas" -}}
{{- if ge (int .Values.broker.replicas) 3 }}3{{ else }}1{{ end -}}
{{- end -}}

{{/* Pod-level settings for one tier: (dict "root" $ "tier" .Values.api "component" "api") */}}
{{- define "obzly.podSpec" -}}
serviceAccountName: {{ include "obzly.tierServiceAccountName" (dict "root" .root "tier" .component) }}
automountServiceAccountToken: {{ .root.Values.serviceAccount.automountToken }}
{{- with .root.Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .root.Values.podSecurityContext }}
securityContext:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with (default .root.Values.nodeSelector .tier.nodeSelector) }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with (default .root.Values.tolerations .tier.tolerations) }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with (default .root.Values.affinity .tier.affinity) }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* Pod template metadata for one tier. */}}
{{- define "obzly.podMetadata" -}}
labels:
  {{- include "obzly.selectorLabels" . | nindent 2 }}
  {{- /* Not on brokers: they never touch object storage. */}}
  {{- if ne .component "broker" }}
  {{- with .root.Values.podLabels }}
  {{- range $label := list "name" "instance" "component" }}
  {{- if hasKey $.root.Values.podLabels (printf "app.kubernetes.io/%s" $label) }}
  {{- fail (printf "podLabels can't set app.kubernetes.io/%s: Services and Deployments select pods by it" $label) }}
  {{- end }}
  {{- end }}
  {{- toYaml . | nindent 2 }}
  {{- end }}
  {{- end }}
annotations:
  checksum/config: {{ include (print .root.Template.BasePath "/configmap.yaml") .root | sha256sum }}
  {{- if and .root.Values.metrics.enabled .root.Values.metrics.podAnnotations .metrics }}
  prometheus.io/scrape: "true"
  prometheus.io/port: {{ .root.Values.metrics.port | quote }}
  prometheus.io/path: /metrics
  {{- end }}
  {{- with .root.Values.podAnnotations }}
  {{- toYaml . | nindent 2 }}
  {{- end }}
{{- end -}}

{{/* The image, pull policy, config and secrets of one tier's obzly container:
(dict "root" $ "tier" "api"). The broker reads only NATS_TOKEN and
VALKEY_PASSWORD (broker.yaml). */}}
{{- define "obzly.containerBase" -}}
image: {{ include "obzly.image" .root }}
imagePullPolicy: {{ .root.Values.image.pullPolicy }}
{{- with .root.Values.securityContext }}
securityContext:
  {{- toYaml . | nindent 2 }}
{{- end }}
envFrom:
  - configMapRef:
      name: {{ include "obzly.fullname" .root }}-config
  {{- if ne .tier "broker" }}
  - secretRef:
      name: {{ include "obzly.tierSecretName" . }}
  {{- end }}
  {{- if include "obzly.valkeyAuth" .root }}
  {{- /* Last, so its VALKEY_PASSWORD wins over one in an existingSecret. */}}
  - secretRef:
      name: {{ include "obzly.fullname" .root }}-valkey
  {{- end }}
{{- end -}}

{{/* Non-empty when the bundled Valkey requires a password. */}}
{{- define "obzly.valkeyAuth" -}}
{{- if and .Values.valkey.enabled .Values.valkey.auth.enabled }}true{{ end -}}
{{- end -}}

{{/* Ingress from this release's pods only (NetworkPolicy peer). */}}
{{- define "obzly.releasePods" -}}
- podSelector:
    matchLabels:
      app.kubernetes.io/name: {{ include "obzly.name" . }}
      app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* The HTTP tier's probes. Startup runs migrations and waits up to 9 minutes
for the brokers to accept the ingest streams: while a broker rebuilt a full
stream, new pods given 3.5 minutes restarted again and again, where waiting
holds the rollout with the old pods serving. */}}
{{- define "obzly.httpProbes" -}}
startupProbe:
  httpGet:
    path: /api/v1/system/health
    port: http
  periodSeconds: 5
  failureThreshold: 120
readinessProbe:
  httpGet:
    path: /api/v1/system/ready
    port: http
  periodSeconds: 10
livenessProbe:
  httpGet:
    path: /api/v1/system/live
    port: http
  periodSeconds: 15
  failureThreshold: 3
{{- end -}}

{{- define "obzly.metricsPort" -}}
{{- if .Values.metrics.enabled -}}
- name: metrics
  containerPort: {{ .Values.metrics.port }}
{{- end -}}
{{- end -}}

{{/* OTLP/gRPC TLS (tls.otlpGrpc) for a pod serving 4317; each part empty when off. */}}
{{- define "obzly.otlpTlsEnv" -}}
{{- if .Values.tls.otlpGrpc.secretName -}}
- name: OTLP_GRPC_TLS_CERT_FILE
  value: /etc/obzly/otlp-grpc-tls/tls.crt
- name: OTLP_GRPC_TLS_KEY_FILE
  value: /etc/obzly/otlp-grpc-tls/tls.key
{{- end -}}
{{- end -}}

{{/* A directory mount, not subPath: a subPath mount never sees a renewed Secret. */}}
{{- define "obzly.otlpTlsMount" -}}
{{- if .Values.tls.otlpGrpc.secretName -}}
- name: otlp-grpc-tls
  mountPath: /etc/obzly/otlp-grpc-tls
  readOnly: true
{{- end -}}
{{- end -}}

{{- define "obzly.otlpTlsVolume" -}}
{{- if .Values.tls.otlpGrpc.secretName -}}
- name: otlp-grpc-tls
  secret:
    secretName: {{ .Values.tls.otlpGrpc.secretName }}
{{- end -}}
{{- end -}}

{{/* The name api pods verify querier certificates against (tls.queryResults). */}}
{{- define "obzly.queryResultsServerName" -}}
{{- default (printf "%s-querier.%s.svc" (include "obzly.fullname" .) .Release.Namespace) .Values.tls.queryResults.serverName -}}
{{- end -}}

{{/* Broker TLS (tls.broker) on a NATS client (api, worker, querier); each part empty when off. */}}
{{- define "obzly.brokerClientTlsEnv" -}}
{{- if .Values.tls.broker.secretName -}}
- name: NATS_TLS_CA_FILE
  value: /etc/obzly/broker-tls-ca/ca.crt
{{- with .Values.tls.broker.clientSecretName }}
- name: NATS_TLS_CLIENT_CERT_FILE
  value: /etc/obzly/broker-client-tls/tls.crt
- name: NATS_TLS_CLIENT_KEY_FILE
  value: /etc/obzly/broker-client-tls/tls.key
{{- end }}
{{- end -}}
{{- end -}}

{{- define "obzly.brokerClientTlsMount" -}}
{{- if .Values.tls.broker.secretName -}}
- name: broker-tls-ca
  mountPath: /etc/obzly/broker-tls-ca
  readOnly: true
{{- if .Values.tls.broker.clientSecretName }}
- name: broker-client-tls
  mountPath: /etc/obzly/broker-client-tls
  readOnly: true
{{- end }}
{{- end -}}
{{- end -}}

{{/* Clients mount only the brokers' CA, never their key. */}}
{{- define "obzly.brokerClientTlsVolume" -}}
{{- if .Values.tls.broker.secretName -}}
- name: broker-tls-ca
  secret:
    secretName: {{ .Values.tls.broker.secretName }}
    items:
      - key: ca.crt
        path: ca.crt
{{- with .Values.tls.broker.clientSecretName }}
- name: broker-client-tls
  secret:
    secretName: {{ . }}
    items:
      - key: tls.crt
        path: tls.crt
      - key: tls.key
        path: tls.key
{{- end }}
{{- end -}}
{{- end -}}

{{/* The read-only root filesystem's writable /tmp (temporary files and
runtime-config.js, RUNTIME_CONFIG_FILE in the ConfigMap) for an obzly
container; dataDir adds /obzly-data for a pod without a data volume. */}}
{{- define "obzly.scratchMounts" -}}
- name: tmp
  mountPath: /tmp
{{- if .dataDir }}
- name: data
  mountPath: /obzly-data
{{- end }}
{{- end -}}

{{- define "obzly.scratchVolumes" -}}
- name: tmp
  emptyDir: {}
{{- if .dataDir }}
- name: data
  emptyDir: {}
{{- end }}
{{- end -}}

{{/* DATABASE_* pool settings for one tier's pods: (dict "root" $ "tier"
.Values.api). The tier's database block wins over the shared one; empty
values keep the app's defaults. Empty when nothing is set. */}}
{{- define "obzly.databaseEnv" -}}
{{- $settings := merge (dict) (.tier.database | default dict) (.root.Values.database | default dict) -}}
{{- $names := dict "maxOpenConns" "DATABASE_MAX_OPEN_CONNS" "maxIdleConns" "DATABASE_MAX_IDLE_CONNS" "connMaxLifetimeSeconds" "DATABASE_CONN_MAX_LIFETIME_SECONDS" "connMaxIdleSeconds" "DATABASE_CONN_MAX_IDLE_SECONDS" "statementTimeoutSeconds" "DATABASE_STATEMENT_TIMEOUT_SECONDS" -}}
{{- $lines := list -}}
{{- range $key := keys $names | sortAlpha -}}
{{- $value := toString (get $settings $key) -}}
{{- if and $value (ne $value "<nil>") -}}
{{- $lines = append $lines (printf "- name: %s\n  value: %s" (get $names $key) ($value | quote)) -}}
{{- end -}}
{{- end -}}
{{- join "\n" $lines -}}
{{- end -}}
