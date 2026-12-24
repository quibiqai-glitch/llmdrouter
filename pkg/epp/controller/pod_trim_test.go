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
	"encoding/json"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

func realisticPod() *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "vllm-abc", Namespace: "inference",
			Labels:      map[string]string{"app": "vllm"},
			Annotations: map[string]string{"keep": "1", lastApplied: `{"env":"secret"}`}},
		Spec: corev1.PodSpec{NodeName: "gpu-node-1",
			Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:latest",
				Args:         []string{"--model", "m", "--max-num-seqs", "256"},
				VolumeMounts: []corev1.VolumeMount{{Name: "shm", MountPath: "/dev/shm"}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9", HostIP: "10.0.1.1",
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "vllm", ImageID: "sha256:abc"}}},
	}
	for i := range 24 {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env,
			corev1.EnvVar{Name: fmt.Sprintf("ENV_%d", i), Value: "some-value-padding-padding"})
	}
	for range 4 {
		pod.ManagedFields = append(pod.ManagedFields, metav1.ManagedFieldsEntry{
			Manager: "kube-controller-manager", Operation: "Update",
			FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:containers":{"k:{\"name\":\"vllm\"}":{}}}}`)})
	}
	return pod
}

func TestTrimPodForCache(t *testing.T) {
	pod := realisticPod()
	before, _ := json.Marshal(pod)
	out, err := TrimPodForCache(pod)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := out.(*corev1.Pod)
	after, _ := json.Marshal(trimmed)
	if len(after)*2 > len(before) {
		t.Fatalf("expected >=50%% reduction, got %d -> %d", len(before), len(after))
	}
	if trimmed.Status.PodIP != "10.0.0.9" || trimmed.Spec.NodeName != "gpu-node-1" ||
		len(trimmed.Spec.Containers[0].Args) != 4 || trimmed.Labels["app"] != "vllm" ||
		trimmed.Annotations["keep"] != "1" ||
		trimmed.Status.Conditions[0].Type != corev1.PodReady {
		t.Fatalf("consumer fields lost: %+v", trimmed)
	}
	if trimmed.ManagedFields != nil || len(trimmed.Spec.Containers[0].Env) != 0 ||
		trimmed.Spec.Containers[0].Image != "" || len(trimmed.Status.ContainerStatuses) != 0 ||
		len(trimmed.Annotations) != 1 {
		t.Fatal("bulk fields retained")
	}
	// Idempotent, and annotations emptied by the trim become nil.
	only := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{lastApplied: "{}"}}}
	for range 2 {
		out, err = TrimPodForCache(only)
		if err != nil {
			t.Fatal(err)
		}
		only = out.(*corev1.Pod)
	}
	if only.Annotations != nil {
		t.Fatal("annotations should be nil when emptied")
	}
}

func TestTrimPodForCacheUnstructured(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "x", "managedFields": []any{1},
			"annotations": map[string]any{lastApplied: "{}", "keep": "1"}},
		"spec": map[string]any{"nodeName": "n", "containers": []any{
			map[string]any{"name": "c", "env": []any{1}}, "not-a-map"}},
		"status": map[string]any{"podIP": "10.0.0.1", "containerStatuses": []any{1}},
	}}
	out, err := TrimPodForCache(u)
	if err != nil {
		t.Fatal(err)
	}
	obj := out.(*unstructured.Unstructured).Object
	containers := obj["spec"].(map[string]any)["containers"].([]any)
	_, hasMF := obj["metadata"].(map[string]any)["managedFields"]
	_, hasLastApplied := obj["metadata"].(map[string]any)["annotations"].(map[string]any)[lastApplied]
	_, hasEnv := containers[0].(map[string]any)["env"]
	if hasMF || hasLastApplied || hasEnv || len(containers) != 2 {
		t.Fatalf("bulk fields retained or container count changed: %v", obj)
	}
	// Missing containers: key present and empty, as on the typed path.
	u2 := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"nodeName": "n"}}}
	out2, err := TrimPodForCache(u2)
	if err != nil {
		t.Fatal(err)
	}
	c2, ok := out2.(*unstructured.Unstructured).Object["spec"].(map[string]any)["containers"]
	if !ok || len(c2.([]any)) != 0 {
		t.Fatal("containers should be present and empty")
	}
}

func TestTrimPodForCachePassthrough(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	for _, in := range []any{
		nil, (*corev1.Pod)(nil), (*unstructured.Unstructured)(nil),
		cache.DeletedFinalStateUnknown{Key: "ns/x", Obj: pod},
		&cache.DeletedFinalStateUnknown{Key: "ns/x", Obj: pod},
	} {
		out, err := TrimPodForCache(in)
		if err != nil || out != in {
			t.Fatalf("%T mutated: out=%v err=%v", in, out, err)
		}
	}
	for _, tc := range []struct{ apiVersion, kind string }{
		{"", ""}, {"apps/v1", "Pod"}, {"v1", "Service"},
	} {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": tc.apiVersion, "kind": tc.kind,
			"metadata": map[string]any{"managedFields": []any{"x"}}}}
		out, err := TrimPodForCache(u)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := out.(*unstructured.Unstructured).Object["metadata"].(map[string]any)["managedFields"]; !ok {
			t.Fatalf("%s/%s must pass through untouched", tc.apiVersion, tc.kind)
		}
	}
}
