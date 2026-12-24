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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

func realisticPod() *corev1.Pod {
	env := make([]corev1.EnvVar, 24)
	for i := range env {
		env[i] = corev1.EnvVar{Name: fmt.Sprintf("ENV_%d", i), Value: "some-value-padding-padding"}
	}
	mf := make([]metav1.ManagedFieldsEntry, 4)
	for i := range mf {
		mf[i] = metav1.ManagedFieldsEntry{Manager: "kube-controller-manager", Operation: "Update",
			FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:containers":{"k:{\"name\":\"vllm\"}":{}}}}`)}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "vllm-abc", Namespace: "inference",
			Labels: map[string]string{"app": "vllm"}, ManagedFields: mf,
			Annotations: map[string]string{"llm-d.ai/data-parallel-size-local": "8"}},
		Spec: corev1.PodSpec{NodeName: "gpu-node-1", Containers: []corev1.Container{{
			Name: "vllm", Image: "vllm/vllm-openai:latest",
			Args: []string{"--model", "m", "--max-num-seqs", "256", "--data-parallel-size", "8"},
			Env:  env,
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("16")}},
			VolumeMounts: []corev1.VolumeMount{{Name: "shm", MountPath: "/dev/shm"}},
		}}, Volumes: []corev1.Volume{{Name: "shm"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9", HostIP: "10.0.1.1",
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "vllm", ImageID: "sha256:abc", ContainerID: "containerd://xyz"}}},
	}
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
	t.Logf("pod JSON bytes before=%d after=%d reduction=%.1f%%", len(before), len(after),
		100*(1-float64(len(after))/float64(len(before))))
	if len(after)*2 > len(before) {
		t.Fatalf("expected >=50%% reduction, got %d -> %d", len(before), len(after))
	}
	if trimmed.Status.PodIP != "10.0.0.9" || trimmed.Spec.NodeName != "gpu-node-1" ||
		len(trimmed.Spec.Containers[0].Args) != 6 || trimmed.Labels["app"] != "vllm" ||
		trimmed.Status.Conditions[0].Type != corev1.PodReady {
		t.Fatalf("consumer fields lost: %+v", trimmed)
	}
	if trimmed.ManagedFields != nil || len(trimmed.Spec.Containers[0].Env) != 0 {
		t.Fatal("bulk fields retained")
	}
}

const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

func TestTrimPodForCacheNilPod(t *testing.T) {
	out, err := TrimPodForCache((*corev1.Pod)(nil)) // patch.diff: panic
	if err != nil || out == nil {
		t.Fatalf("nil pod: out=%v err=%v", out, err)
	}
}

func TestTrimPodForCacheTombstone(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	for _, in := range []any{
		cache.DeletedFinalStateUnknown{Key: "ns/x", Obj: pod},
		&cache.DeletedFinalStateUnknown{Key: "ns/x", Obj: pod},
	} {
		out, err := TrimPodForCache(in)
		if err != nil || out != in {
			t.Fatalf("tombstone %T mutated: out=%v err=%v", in, out, err)
		}
	}
}

func TestTrimPodForCacheLastAppliedTyped(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "x",
		Annotations: map[string]string{lastApplied: `{"env":"secret"}`, "keep": "1"}}}
	out, err := TrimPodForCache(pod)
	if err != nil {
		t.Fatal(err)
	}
	ann := out.(*corev1.Pod).Annotations
	if _, ok := ann[lastApplied]; ok {
		t.Fatal("last-applied retained (typed)")
	}
	if ann["keep"] != "1" {
		t.Fatal("kept annotation lost")
	}
	// Only-last-applied -> annotations nil, not empty map.
	pod2 := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "y",
		Annotations: map[string]string{lastApplied: "{}"}}}
	out2, _ := TrimPodForCache(pod2)
	if out2.(*corev1.Pod).Annotations != nil {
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
	ann := obj["metadata"].(map[string]any)["annotations"].(map[string]any)
	if _, ok := ann[lastApplied]; ok {
		t.Fatal("last-applied retained (unstructured)")
	}
	containers := obj["spec"].(map[string]any)["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("container count not preserved: %d", len(containers))
	}
	// Missing containers -> key present, empty (typed parity).
	u2 := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "y"},
		"spec":     map[string]any{"nodeName": "n"},
	}}
	out2, _ := TrimPodForCache(u2)
	c2, ok := out2.(*unstructured.Unstructured).Object["spec"].(map[string]any)["containers"]
	if !ok {
		t.Fatal("containers key absent (typed yields [])")
	}
	if len(c2.([]any)) != 0 {
		t.Fatal("containers should be empty")
	}
}

func TestTrimPodForCacheIdempotent(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "x",
		Annotations: map[string]string{"keep": "1"}},
		Spec: corev1.PodSpec{NodeName: "n", Containers: []corev1.Container{
			{Name: "c", Args: []string{"--model", "m"}}}}}
	once, err := TrimPodForCache(pod)
	if err != nil {
		t.Fatal(err)
	}
	twice, err := TrimPodForCache(once)
	if err != nil {
		t.Fatal(err)
	}
	p := twice.(*corev1.Pod)
	if p.Spec.NodeName != "n" || len(p.Spec.Containers) != 1 ||
		len(p.Spec.Containers[0].Args) != 2 || p.Annotations["keep"] != "1" {
		t.Fatalf("not idempotent: %+v", p)
	}
}
