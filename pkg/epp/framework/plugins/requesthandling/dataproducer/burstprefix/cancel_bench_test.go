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

package burstprefix

import (
	"slices"
	"sync"
	"testing"

	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/dataproducer/prefixhash"
)

// BenchmarkCancelDeleteFunc replicates the per-cancellation DeleteFunc
// path under the batch mutex, as the baseline for BenchmarkCancelMarkAndPrune.
func BenchmarkCancelDeleteFunc(b *testing.B) {
	replicas := []fwksched.Endpoint{testEndpoint("pod1"), testEndpoint("pod2")}
	for _, tc := range []struct {
		name string
		n, k int
	}{
		{name: "n50_k25", n: 50, k: 25},
		{name: "n1000_k500", n: 1000, k: 500},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				entries := group(tc.n, []prefixhash.BlockHash{1, 2, 3}, replicas)
				targets := make([]*entry, tc.k)
				for i := range targets {
					targets[i] = entries[2*i]
				}
				var mu sync.Mutex
				b.StartTimer()
				for _, e := range targets {
					mu.Lock()
					entries = slices.DeleteFunc(entries, func(candidate *entry) bool { return candidate == e })
					mu.Unlock()
				}
				_ = entries
			}
		})
	}
}
