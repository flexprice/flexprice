{{- define "flexprice-ui.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 40 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 40 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "flexprice-ui.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: ui-build
{{- end -}}

{{- define "flexprice-ui.sa" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (printf "%s-sa" (include "flexprice-ui.fullname" .)) .Values.serviceAccount.name -}}
{{- else -}}
{{- required "serviceAccount.name is required when create is false" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "flexprice-ui.preset" -}}
{{- $p := dict -}}
{{- if eq .Values.source "front" -}}
{{- $p = dict "repoUrl" "https://github.com/flexprice/flexprice-front.git" "install" "npm ci" "build" "npm run build" "dist" "dist" "image" "node:22-bookworm@sha256:0557ac14e0d45d02ed563067b82856ca5e7aa3437fa28d98d4350ea9c3d9494a" -}}
{{- else if eq .Values.source "portal" -}}
{{- $p = dict "repoUrl" "https://github.com/flexprice/portal.git" "install" "corepack enable && pnpm install --frozen-lockfile" "build" "pnpm --filter console build" "dist" "apps/console/dist" "image" "node:24-bookworm@sha256:9a870218441ce75f25e49dff2ab2a8eefd47004b77da810b4b51986adf4cffcc" -}}
{{- else -}}
{{- fail (printf "source must be front or portal, got %q" .Values.source) -}}
{{- end -}}
{{- $_ := set $p "repoUrl" (default $p.repoUrl .Values.repoUrl) -}}
{{- $_ := set $p "install" (default $p.install .Values.installCommand) -}}
{{- $_ := set $p "build" (default $p.build .Values.buildCommand) -}}
{{- $_ := set $p "dist" (default $p.dist .Values.distDir) -}}
{{- $_ := set $p "image" (default $p.image .Values.image) -}}
{{- toYaml $p -}}
{{- end -}}

{{- define "flexprice-ui.hash" -}}
{{- $p := include "flexprice-ui.preset" . | fromYaml -}}
{{- printf "%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%v" .Values.source .Values.ref .Values.bucket .Values.cloud $p.repoUrl $p.install $p.build $p.dist $p.image (toYaml .Values.buildEnv) .Values.gzip | sha256sum | trunc 8 -}}
{{- end -}}
