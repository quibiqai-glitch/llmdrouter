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

package kvblock_test

import (
	"context"
	"testing"

	"github.com/llm-d/llm-d-router/pkg/kvcache/kvblock"
	"github.com/llm-d/llm-d-router/pkg/kvcache/kvblock/workload"
)

// BenchmarkInMemoryIndexClearSeenPod measures clearing a pod the index has
// held, as a subscriber does when a pod disconnects or restarts. In the
// sparse row the pod holds one of 262144 keys, so the scan over the rest
// dominates; in the dense row it holds every one of 16384 keys and the
// removal work dominates. The none row is the scan-only control: the pod
// is interned but holds nothing, as on a repeated clear or a snapshot
// reset after the pod already left, so every key is scanned and none is
// removed. The pod is re-added between iterations with the timer stopped.
func BenchmarkInMemoryIndexClearSeenPod(b *testing.B) {
	target := []kvblock.PodEntry{{PodIdentifier: "10.1.0.1:8000", DeviceTier: "gpu"}}
	for _, tc := range []struct {
		name string
		keys int
		held int
	}{
		{name: "sparse", keys: 1 << 18, held: 1},
		{name: "dense", keys: 1 << 14, held: 1 << 14},
		{name: "none", keys: 1 << 18, held: 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			idx, keys := populateIndex(b, tc.keys, 8)
			ctx := context.Background()
			held := keys[:max(tc.held, 1)]
			if err := idx.Add(ctx, nil, held, target); err != nil {
				b.Fatal(err)
			}
			if tc.held == 0 {
				// Intern the pod, then clear it once so the timed
				// iterations scan an index the pod holds none of.
				if err := idx.Clear(ctx, target[0].PodIdentifier); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := idx.Clear(ctx, target[0].PodIdentifier); err != nil {
					b.Fatal(err)
				}
				if tc.held == 0 {
					continue
				}
				b.StopTimer()
				if err := idx.Add(ctx, nil, held, target); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkInMemoryIndexClearNeverHeldPod is the flat control for
// BenchmarkInMemoryIndexClearSeenPod: same index shape as its sparse row,
// but the pod was never held, so Clear returns before scanning. It must
// not move between revisions; if it does, the seen-pod rows are not
// comparable either.
func BenchmarkInMemoryIndexClearNeverHeldPod(b *testing.B) {
	idx, _ := populateIndex(b, 1<<18, 8)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := idx.Clear(ctx, "10.1.0.1:8000"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkInMemoryIndexAddRefreshFullCache measures the publish cost the
// pod mask adds to Add: 64 keys each held by a full 128-entry pod cache,
// and every iteration refreshes the oldest holder, so each key's entries
// are copied and republished at full width. Holders are refreshed in
// order, so the refreshed holder is always the oldest.
func BenchmarkInMemoryIndexAddRefreshFullCache(b *testing.B) {
	const holders = 128
	keys := make([]kvblock.BlockHash, 64)
	for i := range keys {
		keys[i] = kvblock.BlockHash(uint64(i) + 1)
	}
	pods := make([][]kvblock.PodEntry, holders)
	for i := range pods {
		pods[i] = []kvblock.PodEntry{{PodIdentifier: workload.PodName(i), DeviceTier: "gpu"}}
	}
	idx, err := kvblock.NewInMemoryIndex(&kvblock.InMemoryIndexConfig{Size: len(keys), PodCacheSize: holders})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, entries := range pods {
		if err := idx.Add(ctx, nil, keys, entries); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := idx.Add(ctx, nil, keys, pods[i%holders]); err != nil {
			b.Fatal(err)
		}
	}
}
