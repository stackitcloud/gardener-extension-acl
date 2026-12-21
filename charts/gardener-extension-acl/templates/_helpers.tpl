{{- define "name" -}}
{{- if eq (include "runtimeCluster" .) "true" -}}
gardener-extension-acl-runtime
{{- else -}}
gardener-extension-acl
{{- end -}}
{{- end -}}

{{- define "labels.app.key" -}}
app.kubernetes.io/name
{{- end -}}
{{- define "labels.app.value" -}}
{{ include "name" . }}
{{- end -}}

{{- define "labels" -}}
{{ include "labels.app.key" . }}: {{ include "labels.app.value" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "image" -}}
  {{- if kindIs "string" .Values.image }}
  {{- .Values.image }}
  {{- else if hasPrefix "sha256:" .Values.image.tag }}
  {{- printf "%s@%s" .Values.image.repository .Values.image.tag }}
  {{- else }}
  {{- printf "%s:%s" .Values.image.repository .Values.image.tag }}
  {{- end }}
{{- end }}

{{- /*
"runtimeCluster" is "true" if the chart is deployed by gardener-operator as the Garden-class controller into the garden
runtime cluster, and "false" if it is deployed by gardenlet as the shoot-class controller into a seed.

.gardener.clusterTypes describes the roles of the cluster, not the deployment target. A seed that also serves as the
garden runtime cluster gets gardenRuntimeCluster=true in its seed installation, which must still render the
shoot-class controller. Only gardener-operator omits seedCluster, so gardenRuntimeCluster without seedCluster
identifies the runtime deployment. .gardener.runtimeCluster.enabled is set by gardener-operator as well, but is
scheduled for removal after Gardener v1.159.0.
*/ -}}
{{- define "runtimeCluster" -}}
{{- or
  (eq (toString .Values.gardener.runtimeCluster.enabled) "true")
  (and
    (eq (toString .Values.gardener.clusterTypes.gardenRuntimeCluster) "true")
    (ne (toString .Values.gardener.clusterTypes.seedCluster) "true"))
-}}
{{- end -}}