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

package kvblock

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/kvcache/metrics"
)

func newStatsTestIndex(t *testing.T, size, podCacheSize int) *InMemoryIndex {
	t.Helper()
	idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: size, PodCacheSize: podCacheSize})
	require.NoError(t, err)
	return idx
}

// evictions reads a cause counter. The counters are process-global, so the
// tests assert deltas around the calls under test, never absolute values.
func evictions(cause string) float64 {
	return testutil.ToFloat64(metrics.IndexEvictions.WithLabelValues(cause))
}

// clearDurationCount reads IndexClearDuration's sample count.
func clearDurationCount(t *testing.T) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, metrics.IndexClearDuration.(prometheus.Metric).Write(&m))
	return m.GetHistogram().GetSampleCount()
}

// TestInMemoryStatsLifecycle asserts the Stats snapshot and the residency,
// eviction, truncation, and clear metrics across Add, Evict, Clear, per-key
// truncation, and main-store capacity eviction.
func TestInMemoryStatsLifecycle(t *testing.T) {
	ctx := t.Context()
	podA := PodEntry{PodIdentifier: "10.0.0.1:8000", DeviceTier: "gpu"}
	podB := PodEntry{PodIdentifier: "10.0.0.2:8000", DeviceTier: "gpu"}
	podC := PodEntry{PodIdentifier: "10.0.0.3:8000", DeviceTier: "gpu"}

	t.Run("Add and Evict track keys, entries, and mappings", func(t *testing.T) {
		idx := newStatsTestIndex(t, 100, 10)
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1, 2}, []PodEntry{podA, podB}))

		stats := idx.Stats()
		require.Equal(t, 2, stats.ResidentKeys)
		require.Equal(t, 4, int(idx.entries.Load()))
		require.Equal(t, int64(4), idx.entrySlots.Load())
		require.Equal(t, 1, stats.EngineMappings)
		require.Equal(t, int64(0), stats.TruncatedEntries)

		emptyBefore := evictions("empty")
		require.NoError(t, idx.Evict(ctx, RequestKey, []BlockHash{1}, []PodEntry{podA, podB}))
		stats = idx.Stats()
		require.Equal(t, 1, stats.ResidentKeys)
		require.Equal(t, 2, int(idx.entries.Load()))
		require.Equal(t, int64(2), idx.entrySlots.Load())
		// Emptying key 1 removed the key; the engine mapping stays behind
		// and self-heals.
		require.Equal(t, 1, stats.EngineMappings)
		require.Equal(t, emptyBefore+1, evictions("empty"))
	})

	t.Run("per-key cap truncation counts dropped pods", func(t *testing.T) {
		idx := newStatsTestIndex(t, 100, 2)
		truncatedBefore := testutil.ToFloat64(metrics.IndexTruncatedEntries)
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podA, podB}))
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podC}))

		stats := idx.Stats()
		require.Equal(t, 1, stats.ResidentKeys)
		require.Equal(t, 2, int(idx.entries.Load()))
		// The slice that replaces the truncated one has capacity 2 as well.
		require.Equal(t, int64(2), idx.entrySlots.Load())
		require.Equal(t, int64(1), stats.TruncatedEntries)
		require.Equal(t, truncatedBefore+1, testutil.ToFloat64(metrics.IndexTruncatedEntries))
	})

	t.Run("Clear removes matching entries and observes duration", func(t *testing.T) {
		idx := newStatsTestIndex(t, 100, 10)
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podA, podB}))

		clearDur := clearDurationCount(t)
		clearBefore := evictions("clear")
		emptyBefore := evictions("empty")
		require.NoError(t, idx.Clear(ctx, podA.PodIdentifier))

		stats := idx.Stats()
		require.Equal(t, 1, stats.ResidentKeys)
		require.Equal(t, 1, int(idx.entries.Load()))
		require.Equal(t, int64(1), idx.entrySlots.Load())
		require.Equal(t, clearDur+1, clearDurationCount(t))
		// podB remains, so the key survives and nothing is counted yet.
		require.Equal(t, clearBefore, evictions("clear"))

		// Clearing the last pod empties the key. The engine mapping is
		// intentionally left behind: it is LRU-bounded and self-heals.
		require.NoError(t, idx.Clear(ctx, podB.PodIdentifier))
		stats = idx.Stats()
		require.Equal(t, 0, stats.ResidentKeys)
		require.Equal(t, 0, int(idx.entries.Load()))
		require.Equal(t, int64(0), idx.entrySlots.Load())
		require.Equal(t, 1, stats.EngineMappings)
		require.Equal(t, clearBefore+1, evictions("clear"))
		require.Equal(t, emptyBefore, evictions("empty"))
	})

	t.Run("clear_of_one_tier_keeps_the_others_accounted", func(t *testing.T) {
		idx := newStatsTestIndex(t, 100, 10)
		podACPU := PodEntry{PodIdentifier: podA.PodIdentifier, DeviceTier: "cpu"}
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podA, podACPU}))
		require.NoError(t, idx.Add(ctx, []BlockHash{11}, []BlockHash{2}, []PodEntry{podA}))

		clearBefore := evictions("clear")
		require.NoError(t, idx.Clear(ctx, podA.PodIdentifier, "gpu"))

		// Key 2 was held on the cleared tier alone, so it leaves the index.
		stats := idx.Stats()
		require.Equal(t, 1, stats.ResidentKeys)
		require.Equal(t, 1, int(idx.entries.Load()))
		require.Equal(t, clearBefore+1, evictions("clear"))
		require.Equal(t, float64(1), testutil.ToFloat64(metrics.IndexResidentKeys))
		require.Equal(t, float64(stats.ResidentBytes), testutil.ToFloat64(metrics.IndexResidentBytes))

		require.NoError(t, idx.Clear(ctx, podA.PodIdentifier, "cpu"))
		require.Equal(t, 0, idx.Stats().ResidentKeys)
		require.Equal(t, 0, int(idx.entries.Load()))
		require.Equal(t, int64(0), idx.entrySlots.Load())
		require.Equal(t, clearBefore+2, evictions("clear"))
	})

	t.Run("main-store capacity eviction counts and decrements", func(t *testing.T) {
		idx := newStatsTestIndex(t, 2, 10)
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podA}))
		require.NoError(t, idx.Add(ctx, []BlockHash{11}, []BlockHash{2}, []PodEntry{podB}))

		capacityBefore := evictions("capacity")
		require.NoError(t, idx.Add(ctx, []BlockHash{12}, []BlockHash{3}, []PodEntry{podC}))

		stats := idx.Stats()
		require.Equal(t, 2, stats.ResidentKeys)
		require.Equal(t, 2, int(idx.entries.Load()))
		require.Equal(t, int64(2), idx.entrySlots.Load())
		require.Equal(t, capacityBefore+1, evictions("capacity"))
	})

	t.Run("gauges track residency", func(t *testing.T) {
		idx := newStatsTestIndex(t, 100, 10)
		require.NoError(t, idx.Add(ctx, []BlockHash{10}, []BlockHash{1}, []PodEntry{podA, podB}))

		stats := idx.Stats()
		require.Equal(t, float64(1), testutil.ToFloat64(metrics.IndexResidentKeys))
		require.Equal(t, float64(stats.ResidentBytes), testutil.ToFloat64(metrics.IndexResidentBytes))
	})
}

