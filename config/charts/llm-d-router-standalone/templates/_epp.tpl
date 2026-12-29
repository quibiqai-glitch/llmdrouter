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
{{- $scopedPorts := list (include "llm-d-router.epp.extProcPort" . | int) (.Values.router.epp.grpcHealthPort | default 9003 | int) -}}
{{- $scopedFrom := include "llm-d-router.proxySelectorLabels" . | fromYaml -}}
{{- if (.Values.router.coordinator | default dict).eppRole -}}
{{- /* Per-role EPP: the proxy is one release-level Deployment and is forced
       off in this context, so scope ext_proc/health to the release proxy
       identity threaded by coordinator.roleRouter, never to any source. */ -}}
{{- if not (and (hasKey .Values.router "releaseProxyName") (hasKey .Values.router "releaseProxyMode") (hasKey .Values.router "releaseProxyEnabled") (kindIs "string" .Values.router.releaseProxyName) .Values.router.releaseProxyName (eq .Values.router.releaseProxyEnabled true) (eq .Values.router.releaseProxyMode "service")) -}}
{{- fail "router.coordinator.eppRole is set by the chart for a per-role EPP and requires the release proxy name the chart sets with it; remove router.coordinator.eppRole" -}}
{{- end -}}
{{- $scopedFrom = dict "llm-d-router-proxy" .Values.router.releaseProxyName -}}
{{- $anyPorts = append $anyPorts (include "llm-d-router.epp.metricsPort" . | int) -}}
{{- if eq (include "llm-d-router.crossReplica.networkPolicy.appPortsFromAnySource" .) "true" -}}
{{- $anyPorts = concat $anyPorts $scopedPorts }}{{ $scopedPorts = list -}}
{{- end -}}
{{- else -}}
{{- if and $proxy.enabled (eq (include "llm-d-router.proxyMode" .) "sidecar") -}}
{{- range $proxy.ports }}{{ $anyPorts = append $anyPorts (int .containerPort) }}{{ end -}}
{{- end -}}
{{- $anyPorts = append $anyPorts (include "llm-d-router.epp.metricsPort" . | int) -}}
{{- if or (not $proxy.enabled) (eq (include "llm-d-router.crossReplica.networkPolicy.appPortsFromAnySource" .) "true") -}}
{{- $anyPorts = concat $anyPorts $scopedPorts }}{{ $scopedPorts = list -}}
{{- end -}}
{{- end -}}
{{ include "llm-d-router.crossReplica.networkPolicy" (dict "root" . "anySourcePorts" $anyPorts "scopedPorts" $scopedPorts "scopedFromLabels" $scopedFrom) -}}
{{- end -}}
