{{/* vim: set filetype=mustache: */}}

{{/*
Returns mergeTransformations
Helm can't merge maps of different types. Need to manually create a `transformations` section.
*/}}
{{- define "nri-prometheus.mergeTransformations" -}}
    {{/* Remove current `transformations` from config. */}}
    {{- omit .Values.config "transformations" | toYaml | nindent 4 -}}
    {{/* Create new `transformations` yaml section with merged configs from .Values.config.transformations and lowDataMode. */}}
    transformations:
    {{- .Values.config.transformations | toYaml | nindent 4 -}}
    {{ $lowDataDefault := .Files.Get "static/lowdatamodedefaults.yaml" | fromYaml }}
    {{- $lowDataDefault.transformations | toYaml | nindent 4 -}}
{{- end -}}

{{- /* Returns the automountServiceAccountToken line for ServiceAccounts and pods, only if the user set the value. */ -}}
{{- define "nri-prometheus.automountServiceAccountToken" -}}
{{- if kindIs "bool" .Values.automountServiceAccountToken -}}
automountServiceAccountToken: {{ .Values.automountServiceAccountToken }}
{{- end -}}
{{- end -}}

{{- /* Returns "true" if the projected ServiceAccount token is enabled. It replaces the token the kubelet no longer mounts. */ -}}
{{- define "nri-prometheus.projectedToken.enabled" -}}
{{- if .Values.projectedServiceAccountToken.enabled -}}
  {{- if not (and (kindIs "bool" .Values.automountServiceAccountToken) (not .Values.automountServiceAccountToken)) -}}
    {{- fail "projectedServiceAccountToken.enabled requires automountServiceAccountToken: false, otherwise the default token is already mounted at the same path" -}}
  {{- end -}}
  true
{{- end -}}
{{- end -}}

{{- define "nri-prometheus.projectedToken.volumeName" -}}
nr-kube-api-access
{{- end -}}

{{- /*
Projected volume with the token, the cluster CA and the namespace: the same three files the kubelet mounts by default.
The token is short lived and rotated by the kubelet.
*/ -}}
{{- define "nri-prometheus.projectedToken.volume" -}}
- name: {{ include "nri-prometheus.projectedToken.volumeName" . }}
  projected:
    defaultMode: 0444
    sources:
      - serviceAccountToken:
          path: token
          expirationSeconds: {{ .Values.projectedServiceAccountToken.expirationSeconds }}
          {{- with .Values.projectedServiceAccountToken.audience }}
          audience: {{ . | quote }}
          {{- end }}
      - configMap:
          name: kube-root-ca.crt
          items:
            - key: ca.crt
              path: ca.crt
      - downwardAPI:
          items:
            - path: namespace
              fieldRef:
                apiVersion: v1
                fieldPath: metadata.namespace
{{- end -}}

{{- define "nri-prometheus.projectedToken.volumeMount" -}}
- name: {{ include "nri-prometheus.projectedToken.volumeName" . }}
  mountPath: /var/run/secrets/kubernetes.io/serviceaccount
  readOnly: true
{{- end -}}
