{{- define "factory.labels" -}}
app.kubernetes.io/name: factory-operator
app.kubernetes.io/part-of: software-factory
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}