// TestInMemoryStatsNoDrift runs concurrent Adds, Evicts, and Clears over an
// index whose store holds half the key set, so capacity evictions race the
// deliberate removal paths, then empties it: the entry and entry-slot
// counters must return to zero, so no removal path subtracts what the
// eviction callback already drained.
func TestInMemoryStatsNoDrift(t *testing.T) {
	ctx := t.Context()
	const (
		numKeys  = 16
		numPods  = 4
		workers  = 8
		overview = 200
	)
	pods := make([]PodEntry, numPods)
	for i := range pods {
		pods[i] = PodEntry{PodIdentifier: fmt.Sprintf("10.0.0.%d:8000", i+1), DeviceTier: "gpu"}
	}
	allPods := make([]PodEntry, 0, numPods*2)
	for _, p := range pods {
		allPods = append(allPods, p, p) // duplicates exercise the refresh path
	}
	keys := make([]BlockHash, numKeys)
	for i := range keys {
		keys[i] = BlockHash(i + 1)
	}

	idx := newStatsTestIndex(t, numKeys/2, numPods)
	capacityBefore := evictions("capacity")
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w + 1)))
			for i := 0; i < overview; i++ {
				key := keys[rng.Intn(numKeys)]
				pod := pods[rng.Intn(numPods)]
				switch i % 4 {
				case 0, 1:
					engineKey := BlockHash(100 + rng.Intn(4))
					_ = idx.Add(ctx, []BlockHash{engineKey}, []BlockHash{key}, []PodEntry{pod})
				case 2:
					_ = idx.Evict(ctx, RequestKey, []BlockHash{key}, allPods)
				case 3:
					_ = idx.Clear(ctx, pod.PodIdentifier)
				}
			}
		}(w)
	}
	wg.Wait()
	// The store ran over capacity, so the eviction callback fired during the
	// run; without that the drain path it exercises stays unreached.
	require.Greater(t, evictions("capacity"), capacityBefore)

	// Empty every key; whatever remains must account to zero.
	for _, key := range keys {
		require.NoError(t, idx.Evict(ctx, RequestKey, []BlockHash{key}, allPods))
	}
	require.Equal(t, 0, int(idx.entries.Load()))
	require.Equal(t, int64(0), idx.entrySlots.Load())
}

