{{- define "obzly-probe.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "obzly-probe.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "obzly-probe.image" -}}
{{- $tag := .Values.image.tag | default (printf "v%s" .Chart.AppVersion) -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}

{{- define "obzly-probe.secretName" -}}
{{- default (include "obzly-probe.fullname" .) .Values.existingSecret -}}
{{- end -}}

{{- define "obzly-probe.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "obzly-probe.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/* Keeps pages behind the probe's proxy; the probe refuses a browser without them. The same list as
SharedArgs (backend/internal/synthetics/browser) and deploy/probe/compose.browser.yaml: a test compares. */}}
{{- define "obzly-probe.chromiumArgs" -}}
- --headless
- --remote-debugging-port=9223
- --user-data-dir=/tmp/profile
- --proxy-server=http://127.0.0.1:9
- '--proxy-bypass-list=<-loopback>'
- --enable-automation
- --no-first-run
- --enable-logging=none
- --no-default-browser-check
- --disable-background-networking
- --disable-background-timer-throttling
- --disable-backgrounding-occluded-windows
- --disable-renderer-backgrounding
- --disable-breakpad
- --disable-default-apps
- --disable-extensions
- --disable-hang-monitor
- --disable-sync
- --metrics-recording-only
- --password-store=basic
- --force-color-profile=srgb
- --disable-gpu
- --hide-scrollbars
- --mute-audio
- --lang=en-US
- '--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1'
- --dns-prefetch-disable
- --disable-quic
- --force-webrtc-ip-handling-policy=disable_non_proxied_udp
- --webrtc-ip-handling-policy=disable_non_proxied_udp
- --no-pings
- --disable-component-update
- --disable-domain-reliability
- '--disable-features=Translate,AsyncDns,DnsOverHttps,MediaRouter,DialMediaRouteProvider,OptimizationHints,AutofillServerCommunication,CertificateTransparencyComponentUpdater,InterestFeedContentSuggestions,NetworkPrediction,WebTransport'
{{- end }}
