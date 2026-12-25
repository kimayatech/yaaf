{{- define "yaaf-dataplane.clusterId" -}}
{{- $id := required "cluster.id is required" .Values.cluster.id | toString -}}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,46}[a-z0-9])?$" $id) -}}
{{- fail (printf "cluster.id %q must be at most 48 lowercase letters, digits and dashes" $id) -}}
{{- end -}}
{{- $id -}}
{{- end -}}

{{/* Named after the cluster, so several agent planes can share a namespace. */}}
{{- define "yaaf-dataplane.fullname" -}}
yaaf-dataplane-{{ include "yaaf-dataplane.clusterId" . }}
{{- end -}}

{{- define "yaaf-dataplane.selectorLabels" -}}
app.kubernetes.io/component: data-plane
app.kubernetes.io/instance: {{ include "yaaf-dataplane.clusterId" . }}
{{- end -}}

{{- define "yaaf-dataplane.labels" -}}
app.kubernetes.io/part-of: yaaf
{{ include "yaaf-dataplane.selectorLabels" . }}
{{- end -}}

{{/* "true" when turns run in sandbox pods, empty for the process driver. */}}
{{- define "yaaf-dataplane.sandboxed" -}}
{{- $d := .Values.cluster.driver -}}
{{- if not (has $d (list "gke-gvisor" "kubernetes" "process")) -}}
{{- fail (printf "cluster.driver %q must be gke-gvisor, kubernetes or process" $d) -}}
{{- end -}}
{{- if ne $d "process" -}}true{{- end -}}
{{- end -}}

{{- define "yaaf-dataplane.sandboxNamespace" -}}
{{- .Values.sandbox.namespace | default (printf "yaaf-sandboxes-%s" (include "yaaf-dataplane.clusterId" .)) -}}
{{- end -}}

{{- define "yaaf-dataplane.runtimeClass" -}}
{{- .Values.sandbox.runtimeClassName | default (ternary "gvisor" "none" (eq .Values.cluster.driver "gke-gvisor")) -}}
{{- end -}}

{{- define "yaaf-dataplane.tag" -}}
{{- .Values.image.tag | default .Chart.AppVersion -}}
{{- end -}}
