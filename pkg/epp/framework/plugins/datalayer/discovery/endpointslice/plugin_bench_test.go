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

package endpointslice

import (
	"context"
	"fmt"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
)

// endpointsPerBenchSlice matches the Kubernetes EndpointSlice controller
// packing limit, so endpoints=1000 is ten slices.
const endpointsPerBenchSlice = 100

// benchSlice builds one slice holding count endpoints starting at global
// index start. When flipFirst is set, the first endpoint is not ready.
func benchSlice(name string, start, count int, flipFirst bool) *discoveryv1.EndpointSlice {
	eps := make([]discoveryv1.Endpoint, count)
	for i := range eps {
		idx := start + i
		ready := !(flipFirst && i == 0)
		eps[i] = discoveryv1.Endpoint{
			Addresses:  []string{fmt.Sprintf("10.%d.%d.%d", idx>>16&0xff, idx>>8&0xff, idx&0xff)},
			Hostname:   ptr.To(fmt.Sprintf("ep-%d", idx)),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(ready), Serving: ptr.To(ready)},
		}
	}
	return &discoveryv1.EndpointSlice{
		TypeMeta: metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSlice"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: testService,
				"llm-d.ai/role":              "decode",
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To[int32](9080), Protocol: ptr.To(corev1.ProtocolTCP)}},
		Endpoints:   eps,
	}
}

func toUnstructured(b *testing.B, s *discoveryv1.EndpointSlice) *unstructured.Unstructured {
	b.Helper()
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(s)
	if err != nil {
		b.Fatalf("ToUnstructured: %v", err)
	}
	return &unstructured.Unstructured{Object: obj}
}

func benchObjects(b *testing.B, endpoints int) []*unstructured.Unstructured {
	b.Helper()
	var objs []*unstructured.Unstructured
	for start := 0; start < endpoints; start += endpointsPerBenchSlice {
		count := min(endpointsPerBenchSlice, endpoints-start)
		s := benchSlice(fmt.Sprintf("%s-%d", testService, start/endpointsPerBenchSlice), start, count, false)
		objs = append(objs, toUnstructured(b, s))
	}
	return objs
}

type benchHarness struct {
	extractor *sliceExtractor
	notifier  *recordingNotifier
	cancel    context.CancelFunc
	done      chan error
}

func startBench(b *testing.B) *benchHarness {
	b.Helper()
	d, err := newEndpointSliceDiscovery("bench", testParams)
	if err != nil {
		b.Fatalf("newEndpointSliceDiscovery: %v", err)
	}
	h := &benchHarness{
		extractor: &sliceExtractor{plugin: d},
		notifier:  newRecordingNotifier(),
		done:      make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- d.Start(ctx, h.notifier) }()
	<-d.started
	return h
}

func (h *benchHarness) stop(b *testing.B) {
	b.Helper()
	h.cancel()
	if err := <-h.done; err != nil {
		b.Fatalf("Start: %v", err)
	}
}

func (h *benchHarness) extract(b *testing.B, kind fwkdl.EventType, obj *unstructured.Unstructured) {
	b.Helper()
	if err := h.extractor.Extract(context.Background(), fwkdl.NotificationEvent{Type: kind, Object: obj}); err != nil {
		b.Fatalf("Extract: %v", err)
	}
}

func (h *benchHarness) syncAll(b *testing.B, objs []*unstructured.Unstructured) {
	b.Helper()
	for _, obj := range objs {
		h.extract(b, fwkdl.EventAddOrUpdate, obj)
	}
}

// BenchmarkSliceChurn measures one EndpointSlice notification against a
// datastore already holding endpoints endpoints: Extract converts the
// slice, hands it to Start, and Start reconciles the full endpoint set.
// unchanged_refresh is the resync/heartbeat path: no endpoint changes, so
// it must produce zero upserts, and its cost is the price of recomputing
// the desired set to discover that.
func BenchmarkSliceChurn(b *testing.B) {
	cases := []string{"unchanged_refresh", "one_endpoint_flip", "slice_add_remove", "initial_sync"}
	for _, tc := range cases {
		for _, endpoints := range []int{100, 1000, 5000} {
			b.Run(fmt.Sprintf("%s/endpoints=%d", tc, endpoints), func(b *testing.B) {
				if endpoints == 5000 && os.Getenv("BENCH_CHURN_LARGE") == "" {
					b.Skip("set BENCH_CHURN_LARGE=1 to run endpoints=5000")
				}
				objs := benchObjects(b, endpoints)

				if tc == "initial_sync" {
					b.ReportAllocs()
					for b.Loop() {
						h := startBench(b)
						h.syncAll(b, objs)
						if got := h.notifier.len(); got != endpoints {
							b.Fatalf("endpoints after initial sync = %d, want %d", got, endpoints)
						}
						h.stop(b)
					}
					return
				}

				h := startBench(b)
				h.syncAll(b, objs)
				if got := h.notifier.len(); got != endpoints {
					b.Fatalf("endpoints after sync = %d, want %d", got, endpoints)
				}

				// Variants for the mutating cases, prebuilt so conversion
				// of the fixture stays out of the timed loop.
				flipped := toUnstructured(b, benchSlice(testService+"-0", 0, min(endpointsPerBenchSlice, endpoints), true))
				extra := toUnstructured(b, benchSlice(testService+"-extra", endpoints, endpointsPerBenchSlice, false))

				upsertsBefore := h.notifier.upsertCount()
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					switch tc {
					case "unchanged_refresh":
						h.extract(b, fwkdl.EventAddOrUpdate, objs[i%len(objs)])
					case "one_endpoint_flip":
						if i%2 == 0 {
							h.extract(b, fwkdl.EventAddOrUpdate, flipped)
						} else {
							h.extract(b, fwkdl.EventAddOrUpdate, objs[0])
						}
					case "slice_add_remove":
						if i%2 == 0 {
							h.extract(b, fwkdl.EventAddOrUpdate, extra)
						} else {
							h.extract(b, fwkdl.EventDelete, extra)
						}
					}
					i++
				}
				b.StopTimer()
				if tc == "unchanged_refresh" {
					if got := h.notifier.upsertCount() - upsertsBefore; got != 0 {
						b.Fatalf("unchanged refresh caused %d upserts, want 0", got)
					}
					if got := h.notifier.len(); got != endpoints {
						b.Fatalf("endpoints after unchanged refresh = %d, want %d", got, endpoints)
					}
				}
				h.stop(b)
			})
		}
	}
}