// MaxBytes evicts oldest non-batch keys after Add until the resident
// estimate fits; the admitted batch itself is never dropped for its own
// budget, and a non-positive budget keeps count-only behaviour.
func TestInMemoryMaxBytesEvictsOldest(t *testing.T) {
	perKey := int64(inMemoryBytesPerKey) + inMemoryBytesPerSlot // one slot, no engine mappings
	pod := []PodEntry{{PodIdentifier: "pod1", DeviceTier: "gpu"}}
	idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: 2 * perKey})
	require.NoError(t, err)
	for k := BlockHash(1); k <= 3; k++ {
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{k}, pod))
	}
	require.Equal(t, []BlockHash{2, 3}, idx.data.Keys())
	require.LessOrEqual(t, idx.Stats().ResidentBytes, 2*perKey)
	// An over-budget batch is admitted whole (inserted tail-first, so
	// keys read 6,5,4); the next Add pays the debt from its tail.
	require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{4, 5, 6}, pod))
	require.Equal(t, []BlockHash{6, 5, 4}, idx.data.Keys())
	require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{7}, pod))
	require.Equal(t, []BlockHash{4, 7}, idx.data.Keys())

	off, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1})
	require.NoError(t, err)
	for k := BlockHash(1); k <= 3; k++ {
		require.NoError(t, off.Add(t.Context(), nil, []BlockHash{k}, pod))
	}
	require.Equal(t, []BlockHash{1, 2, 3}, off.data.Keys())
}

// Concurrent Adds under a byte budget stay race-free and the last Add
// leaves the estimate within budget with its own key resident.
func TestInMemoryMaxBytesConcurrentAdds(t *testing.T) {
	perKey := int64(inMemoryBytesPerKey) + inMemoryBytesPerSlot
	pod := []PodEntry{{PodIdentifier: "pod1", DeviceTier: "gpu"}}
	idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 1000, PodCacheSize: 1, MaxBytes: 4 * perKey})
	require.NoError(t, err)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				k := BlockHash(g*50 + i + 1)
				_ = idx.Add(t.Context(), nil, []BlockHash{k}, pod)
				_, _ = idx.Lookup(t.Context(), []BlockHash{k}, nil)
			}
		}()
	}
	wg.Wait()
	require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{9999}, pod))
	require.LessOrEqual(t, idx.Stats().ResidentBytes, 4*perKey)
	require.Contains(t, idx.data.Keys(), BlockHash(9999))
}

