{{/*
The NetworkPolicy for p2p cross-replica sync, shared by the three charts.
Params: root, anySourcePorts (list of ports reachable from any source),
scopedPorts (list of ports reachable only from scopedFromLabels pods) and
scopedFromLabels (required when scopedPorts is non-empty). The caller
resolves appPortsFromAnySource into the two lists; this template resolves
enabled and extraIngress from router.epp.crossReplica.p2p.networkPolicy,
falling back to the legacy router.linked.networkPolicy keys in the linked
chart only. Renders
nothing unless cross-replica sync is active with type p2p and the policy
is enabled. Ingress only: egress is unrestricted, and the dial side relies
on the peer pod's ingress policy. Peer pods are same-namespace only,
matching peer discovery.
*/}}
{{- define "llm-d-router.crossReplica.networkPolicy" -}}
{{- $root := .root -}}
{{- $active := eq (include "llm-d-router.crossReplica.activeType" $root) "p2p" -}}
{{- $np := dig "p2p" "networkPolicy" dict ($root.Values.router.epp.crossReplica | default dict) -}}
{{- if not (kindIs "map" $np) -}}
{{- if and $active (not (kindIs "invalid" $np)) -}}
{{- fail "router.epp.crossReplica.p2p.networkPolicy must be a map" -}}
{{- end -}}
{{- $np = dict -}}
{{- end -}}
{{- $legacy := dict -}}
{{- if eq (include "llm-d-router.isLinkedChart" $root) "true" -}}
{{- $legacy = dig "linked" "networkPolicy" dict $root.Values.router -}}
{{- if not (kindIs "map" $legacy) -}}
{{- if and $active (not (kindIs "invalid" $legacy)) -}}
{{- fail "router.linked.networkPolicy must be a map" -}}
{{- end -}}
{{- $legacy = dict -}}
{{- end -}}
{{- end -}}
{{- $enabled := true -}}
{{- if hasKey $legacy "enabled" -}}{{- $enabled = $legacy.enabled -}}{{- end -}}
{{- if hasKey $np "enabled" -}}{{- $enabled = $np.enabled -}}{{- end -}}
{{- if and $active (not (kindIs "bool" $enabled)) -}}
{{- fail "router.epp.crossReplica.p2p.networkPolicy.enabled must be a bool" -}}
{{- end -}}
{{- $extraIngress := dig "extraIngress" list $legacy -}}
{{- if hasKey $np "extraIngress" -}}{{- $extraIngress = $np.extraIngress -}}{{- end -}}
{{- if and $active (not (kindIs "slice" $extraIngress)) -}}
{{- fail "router.epp.crossReplica.p2p.networkPolicy.extraIngress must be a list of ingress rules" -}}
{{- end -}}
{{- range $extraIngress -}}
{{- if and $active (not (kindIs "map" .)) -}}
{{- fail "router.epp.crossReplica.p2p.networkPolicy.extraIngress must be a list of ingress rules" -}}
{{- end -}}
{{- end -}}
{{- if and $active $enabled -}}
{{- $p2pPort := include "llm-d-router.crossReplica.p2pPort" $root | int -}}
{{- if has $p2pPort (concat .anySourcePorts (.scopedPorts | default list)) -}}
{{- fail (printf "router.epp.crossReplica.p2p.port (%d) conflicts with an application port allowed by the NetworkPolicy; move one port" $p2pPort) -}}
{{- end -}}
{{- range .anySourcePorts -}}
{{- if has . ($.scopedPorts | default list) -}}
{{- fail (printf "application port %d is allowed from any source and scoped to specific pods by the NetworkPolicy; move one port" .) -}}
{{- end -}}
{{- end -}}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ include "llm-d-router.name" $root }}
  namespace: {{ $root.Release.Namespace }}
  labels:
    {{- include "llm-d-router.labels" $root | nindent 4 }}
spec:
  podSelector:
    matchLabels:
      {{- include "llm-d-router.selectorLabels" $root | nindent 6 }}
  policyTypes:
    - Ingress
  ingress:
{{- with .anySourcePorts }}
    - ports:
{{- range . }}
        - protocol: TCP
          port: {{ . }}
{{- end }}
{{- end }}
{{- with .scopedPorts }}
    - from:
        - podSelector:
            matchLabels:
              {{- toYaml $.scopedFromLabels | nindent 14 }}
      ports:
{{- range . }}
        - protocol: TCP
          port: {{ . }}
{{- end }}
{{- end }}
    # The p2p port has no encryption and no authentication.
    - from:
        - podSelector:
            matchLabels:
              {{- include "llm-d-router.selectorLabels" $root | nindent 14 }}
      ports:
        - protocol: TCP
          port: {{ include "llm-d-router.crossReplica.p2pPort" $root }}
{{- with $extraIngress }}
{{ toYaml . | indent 4 | trimSuffix "\n" }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
router.epp.crossReplica.p2p.networkPolicy.appPortsFromAnySource as "true"
or "false", empty when unset so the caller applies its chart default.
*/}}
{{- define "llm-d-router.crossReplica.networkPolicy.appPortsFromAnySource" -}}
{{- if eq (include "llm-d-router.crossReplica.activeType" .) "p2p" -}}
{{- $np := dig "p2p" "networkPolicy" dict (.Values.router.epp.crossReplica | default dict) -}}
{{- if and (kindIs "map" $np) (hasKey $np "appPortsFromAnySource") -}}
{{- if not (kindIs "bool" $np.appPortsFromAnySource) -}}
{{- fail "router.epp.crossReplica.p2p.networkPolicy.appPortsFromAnySource must be a bool" -}}
{{- end -}}
{{- ternary "true" "false" $np.appPortsFromAnySource -}}
{{- end -}}
{{- end -}}
{{- end -}}
