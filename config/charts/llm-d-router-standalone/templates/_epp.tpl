{{/*
Every object of one EPP but its non-sa Role and RoleBinding (rbac.yaml): rendered one time for the release,
or one time for each role of a coordinator in the perRole topology.
*/}}
{{- define "llm-d-router-standalone.epp" -}}
{{ include "llm-d-router.validations.epp" . }}
{{ include "llm-d-router.validations.standalone" . }}
{{ include "llm-d-epp.config" . }}
{{ include "llm-d-epp.deployment" . }}
{{ include "llm-d-epp.hpa" . }}
{{ include "llm-d-epp.latency-predictor-deployment" . }}
{{ include "llm-d-epp.latency-predictor-service" . }}
{{ include "llm-d-epp.pod-disruption-budget" . }}
{{ include "llm-d-router.gke" . }}
{{ include "llm-d-epp.leader-election-rbac" . }}
{{ include "llm-d-epp.sa-token-secret" . }}
{{ include "llm-d-epp.service" . }}
{{ include "llm-d-epp.service-monitor" . }}
{{ include "llm-d-router.rbac" . }}
{{ include "llm-d-router.inferencepool-resource" . }}
{{- $proxy := include "llm-d-router.proxy" . | fromYaml -}}
{{- $anyPorts := list -}}
{{- if and $proxy.enabled (eq (include "llm-d-router.proxyMode" .) "sidecar") -}}
{{- range $proxy.ports }}{{ $anyPorts = append $anyPorts (int .containerPort) }}{{ end -}}
{{- end -}}
{{- $anyPorts = append $anyPorts (include "llm-d-router.epp.metricsPort" . | int) -}}
{{- $scopedPorts := list (include "llm-d-router.epp.extProcPort" . | int) (.Values.router.epp.grpcHealthPort | default 9003 | int) -}}
{{- if or (not $proxy.enabled) (eq (include "llm-d-router.crossReplica.networkPolicy.appPortsFromAnySource" .) "true") -}}
{{- $anyPorts = concat $anyPorts $scopedPorts }}{{ $scopedPorts = list -}}
{{- end -}}
{{- /* In the perRole topology the proxy is one release-level Deployment, while this context is
       named <release>-<role>; strip the role suffix to name the proxy pods. */ -}}
{{- $scopedFrom := include "llm-d-router.proxySelectorLabels" . | fromYaml -}}
{{- with (.Values.router.coordinator | default dict).eppRole -}}
{{- $_ := set $scopedFrom "llm-d-router-proxy" (printf "%s-proxy" (trimSuffix (printf "-%s" .) $.Release.Name)) -}}
{{- end -}}
{{ include "llm-d-router.crossReplica.networkPolicy" (dict "root" . "anySourcePorts" $anyPorts "scopedPorts" $scopedPorts "scopedFromLabels" $scopedFrom) -}}
{{- end -}}
