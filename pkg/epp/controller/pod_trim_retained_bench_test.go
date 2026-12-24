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
	"fmt"
	"runtime"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// Retained-heap proof for TrimPodForCache (cat07-perf). Fixture is the
// pack harness shape verbatim (1 container, 24 env, 4 managedFields) so
// numbers reproduce the recorded claim: retained 5829 -> 2632 B/pod
// (-54.85%) at pods=5000, strip-managedFields-only 5093 (-12.63%).
// Retained B/obj per pod are the only cache claims; sec/op and allocs/op
// of these benchmarks are harness totals (build+transform+GC), never
// production latency. Run with -benchtime=1x -count=10 for quotable
// numbers; the bench gate runs pods=1000/arm=trim as a regression screen.

var podTrimSink []*corev1.Pod

func retainedFixturePod() *corev1.Pod {
	env := make([]corev1.EnvVar, 24)
	for i := range env {
		env[i] = corev1.EnvVar{Name: fmt.Sprintf("ENV_%d", i), Value: "some-value-padding-padding"}
	}
	mf := make([]metav1.ManagedFieldsEntry, 4)
	for i := range mf {
		mf[i] = metav1.ManagedFieldsEntry{Manager: "kube-controller-manager", Operation: "Update",
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:containers":{"k:{\"name\":\"vllm\"}":{}}}}`)}}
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

// measureRetained builds n fixture pods, applies transform (nil = none),
// retains them across a GC, and returns retained bytes/objects per pod.
func measureRetained(b *testing.B, n int, transform cache.TransformFunc) (float64, float64) {
	b.Helper()
	podTrimSink = nil
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pods := make([]*corev1.Pod, 0, n)
	for j := 0; j < n; j++ {
		p := retainedFixturePod()
		p.Name = fmt.Sprintf("vllm-%d", j)
		p.Status.PodIP = fmt.Sprintf("10.0.%d.%d", j/256, j%256)
		if transform != nil {
			if _, err := transform(p); err != nil {
				b.Fatal(err)
			}
		}
		pods = append(pods, p)
	}
	podTrimSink = pods
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(podTrimSink)
	return float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)) / float64(n),
		float64(int64(after.HeapObjects)-int64(before.HeapObjects)) / float64(n)
}

func BenchmarkPodTrimRetained(b *testing.B) {
	arms := []struct {
		name      string
		transform cache.TransformFunc
	}{
		{"none", nil},
		{"strip", crcache.TransformStripManagedFields()},
		{"trim", TrimPodForCache},
	}
	for _, n := range []int{100, 1000, 5000} {
		for _, arm := range arms {
			b.Run(fmt.Sprintf("pods=%d/arm=%s", n, arm.name), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					bytesPerPod, objPerPod := measureRetained(b, n, arm.transform)
					b.ReportMetric(bytesPerPod, "retained-B/pod")
					b.ReportMetric(objPerPod, "retained-obj/pod")
				}
			})
		}
		// Kill-bar gate in one run: trim must retain >=20% less than none
		// on the same machine/sample, else the allowlist is not paying
		// for its contract risk (recorded fixture saving: -54.85%).
		b.Run(fmt.Sprintf("pods=%d/arm=saving", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				noneB, _ := measureRetained(b, n, nil)
				trimB, _ := measureRetained(b, n, TrimPodForCache)
				saving := 100 * (noneB - trimB) / noneB
				b.ReportMetric(saving, "retained-saving-pct")
				if saving < 20 {
					b.Fatalf("retained saving %.2f%% < 20%% kill-bar (none=%.0f trim=%.0f B/pod)", saving, noneB, trimB)
				}
			}
		})
	}
}

// Trim cost per watch event: prebuilt pods, one trim each. Recorded:
// +416 B/pod, +1 alloc/pod (new containers slice). Budget test below
// gates it; this bench reports ns/op for churn framing only.
func BenchmarkTrimPodForCache(b *testing.B) {
	const batch = 1000
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		pods := make([]*corev1.Pod, batch)
		for j := range pods {
			pods[j] = retainedFixturePod()
		}
		b.StartTimer()
		for _, p := range pods {
			if _, err := TrimPodForCache(p); err != nil {
				b.Fatal(err)
			}
		}
		runtime.KeepAlive(pods)
	}
}

func TestTrimPodForCacheAllocBudget(t *testing.T) {
	const batch = 1000
	pods := make([]*corev1.Pod, batch)
	for j := range pods {
		pods[j] = retainedFixturePod()
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, p := range pods {
		if _, err := TrimPodForCache(p); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(pods)
	allocsPerPod := float64(after.Mallocs-before.Mallocs) / batch
	bytesPerPod := float64(after.TotalAlloc-before.TotalAlloc) / batch
	t.Logf("trim cost: %.2f allocs/pod %.0f B/pod", allocsPerPod, bytesPerPod)
	if allocsPerPod > 2 {
		t.Fatalf("trim allocs/pod %.2f > budget 2 (recorded 1)", allocsPerPod)
	}
	if bytesPerPod > 640 {
		t.Fatalf("trim B/pod %.0f > budget 640 (recorded 416)", bytesPerPod)
	}
}

// F3 edge paths: nil/missing-kind/wrong-version/tombstone must never
// panic; non-Pod and missing-kind pass through untouched (fail-open is
// named: an unstructured Pod without kind bypasses trim, wiring must
// guarantee kind is set — see cat07 F3).
func TestTrimPodForCacheEdgePaths(t *testing.T) {
	var nilPod *corev1.Pod
	if out, err := TrimPodForCache(nilPod); err != nil || out.(*corev1.Pod) != nil {
		t.Fatalf("typed nil: out=%v err=%v", out, err)
	}
	var nilUnstructured *unstructured.Unstructured
	if out, err := TrimPodForCache(nilUnstructured); err != nil || out.(*unstructured.Unstructured) != nil {
		t.Fatalf("unstructured nil: out=%v err=%v", out, err)
	}
	if out, err := TrimPodForCache(nil); err != nil || out != nil {
		t.Fatalf("nil interface: out=%v err=%v", out, err)
	}

	missingKind := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"managedFields": []any{"x"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "env": []any{"e"}}}},
	}}
	out, err := TrimPodForCache(missingKind)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.(*unstructured.Unstructured).Object["metadata"].(map[string]any)["managedFields"]; !ok {
		t.Fatal("missing-kind must pass through untouched (fail-open, F3)")
	}

	wrongVersion := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Pod",
		"metadata": map[string]any{"managedFields": []any{"x"}},
	}}
	out, err = TrimPodForCache(wrongVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.(*unstructured.Unstructured).Object["metadata"].(map[string]any)["managedFields"]; !ok {
		t.Fatal("kind=Pod with non-v1 apiVersion must pass through untouched")
	}

	nonPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"managedFields": []any{"x"}},
	}}
	out, err = TrimPodForCache(nonPod)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.(*unstructured.Unstructured).Object["metadata"].(map[string]any)["managedFields"]; !ok {
		t.Fatal("non-Pod must pass through untouched")
	}

	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "p", "managedFields": []any{"x"}},
		"spec":     map[string]any{"nodeName": "n", "containers": []any{map[string]any{"name": "c", "env": []any{"e"}}}},
		"status":   map[string]any{"phase": "Running", "containerStatuses": []any{"s"}},
	}}
	out, err = TrimPodForCache(pod)
	if err != nil {
		t.Fatal(err)
	}
	obj := out.(*unstructured.Unstructured).Object
	if _, ok := obj["metadata"].(map[string]any)["managedFields"]; ok {
		t.Fatal("unstructured Pod managedFields not stripped")
	}
	containers := obj["spec"].(map[string]any)["containers"].([]any)
	if _, ok := containers[0].(map[string]any)["env"]; ok {
		t.Fatal("unstructured Pod env not dropped")
	}
	// Idempotent: second trim is a no-op in effect, no panic.
	if _, err := TrimPodForCache(pod); err != nil {
		t.Fatal(err)
	}

	tombstone := cache.DeletedFinalStateUnknown{Key: "ns/p", Obj: retainedFixturePod()}
	if out, err := TrimPodForCache(tombstone); err != nil || out != any(tombstone) {
		t.Fatalf("tombstone value: out=%v err=%v", out, err)
	}
	if out, err := TrimPodForCache(&tombstone); err != nil || out != any(&tombstone) {
		t.Fatalf("tombstone ptr: out=%v err=%v", out, err)
	}
}
