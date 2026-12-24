/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

// lastAppliedAnnotation can embed the full submitted object (incl. env
// values Trim drops); retaining it defeats the trim and the drop.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// TrimPodForCache is a cache TransformFunc for Pods. It keeps only the fields
// EPP consumers read at bd03302: identity/labels/annotations (datastore,
// discovery), deletionTimestamp + Ready condition (podutil.IsPodReady),
// status.podIP/hostIP (datastore endpoint metadata), spec.nodeName
// (topology extractor), spec.containers[].{name,command,args,ports}
// (engine-capacity extractor). Everything else (managedFields, env,
// volumeMounts, resources, probes, containerStatuses, ...) is dropped
// before the object enters the informer cache, on every replica.
// Init/ephemeral containers are dropped too (census must confirm no
// consumer). Kept slices/maps are shared with the pre-trim object:
// consumers must not mutate cached objects (aliasing contract, F7).
// Idempotent: re-trimming a trimmed Pod is a no-op in effect.
func TrimPodForCache(in any) (any, error) {
	switch pod := in.(type) {
	case *corev1.Pod:
		if pod == nil {
			return in, nil
		}
		containers := make([]corev1.Container, 0, len(pod.Spec.Containers))
		for _, c := range pod.Spec.Containers {
			containers = append(containers, corev1.Container{
				Name: c.Name, Command: c.Command, Args: c.Args, Ports: c.Ports,
			})
		}
		pod.ManagedFields = nil
		delete(pod.Annotations, lastAppliedAnnotation)
		if len(pod.Annotations) == 0 {
			pod.Annotations = nil
		}
		pod.Spec = corev1.PodSpec{NodeName: pod.Spec.NodeName, Containers: containers}
		pod.Status = corev1.PodStatus{
			Phase: pod.Status.Phase, PodIP: pod.Status.PodIP,
			HostIP: pod.Status.HostIP, Conditions: pod.Status.Conditions,
		}
		return pod, nil
	case *unstructured.Unstructured:
		if pod == nil {
			return in, nil
		}
		// Missing kind passes through untouched (fail-open): wiring must
		// guarantee kind is set, or the object bypasses trim. A Pod kind
		// with a non-v1 apiVersion is a different type; leave it alone.
		if pod.GetKind() != "Pod" || (pod.GetAPIVersion() != "" && pod.GetAPIVersion() != "v1") {
			return in, nil
		}
		trimUnstructuredPod(pod.Object)
		return pod, nil
	case cache.DeletedFinalStateUnknown, *cache.DeletedFinalStateUnknown:
		// Inner object was already transformed before caching.
		return in, nil
	default:
		return in, nil
	}
}

func trimUnstructuredPod(obj map[string]any) {
	if meta, ok := obj["metadata"].(map[string]any); ok {
		delete(meta, "managedFields")
		if ann, ok := meta["annotations"].(map[string]any); ok {
			delete(ann, lastAppliedAnnotation)
			if len(ann) == 0 {
				delete(meta, "annotations")
			}
		}
	}
	if spec, ok := obj["spec"].(map[string]any); ok {
		kept := map[string]any{}
		if v, ok := spec["nodeName"]; ok {
			kept["nodeName"] = v
		}
		// Always set containers (possibly empty) for typed parity:
		// typed path yields non-nil [], never an absent field.
		out := []any{}
		if containers, ok := spec["containers"].([]any); ok {
			for _, raw := range containers {
				c, ok := raw.(map[string]any)
				if !ok {
					// Preserve container count (typed path does);
					// placeholder carries no kept fields.
					out = append(out, map[string]any{})
					continue
				}
				nc := map[string]any{}
				for _, k := range []string{"name", "command", "args", "ports"} {
					if v, ok := c[k]; ok {
						nc[k] = v
					}
				}
				out = append(out, nc)
			}
		}
		kept["containers"] = out
		obj["spec"] = kept
	}
	if status, ok := obj["status"].(map[string]any); ok {
		kept := map[string]any{}
		for _, k := range []string{"phase", "podIP", "hostIP", "conditions"} {
			if v, ok := status[k]; ok {
				kept[k] = v
			}
		}
		obj["status"] = kept
	}
}