// TestInMemoryMaxBytesKeepRunMutants pins the keep run the budget loop
// must not evict. Each subtest kills a named mutant of the keep argument
// Add passes to evictToBudget; TestInMemoryMaxBytesEvictsOldest alone
// kills only the first.
func TestInMemoryMaxBytesKeepRunMutants(t *testing.T) {
	perKey := int64(inMemoryBytesPerKey) + inMemoryBytesPerSlot // one slot, no engine mappings
	pod := []PodEntry{{PodIdentifier: "pod1", DeviceTier: "gpu"}}

	// Mutant keep -> 0 at the Add call site: tail.seq >= 0 always, so
	// evictBudgetLocked reports keepExhausted and nothing is evicted.
	t.Run("non-keep key evicted", func(t *testing.T) {
		idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: perKey})
		require.NoError(t, err)
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{1}, pod))
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{2}, pod))
		require.Equal(t, []BlockHash{2}, idx.data.Keys())
		require.LessOrEqual(t, idx.Stats().ResidentBytes, perKey)
	})

	// Mutant keep ignored (keep -> max uint64, or the seq < keep guard
	// dropped in evictBudgetLocked): an over-budget batch would be cut
	// to fit instead of admitted whole.
	t.Run("over-budget batch admitted whole", func(t *testing.T) {
		idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: 2 * perKey})
		require.NoError(t, err)
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{1, 2, 3}, pod))
		// Inserted last-key-first, so Keys reads tail-first 3,2,1.
		require.Equal(t, []BlockHash{3, 2, 1}, idx.data.Keys())
		require.Equal(t, 3*perKey, idx.Stats().ResidentBytes)
	})

	// Mutant keep -> keep+1: the first-inserted batch node (seq == keep,
	// the batch's last request key, key 4 below) becomes evictable and
	// is dropped to fit the budget.
	t.Run("first batch node protected", func(t *testing.T) {
		idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: 2 * perKey})
		require.NoError(t, err)
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{1}, pod))
		require.NoError(t, idx.Add(t.Context(), nil, []BlockHash{2, 3, 4}, pod))
		// Only pre-existing key 1 is evictable; the batch stays whole
		// and over budget until a later Add pays the debt.
		require.Equal(t, []BlockHash{4, 3, 2}, idx.data.Keys())
		require.Equal(t, 3*perKey, idx.Stats().ResidentBytes)
	})
}

// TestInMemoryMaxBytesEngineMappingsCount pins the engine-mapping term
// of residentBytesFor. Every other MaxBytes test passes nil engine keys,
// so deleting that term (or zeroing inMemoryBytesPerEngine) survives
// them; these subtests kill it.
func TestInMemoryMaxBytesEngineMappingsCount(t *testing.T) {
	perKey := int64(inMemoryBytesPerKey) + inMemoryBytesPerSlot // one slot
	perEngine := int64(inMemoryBytesPerEngine)
	pod := []PodEntry{{PodIdentifier: "pod1", DeviceTier: "gpu"}}

	// Budget fits two keys and one mapping, not two mappings: the second
	// mapping alone pushes the estimate over, so the oldest non-keep
	// key is evicted. Mappings are counted, not dropped by the loop,
	// so both survive the eviction they caused.
	t.Run("second mapping evicts oldest key", func(t *testing.T) {
		idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: 2*perKey + perEngine})
		require.NoError(t, err)
		require.NoError(t, idx.Add(t.Context(), []BlockHash{101}, []BlockHash{1}, pod))
		require.Equal(t, []BlockHash{1}, idx.data.Keys())
		require.NoError(t, idx.Add(t.Context(), []BlockHash{102}, []BlockHash{2}, pod))
		require.Equal(t, []BlockHash{2}, idx.data.Keys())
		stats := idx.Stats()
		require.Equal(t, 2, stats.EngineMappings)
		require.Equal(t, 1, stats.ResidentKeys)
		// Also kills an engine term keyed on resident keys instead of
		// mapping count, which evicts identically but reports
		// perKey+perEngine here.
		require.Equal(t, perKey+2*perEngine, stats.ResidentBytes)
	})

	// Documented design cap: mappings alone over budget leave the
	// estimate over; the loop evicts every non-keep key and stops.
	t.Run("mappings alone over budget", func(t *testing.T) {
		idx, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 100, PodCacheSize: 1, MaxBytes: perEngine})
		require.NoError(t, err)
		require.NoError(t, idx.Add(t.Context(), []BlockHash{101}, []BlockHash{1}, pod))
		require.Equal(t, []BlockHash{1}, idx.data.Keys())
		require.NoError(t, idx.Add(t.Context(), []BlockHash{102}, []BlockHash{2}, pod))
		require.Equal(t, []BlockHash{2}, idx.data.Keys())
		stats := idx.Stats()
		require.Equal(t, 2, stats.EngineMappings)
		require.Equal(t, perKey+2*perEngine, stats.ResidentBytes)
		require.Greater(t, stats.ResidentBytes, perEngine)
	})
}
