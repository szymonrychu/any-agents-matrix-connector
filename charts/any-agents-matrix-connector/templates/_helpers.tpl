{{- define "amc.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "amc.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "amc.labels" -}}
{{ include "amc.selector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "amc.namespaces" -}}
{{- if not .Values.namespaces }}{{ fail "namespaces: at least one namespace for the objects is required" }}{{ end -}}
{{- join "," .Values.namespaces -}}
{{- end -}}

{{- define "amc.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}
{{- end -}}

{{/* The Secret and key of the tools token, as {name, key}. */}}
{{- define "amc.tokenRef" -}}
{{- $t := .Values.tools.auth.token -}}
{{- $from := $t.secretFrom | default dict -}}
{{- if and $t.value (or $from.name $from.value) }}{{ fail "tools.auth.token: set value or secretFrom, not both" }}{{ end -}}
{{- if $t.value -}}
{{- dict "name" (printf "%s-tools-token" (include "amc.fullname" . | trunc 51 | trimSuffix "-")) "key" "token" | toJson -}}
{{- else if and $from.name $from.value -}}
{{- dict "name" $from.name "key" $from.value | toJson -}}
{{- else -}}
{{- fail "tools.auth.token: set value, or secretFrom with name (the Secret) and value (the key in it)" -}}
{{- end -}}
{{- end -}}
