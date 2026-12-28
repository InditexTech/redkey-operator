# SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL S.A. (INDITEX S.A.)
# SPDX-License-Identifier: Apache-2.0

{{- define "redkey.name" -}}
{{- default .Release.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "redkey.labels" -}}
app.kubernetes.io/name: redkey
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{- /* Fails when a cluster with replicas has fewer than 3 primaries. The CRD has the same rule: here the error
       comes before anything is applied. */ -}}
{{- define "redkey.validateTopology" -}}
{{- $primaries := int .Values.primaries }}
{{- $replicas := int .Values.replicasPerPrimary }}
{{- if and (ne .Values.mode "standalone") (gt $replicas 0) (gt $primaries 0) (lt $primaries 3) }}
{{- fail (printf "primaries is %d and replicasPerPrimary is %d: a cluster with replicas needs at least 3 primaries (0 to scale to zero), because Redis needs a majority of primaries to replace one that is lost" $primaries $replicas) }}
{{- end }}
{{- end }}
