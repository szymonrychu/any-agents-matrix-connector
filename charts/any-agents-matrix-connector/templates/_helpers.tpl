{{- define "any-agents-matrix-connector.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "any-agents-matrix-connector.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "any-agents-matrix-connector.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Environment shared by the migrate init container and the service. */}}
{{- define "any-agents-matrix-connector.env" -}}
- name: CONNECTOR_NAME
  value: {{ .Release.Name | quote }}
- name: POD_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
{{- with .Values.databaseUrl.secretName }}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: {{ $.Values.databaseUrl.key | quote }}
{{- end }}
{{- range $name, $ref := .Values.secretEnv }}
- name: {{ $name }}
  valueFrom:
    secretKeyRef:
      name: {{ $ref.secretName | quote }}
      key: {{ $ref.key | quote }}
{{- end }}
{{- end -}}

{{/* The pod's own token for the API server, in the place where clients look for it. */}}
{{- define "any-agents-matrix-connector.tokenMount" -}}
- name: kube-api-access
  mountPath: /var/run/secrets/kubernetes.io/serviceaccount
  readOnly: true
{{- end -}}

{{/* A projected token with a limited life, for this pod only (kubelet renews it), the CA and the namespace. */}}
{{- define "any-agents-matrix-connector.tokenVolume" -}}
- name: kube-api-access
  projected:
    defaultMode: 420
    sources:
      - serviceAccountToken:
          path: token
          expirationSeconds: 3600
      - configMap:
          name: kube-root-ca.crt
          items:
            - key: ca.crt
              path: ca.crt
      - downwardAPI:
          items:
            - path: namespace
              fieldRef:
                fieldPath: metadata.namespace
{{- end -}}

{{/*
Settings that moved from the environment into the MatrixConnector object. The schema lets the name
pass so that this guard can say where the value goes now (a bare "not allowed" would not).
*/}}
{{- define "any-agents-matrix-connector.movedSettings" -}}
MATRIX_DEFAULT_POLICY: connector.spec.defaultPolicy
MATRIX_GROUP_TRIGGER: connector.spec.groupTrigger
MATRIX_OWNER_ROOM: connector.spec.ownerRoomID
MATRIX_RUN_TIMEOUT_SECONDS: connector.spec.turns.runTimeout
MATRIX_MAX_NEW_SESSIONS: connector.spec.turns.maxNewSessions
MATRIX_MAX_QUEUED_PER_ROOM: connector.spec.turns.maxQueuedPerRoom
MATRIX_MAX_INBOUND_CHARS: connector.spec.turns.maxInboundChars
MATRIX_REPLY_CHUNK_CHARS: connector.spec.turns.replyChunkChars
MATRIX_MEDIA_MENTION_WINDOW_SECONDS: connector.spec.turns.mediaMentionWindow
MATRIX_ROOM_MEMORY_RULE: connector.spec.turns.memoryRule
MATRIX_AGENT_RATE_PER_MINUTE: connector.spec.agentLimits.sendsPerMinute
MATRIX_AGENT_ROOM_CHUNKS_PER_HOUR: connector.spec.agentLimits.roomChunksPerHour
MATRIX_ROOM_REQUESTS_PER_HOUR: connector.spec.agentLimits.roomRequestsPerHour
MATRIX_AGENT_ATTACHMENT_REQUESTS_PER_10MIN: connector.spec.agentLimits.attachmentRequestsPer10Minutes
MATRIX_AGENT_FILES_PER_SEND: connector.spec.agentLimits.filesPerSend
MATRIX_AGENT_IMAGE_MAX_BYTES: connector.spec.agentLimits.imageMaxBytes
MATRIX_AGENT_FILE_MAX_BYTES: connector.spec.agentLimits.fileMaxBytes
MATRIX_AGENT_ROOM_FILE_BYTES_PER_HOUR: connector.spec.agentLimits.roomFileBytesPerHour
MATRIX_INBOUND_MEDIA_MAX_BYTES: connector.spec.inboundMedia.maxBytes
MATRIX_INBOUND_ATTACH_MAX_BYTES: connector.spec.inboundMedia.attachMaxBytes
MATRIX_INBOUND_IMAGE_MAX_EDGE: connector.spec.inboundMedia.imageMaxEdge
MATRIX_INBOUND_IMAGE_MAX_PIXELS: connector.spec.inboundMedia.imageMaxPixels
MATRIX_ROOM_NOTES_MAX_CHARS: connector.spec.notes.maxChars
MATRIX_ROOM_NOTES_SECTION_MAX_CHARS: connector.spec.notes.sectionMaxChars
MATRIX_HISTORY_CRAWL_MAX_EVENTS: connector.spec.history.crawlMaxEvents
MATRIX_RETENTION_DAYS: connector.spec.history.retentionDays
{{- end -}}

{{- define "any-agents-matrix-connector.guards" -}}
{{- $moved := include "any-agents-matrix-connector.movedSettings" . | fromYaml -}}
{{- range $name, $field := $moved -}}
{{- if hasKey $.Values.env $name -}}
{{- fail (printf "env.%s was removed: set %s in the values instead (the MatrixConnector object, counted without a restart)" $name $field) -}}
{{- end -}}
{{- end -}}
{{- if .Values.networkPolicy.enabled -}}
{{- if not .Values.networkPolicy.egress.extra -}}
{{- fail "networkPolicy.enabled cuts everything but the API server: list the database, homeserver, kagent and DNS in networkPolicy.egress.extra" -}}
{{- end -}}
{{- if not .Values.networkPolicy.ingress.extra -}}
{{- fail "networkPolicy.enabled cuts all ingress except port 8082: list the callers of ports 8080, 8081 and 9090 in networkPolicy.ingress.extra" -}}
{{- end -}}
{{- if and .Values.api.enabled (or (not .Values.networkPolicy.ingress.api.namespace) (not .Values.networkPolicy.ingress.api.podLabels)) -}}
{{- fail "api.enabled with networkPolicy.enabled needs networkPolicy.ingress.api.namespace and networkPolicy.ingress.api.podLabels (who may call port 8082)" -}}
{{- end -}}
{{- end -}}
{{- $apiSettings := list "API_CALLERS" "API_PERSON_CLIENTS" "API_ALERT_LINK_PREFIX" "API_ALERTS_PER_HOUR" -}}
{{- if .Values.api.enabled -}}
{{- if not (index .Values.env "API_CALLERS") -}}
{{- fail "api.enabled needs env.API_CALLERS (the subjects of the ServiceAccounts that may call the API)" -}}
{{- end -}}
{{- if not (index .Values.env "API_ALERT_LINK_PREFIX") -}}
{{- fail "env.API_CALLERS needs env.API_ALERT_LINK_PREFIX: without it the service does not start (exit 78)" -}}
{{- end -}}
{{- if not (index .Values.env "API_PERSON_CLIENTS") -}}
{{- fail "env.API_CALLERS needs env.API_PERSON_CLIENTS: without it the service does not start (exit 78)" -}}
{{- end -}}
{{- else -}}
{{- range $name := $apiSettings -}}
{{- if hasKey $.Values.env $name -}}
{{- fail (printf "env.%s needs api.enabled=true: the API listens only then" $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
