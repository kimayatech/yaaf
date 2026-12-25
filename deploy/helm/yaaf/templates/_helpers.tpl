{{/*
yaaf.controlPlane.jwtSecretRequired is "true" when end-user JWTs must be
signed with a shared key: auth is enforced, or more than one control-plane
replica can serve requests (a per-process random key would not verify on
another replica).
*/}}
{{- define "yaaf.controlPlane.jwtSecretRequired" -}}
{{- $cp := .Values.controlPlane -}}
{{- $multi := or (gt (int $cp.replicas) 1) (and $cp.autoscaling.enabled (gt (int $cp.autoscaling.maxReplicas) 1)) -}}
{{- if or $cp.enforceAuth $multi -}}true{{- end -}}
{{- end -}}
