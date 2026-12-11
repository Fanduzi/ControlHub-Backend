{{/*
Expand the name of the chart.
*/}}
{{- define "controlhub.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "controlhub.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "controlhub.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "controlhub.labels" -}}
helm.sh/chart: {{ include "controlhub.chart" . }}
{{ include "controlhub.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "controlhub.selectorLabels" -}}
app.kubernetes.io/name: {{ include "controlhub.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "controlhub.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "controlhub.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Create the name of the dedicated K8s discovery collector ServiceAccount so the
main ControlHub API server Deployment never holds Kubernetes API read RBAC.
*/}}
{{- define "controlhub.k8sDiscoveryServiceAccountName" -}}
{{- if .Values.k8sDiscoveryCollector.serviceAccount.create }}
{{- default (printf "%s-k8s-discovery" (include "controlhub.fullname" .) | trunc 63 | trimSuffix "-") .Values.k8sDiscoveryCollector.serviceAccount.name }}
{{- else }}
{{- required "k8sDiscoveryCollector.serviceAccount.name is required when k8sDiscoveryCollector.serviceAccount.create=false" .Values.k8sDiscoveryCollector.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Resolve image tag defaulting to Chart.AppVersion
*/}}
{{- define "controlhub.imageTag" -}}
{{- default .Chart.AppVersion .Values.image.tag }}
{{- end }}
