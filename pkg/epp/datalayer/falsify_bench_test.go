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

package datalayer

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
)

func falsifyPod() *unstructured.Unstructured {
	labels := map[string]any{}
	for i := range 8 {
		labels[fmt.Sprintf("label-%d", i)] = "value-value-value"
	}
	annotations := map[string]any{}
	for i := range 6 {
		annotations[fmt.Sprintf("annotation-%d", i)] = "some longer annotation value here"
	}
	containers := make([]any, 0, 3)
	statuses := make([]any, 0, 3)
	for i := range 3 {
		containers = append(containers, map[string]any{
			"name":  fmt.Sprintf("container-%d", i),
			"image": "registry.example.com/model-server:v1.2.3",
			"ports": []any{map[string]any{"containerPort": int64(8000 + i), "protocol": "TCP"}},
			"resources": map[string]any{
				"limits":   map[string]any{"cpu": "4", "memory": "16Gi", "nvidia.com/gpu": "1"},
				"requests": map[string]any{"cpu": "2", "memory": "8Gi"},
			},
			"env": []any{
				map[string]any{"name": "MODEL", "value": "some/model-name"},
				map[string]any{"name": "PORT", "value": "8000"},
			},
		})
		statuses = append(statuses, map[string]any{
			"name":         fmt.Sprintf("container-%d", i),
			"ready":        true,
			"restartCount": int64(0),
			"image":        "registry.example.com/model-server:v1.2.3",
			"imageID":      "docker-pullable://registry.example.com/model-server@sha256:abcdef",
			"containerID":  "containerd://abcdef0123456789",
			"state":        map[string]any{"running": map[string]any{"startedAt": "2026-12-29T00:00:00Z"}},
		})
	}
	conditions := make([]any, 0, 4)
	for _, t := range []string{"Initialized", "Ready", "ContainersReady", "PodScheduled"} {
		conditions = append(conditions, map[string]any{
			"type": t, "status": "True", "lastTransitionTime": "2026-12-29T00:00:00Z",
		})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": "model-server-abc123", "namespace": "inference",
			"uid": "12345678-1234-1234-1234-123456789abc", "resourceVersion": "987654321",
			"labels": labels, "annotations": annotations,
			"creationTimestamp": "2026-12-29T00:00:00Z",
		},
		"spec": map[string]any{
			"nodeName": "gpu-node-17", "serviceAccountName": "model-server",
			"containers": containers, "restartPolicy": "Always", "dnsPolicy": "ClusterFirst",
		},
		"status": map[string]any{
			"phase": "Running", "podIP": "10.0.0.17", "hostIP": "192.168.0.17",
			"conditions": conditions, "containerStatuses": statuses,
			"qosClass": "Burstable", "startTime": "2026-12-29T00:00:00Z",
		},
	}}
}

var falsifySink any

func BenchmarkFalsifyPodConvert(b *testing.B) {
	u := falsifyPod()
	b.Run("deepcopy", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			falsifySink = u.DeepCopy()
		}
	})
	b.Run("convert", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			pod := &corev1.Pod{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, pod); err != nil {
				b.Fatal(err)
			}
			falsifySink = pod
		}
	})
	b.Run("copy_plus_convert", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			c := u.DeepCopy()
			pod := &corev1.Pod{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(c.Object, pod); err != nil {
				b.Fatal(err)
			}
			falsifySink = pod
		}
	})
}

func BenchmarkFalsifyScopeAllowed(b *testing.B) {
	for _, n := range []int{1, 2, 4, 8, 16} {
		keys := make([]fwkplugin.DataKey, n)
		m := make(map[fwkplugin.DataKey]struct{}, n)
		for i := range n {
			keys[i] = fwkplugin.NewDataKey(fmt.Sprintf("key-%02d", i), "plugin-type")
			m[keys[i]] = struct{}{}
		}
		hit := keys[n-1] // worst case for slice scan
		b.Run(fmt.Sprintf("keys=%d/map", n), func(b *testing.B) {
			b.ReportAllocs()
			ok := false
			for range b.N {
				_, ok = m[hit]
			}
			falsifySink = ok
		})
		b.Run(fmt.Sprintf("keys=%d/slice", n), func(b *testing.B) {
			b.ReportAllocs()
			ok := false
			for range b.N {
				ok = false
				for _, k := range keys {
					if k == hit {
						ok = true
						break
					}
				}
			}
			falsifySink = ok
		})
		miss := fwkplugin.NewDataKey("key-99", "plugin-type")
		b.Run(fmt.Sprintf("keys=%d/slice_miss", n), func(b *testing.B) {
			b.ReportAllocs()
			ok := false
			for range b.N {
				ok = false
				for _, k := range keys {
					if k == miss {
						ok = true
						break
					}
				}
			}
			falsifySink = ok
		})
	}
}

func BenchmarkFalsifyIdleDue(b *testing.B) {
	now := time.Now()
	b.Run("aligned_noshare_idle", func(b *testing.B) {
		d := &alignedDispatcher{next: now.Add(time.Hour)}
		d.period, d.remaining = 20, 20
		d.grid = tickGrid{zero: now, base: 50 * time.Millisecond}
		d.clock = d
		b.ReportAllocs()
		fires := 0
		for range b.N {
			if d.due(now) {
				fires++
			}
		}
		falsifySink = fires
	})
	b.Run("aligned_share_idle", func(b *testing.B) {
		d := &alignedDispatcher{next: now.Add(time.Hour), peers: &scrapePeers{}}
		d.period, d.remaining = 20, 20
		d.grid = tickGrid{zero: now, base: 50 * time.Millisecond}
		d.clock = d
		d.peer.host = "10.0.0.17:8000"
		d.host = func() string { return "10.0.0.17:8000" }
		d.seen = d.grid.at(now).Index
		d.ticks = 20
		d.unshared = now.Add(time.Hour)
		d.group = &peerGroup{endpoints: 1, ticks: d.grid}
		b.ReportAllocs()
		fires := 0
		for range b.N {
			if d.due(now) {
				fires++
			}
		}
		falsifySink = fires
	})
	// One idle base tick across S=4 aligned sharing dispatchers.
	b.Run("aligned_share_idle_s4", func(b *testing.B) {
		peers := &scrapePeers{}
		group := &peerGroup{endpoints: 4, ticks: tickGrid{zero: now, base: 50 * time.Millisecond}}
		ds := make([]*alignedDispatcher, 4)
		for i := range ds {
			d := &alignedDispatcher{next: now.Add(time.Hour), peers: peers}
			d.period, d.remaining = 20, 20
			d.grid = group.ticks
			d.clock = d
			d.peer.host = "10.0.0.17:8000"
			d.host = func() string { return "10.0.0.17:8000" }
			d.seen = d.grid.at(now).Index
			d.ticks = 20
			d.unshared = now.Add(time.Hour)
			d.group = group
			ds[i] = d
		}
		b.ReportAllocs()
		fires := 0
		for range b.N {
			for _, d := range ds {
				if d.due(now) {
					fires++
				}
			}
		}
		falsifySink = fires
	})
}
