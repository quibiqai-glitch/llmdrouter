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
	"k8s.io/client-go/tools/cache"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// Retained-heap proof for TrimPodForCache, using the realisticPod
// fixture from pod_trim_test.go (24 env vars, 4 managedFields entries,
// container status, last-applied annotation). Retained B/pod and
// obj/pod are the cache claims; sec/op is a harness total
// (build+transform+GC), never production latency. Quotable numbers:
//
//	go test ./pkg/epp/controller/ -run '^$' -bench BenchmarkPodTrimRetained -benchtime=1x -count=10
var podTrimSink []*corev1.Pod

// measureRetained builds n fixture pods, applies transform (nil =
// none), retains them across a GC, and returns retained bytes and
// objects per pod.
func measureRetained(b *testing.B, n int, transform cache.TransformFunc) (float64, float64) {
	b.Helper()
	podTrimSink = nil
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pods := make([]*corev1.Pod, 0, n)
	for j := range n {
		p := realisticPod()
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
	const n = 1000
	arms := []struct {
		name      string
		transform cache.TransformFunc
	}{
		{"none", nil},
		{"strip", crcache.TransformStripManagedFields()},
		{"trim", TrimPodForCache},
	}
	for _, arm := range arms {
		b.Run("arm="+arm.name, func(b *testing.B) {
			for range b.N {
				bytesPerPod, objPerPod := measureRetained(b, n, arm.transform)
				b.ReportMetric(bytesPerPod, "retained-B/pod")
				b.ReportMetric(objPerPod, "retained-obj/pod")
			}
		})
	}
	// Kill-bar gate in one run: trim must retain at least 20% less
	// than no transform on the same machine/sample, else the
	// allowlist is not paying for its contract risk.
	b.Run("arm=saving", func(b *testing.B) {
		for range b.N {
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

// Trim cost per watch event: exact-count budget, no ns/op claim.
func TestTrimPodForCacheAllocBudget(t *testing.T) {
	const batch = 1000
	pods := make([]*corev1.Pod, batch)
	for j := range pods {
		pods[j] = realisticPod()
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
		t.Fatalf("trim allocs/pod %.2f > budget 2", allocsPerPod)
	}
	if bytesPerPod > 640 {
		t.Fatalf("trim B/pod %.0f > budget 640", bytesPerPod)
	}
}
