{{- /*
  Env shared by the migrate initContainer and the main container, so the two
  cannot drift apart. Usage: include "flexprice.reconprobe.env" .
*/}}
{{- define "flexprice.reconprobe.env" }}
{{- $rp := .Values.reconprobe }}
{{- range $k, $v := $rp.env }}
- name: {{ $k }}
  value: {{ $v | quote }}
{{- end }}
- name: RECONPROBE_STORE_DSN
  valueFrom:
    secretKeyRef:
      name: {{ $rp.existingSecret }}
      key: {{ $rp.secretKeys.storeDsn }}
- name: RECONPROBE_SOURCE_PG_DSN
  valueFrom:
    secretKeyRef:
      name: {{ $rp.existingSecret }}
      key: {{ $rp.secretKeys.sourcePgDsn }}
{{- with $rp.sources.clickhouse }}
- name: RECONPROBE_SOURCE_CH_ADDR
  value: {{ .addr | quote }}
- name: RECONPROBE_SOURCE_CH_DB
  value: {{ .database | quote }}
- name: RECONPROBE_SOURCE_CH_USER
  value: {{ .username | quote }}
{{- end }}
- name: RECONPROBE_SOURCE_CH_PASS
  valueFrom:
    secretKeyRef:
      name: {{ $rp.existingSecret }}
      key: {{ $rp.secretKeys.sourceChPassword }}
      optional: true
- name: RECONPROBE_TEMPORAL_ADDR
  value: {{ $rp.sources.temporal.address | quote }}
- name: RECONPROBE_TEMPORAL_NAMESPACE
  value: {{ $rp.sources.temporal.namespace | quote }}
{{- /*
  Shadow mode: with slack.enabled=false the Slack variables are not
  injected at all, so the binary logs "alerts disabled" and uses its
  no-op notifier. Checks still run and findings/evaluations are still
  written to the reconprobe database, which is what the calibration in
  docs/runbooks/reconprobe.md reads. Both secret keys are optional, so
  flipping this is the only change needed to go live.
*/}}
{{- if $rp.slack.enabled }}
- name: RECONPROBE_SLACK_WEBHOOK_URL
  valueFrom:
    secretKeyRef:
      name: {{ $rp.existingSecret }}
      key: {{ $rp.secretKeys.slackWebhookUrl }}
      optional: true
- name: RECONPROBE_SLACK_BOT_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $rp.existingSecret }}
      key: {{ $rp.secretKeys.slackBotToken }}
      optional: true
{{- end }}
- name: TMPDIR
  value: "/tmp"
{{- end }}
