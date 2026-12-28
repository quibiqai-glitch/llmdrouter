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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullStore(t *testing.T, size int) *lruStore {
	t.Helper()
	s, err := newLRUStore(size, nil)
	require.NoError(t, err)
	for i := range size {
		s.Add(BlockHash(i+1), &PodCache{}, s.Batch())
	}
	return s
}

// markKeys sets the bit of each present key, as Lookup and WalkKeys do for
// the keys they read.
func markKeys(s *lruStore, keys []BlockHash) {
	for _, k := range keys {
		s.Get(k)
	}
}

func visited(s *lruStore, k BlockHash) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nodes[k].visited.Load()
}

// A read leaves the insertion order alone and only sets the bit, so the
// order is changed by eviction, not by readers.
func TestLRUStoreMarkKeepsOrder(t *testing.T) {
	s := fullStore(t, 3)
	markKeys(s, []BlockHash{1, 2, 3, 99})
	assert.Equal(t, []BlockHash{1, 2, 3}, s.Keys())
	for _, k := range []BlockHash{1, 2, 3} {
		assert.True(t, visited(s, k), "key %d", k)
	}
}

// Peek and PeekInto do not mark, so a walk marks only the keys it visits.
func TestLRUStorePeekDoesNotMark(t *testing.T) {
	s := fullStore(t, 3)
	s.Peek(1)
	got := s.PeekInto([]BlockHash{2, 99}, nil)
	require.Len(t, got, 2)
	assert.NotNil(t, got[0].pc)
	assert.Equal(t, peeked{}, got[1], "an absent key peeks as zero")
	for _, k := range []BlockHash{1, 2, 3} {
		assert.False(t, visited(s, k), "key %d", k)
	}
	got[0].node.markVisited()
	assert.True(t, visited(s, 2))
}

// A visited key at the hand keeps its place with its bit cleared, and the
// first unvisited key is evicted instead.
// The hand resumes where it stopped, so a kept key is not reconsidered until
// the hand reaches the head and wraps to the tail.
func TestLRUStoreEvictionSkipsAVisitedKeyOnce(t *testing.T) {
	s := fullStore(t, 3)
	markKeys(s, []BlockHash{1})
	s.Add(4, &PodCache{}, s.Batch())
	assert.Equal(t, []BlockHash{1, 3, 4}, s.Keys(), "key 1 keeps its place at the tail")
	assert.False(t, visited(s, 1), "the hand clears the bit")

	// The hand resumes at key 3, past key 1.
	s.Add(5, &PodCache{}, s.Batch())
	assert.Equal(t, []BlockHash{1, 4, 5}, s.Keys())

	// The hand passes the read keys 4 and 5 to the head and wraps to key 1,
	// unread since the hand cleared it.
	markKeys(s, []BlockHash{4, 5})
	s.Add(6, &PodCache{}, s.Batch())
	assert.Equal(t, []BlockHash{4, 5, 6}, s.Keys())
}

// A key read again after the hand cleared it survives the wrap, and a key
// read only once is evicted there.
func TestLRUStoreRereadKeySurvivesTheWrap(t *testing.T) {
	s := fullStore(t, 4)
	markKeys(s, []BlockHash{1, 2})
	s.Add(5, &PodCache{}, s.Batch()) // clears 1 and 2, evicts 3
	assert.Equal(t, []BlockHash{1, 2, 4, 5}, s.Keys())
	markKeys(s, []BlockHash{2, 4, 5})
	s.Add(6, &PodCache{}, s.Batch()) // clears 4 and 5, wraps, evicts 1
	assert.Equal(t, []BlockHash{2, 4, 5, 6}, s.Keys())
	assert.True(t, visited(s, 2), "the hand stopped at key 1, short of key 2")
}

// ContainsOrAdd, the insertion path of InMemoryIndex.Add, gives the same
// second chance and does not mark a present key.
func TestLRUStoreContainsOrAddGivesASecondChance(t *testing.T) {
	s := fullStore(t, 2)
	markKeys(s, []BlockHash{1})
	contains, evicted := s.ContainsOrAdd(3, &PodCache{}, s.Batch())
	assert.False(t, contains)
	assert.True(t, evicted)
	assert.Equal(t, []BlockHash{1, 3}, s.Keys())

	contains, evicted = s.ContainsOrAdd(3, &PodCache{}, s.Batch())
	assert.True(t, contains)
	assert.False(t, evicted)
	assert.False(t, visited(s, 3))
}

// Add on a present key replaces the value in place and marks it.
func TestLRUStoreAddExistingKeepsPlace(t *testing.T) {
	s := fullStore(t, 3)
	pc := &PodCache{}
	s.Add(1, pc, s.Batch())
	assert.Equal(t, []BlockHash{1, 2, 3}, s.Keys())
	got, _ := s.Peek(1)
	assert.Same(t, pc, got)
	assert.True(t, visited(s, 1))
}

// Remove and capacity eviction both run onEvict, and removing the node at
// the hand moves the hand to the next newer key.
func TestLRUStoreRemoveAtHand(t *testing.T) {
	var dropped []*PodCache
	s, err := newLRUStore(3, func(pc *PodCache) { dropped = append(dropped, pc) })
	require.NoError(t, err)
	pcs := map[BlockHash]*PodCache{}
	for k := BlockHash(1); k <= 3; k++ {
		pcs[k] = &PodCache{}
		s.Add(k, pcs[k], s.Batch())
	}
	markKeys(s, []BlockHash{1})
	s.Add(4, &PodCache{}, s.Batch()) // clears 1, evicts 2, the hand moves to 3
	require.Equal(t, []*PodCache{pcs[2]}, dropped)
	require.Same(t, s.nodes[3], s.hand)
	require.True(t, s.Remove(3))
	assert.Same(t, s.nodes[4], s.hand, "removing the hand's node moves the hand to the next newer key")
	assert.False(t, s.Remove(3))
	markKeys(s, []BlockHash{4})
	s.Add(5, &PodCache{}, s.Batch()) // a free slot, no eviction
	s.Add(6, &PodCache{}, s.Batch()) // clears 4, evicts 5
	assert.Equal(t, []BlockHash{1, 4, 6}, s.Keys())
	assert.Len(t, dropped, 3)
}

// Nodes inserted under one keep are not evicted while an older node
// remains, and a batch that fills the store evicts its own oldest node.
func TestLRUStoreKeepProtectsTheBatch(t *testing.T) {
	s := fullStore(t, 4)
	markKeys(s, []BlockHash{1, 2, 4})
	keep := s.Batch()
	s.Add(5, &PodCache{}, keep) // clears 1 and 2, evicts 3
	s.Add(6, &PodCache{}, keep) // clears 4, skips 5, wraps, evicts 1
	assert.Equal(t, []BlockHash{2, 4, 5, 6}, s.Keys())

	keep = s.Batch()
	for k := BlockHash(7); k <= 12; k++ {
		s.Add(k, &PodCache{}, keep)
	}
	assert.Equal(t, []BlockHash{9, 10, 11, 12}, s.Keys())
}

// When every key was read, one insertion clears at most maxSecondChances
// bits and then evicts the key at the hand regardless of its bit.
func TestLRUStoreSecondChanceIsBounded(t *testing.T) {
	size := maxSecondChances + 2
	s := fullStore(t, size)
	all := s.Keys()
	markKeys(s, all)
	s.Add(BlockHash(size+1), &PodCache{}, s.Batch())
	keys := s.Keys()
	assert.Len(t, keys, size)
	assert.NotContains(t, keys, all[maxSecondChances], "the first key past the bound is evicted")
	assert.Contains(t, keys, all[maxSecondChances+1])
	assert.Contains(t, keys, all[0])
	assert.True(t, visited(s, all[maxSecondChances+1]), "the bound stops the scan before this bit")
}

// When every key was read and the store is smaller than the bound, the hand
// clears every bit in one pass, wraps, and evicts the oldest key.
func TestLRUStoreAllVisitedEvictsAfterOnePass(t *testing.T) {
	s := fullStore(t, 5)
	markKeys(s, s.Keys())
	s.Add(6, &PodCache{}, s.Batch())
	assert.Equal(t, []BlockHash{2, 3, 4, 5, 6}, s.Keys())
	for _, k := range []BlockHash{2, 3, 4, 5} {
		assert.False(t, visited(s, k), "key %d", k)
	}
}

// A one-key store evicts its only key, visited or not.
func TestLRUStoreSizeOne(t *testing.T) {
	s := fullStore(t, 1)
	markKeys(s, []BlockHash{1})
	s.Add(2, &PodCache{}, s.Batch())
	assert.Equal(t, []BlockHash{2}, s.Keys())
	_, err := newLRUStore(0, nil)
	assert.Error(t, err)
}

// Readers mark keys while a writer inserts and evicts; run with -race.
func TestLRUStoreConcurrentReadersAndWriter(t *testing.T) {
	s := fullStore(t, 64)
	keys := s.Keys()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				markKeys(s, keys)
				for _, p := range s.PeekInto(keys, nil) {
					p.node.markVisited()
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 500 {
			s.Add(BlockHash(1000+i), &PodCache{}, s.Batch())
		}
	})
	wg.Wait()
	assert.Equal(t, 64, s.Len())
}

// evictBudgetForTest calls evictBudgetLocked under the write lock, as a
// budget loop inside Add would.
func evictBudgetForTest(s *lruStore, keep uint64, maxClear int) (int, evictState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictBudgetLocked(keep, maxClear)
}

// evictBudgetLocked must be callable with the write lock already held,
// like insert and evict: a self-locking version deadlocks here, and
// onEvict must observe that same lock held.
func TestLRUStoreEvictBudgetLockedUnderWriteLock(t *testing.T) {
	lockHeldInCallback := false
	var s *lruStore
	var err error
	s, err = newLRUStore(3, func(*PodCache) {
		if s.mu.TryLock() {
			s.mu.Unlock()
		} else {
			lockHeldInCallback = true
		}
	})
	require.NoError(t, err)
	for k := BlockHash(1); k <= 3; k++ {
		s.Add(k, &PodCache{}, s.Batch())
	}
	s.mu.Lock()
	clears, state := s.evictBudgetLocked(s.seq, 8)
	s.mu.Unlock()
	assert.Equal(t, evicted, state)
	assert.Zero(t, clears)
	assert.True(t, lockHeldInCallback, "onEvict runs with the write lock held")
	assert.Equal(t, []BlockHash{2, 3}, s.Keys())
}

// evictBudgetLocked never drops a keep-run node: an all-keep store reports
// keepExhausted, clears no bit, and runs no callback, at any budget.
// Capacity eviction dropping the keep tail is unchanged.
func TestLRUStoreEvictBudgetKeepExhausted(t *testing.T) {
	drops := 0
	s, err := newLRUStore(3, func(*PodCache) { drops++ })
	require.NoError(t, err)
	keep := s.Batch()
	for k := BlockHash(1); k <= 3; k++ {
		s.Add(k, &PodCache{}, keep)
	}
	markKeys(s, []BlockHash{1, 2, 3})
	for _, maxClear := range []int{0, 1, maxSecondChances + 1} {
		clears, state := evictBudgetForTest(s, keep, maxClear)
		assert.Equal(t, keepExhausted, state, "maxClear %d", maxClear)
		assert.Zero(t, clears, "maxClear %d", maxClear)
	}
	assert.Equal(t, []BlockHash{1, 2, 3}, s.Keys())
	assert.Zero(t, drops)
	for _, k := range []BlockHash{1, 2, 3} {
		assert.True(t, visited(s, k), "key %d bit untouched", k)
	}
	empty, err := newLRUStore(1, nil)
	require.NoError(t, err)
	_, state := evictBudgetForTest(empty, empty.Batch(), 8)
	assert.Equal(t, keepExhausted, state)
}

// The budget is checked before a node is examined: spending it on a
// visited key stops the call even when the next key is unvisited, the
// cleared bit stays cleared, and the next call resumes at that key and
// evicts it with no further clears.
func TestLRUStoreEvictBudgetClearExhaustedResumes(t *testing.T) {
	drops := 0
	s, err := newLRUStore(3, func(*PodCache) { drops++ })
	require.NoError(t, err)
	for k := BlockHash(1); k <= 3; k++ {
		s.Add(k, &PodCache{}, s.Batch())
	}
	markKeys(s, []BlockHash{1})
	clears, state := evictBudgetForTest(s, s.Batch(), 1)
	assert.Equal(t, clearExhausted, state)
	assert.Equal(t, 1, clears)
	assert.Equal(t, []BlockHash{1, 2, 3}, s.Keys(), "nothing dropped")
	assert.False(t, visited(s, 1), "cleared bit stays cleared")
	assert.Zero(t, drops)

	clears, state = evictBudgetForTest(s, s.Batch(), 1)
	assert.Equal(t, evicted, state)
	assert.Zero(t, clears, "resume examines the unvisited key first")
	assert.Equal(t, []BlockHash{1, 3}, s.Keys())
	assert.Equal(t, 1, drops, "onEvict runs once for the dropped key")

	clears, state = evictBudgetForTest(s, s.Batch(), 0)
	assert.Equal(t, clearExhausted, state)
	assert.Zero(t, clears)
	assert.Equal(t, []BlockHash{1, 3}, s.Keys())
}

// A fully visited store spends exactly maxSecondChances clears and
// drops nothing at that budget; one more clear of budget drops the
// node past the bound regardless of its bit. This is the arithmetic a
// caller's drain floor rests on: floor(8192/1025) = 7 evictions per
// 8192-clear budget in the worst case.
func TestLRUStoreEvictBudgetSecondChanceBoundary(t *testing.T) {
	size := maxSecondChances + 2
	s := fullStore(t, size)
	all := s.Keys()
	markKeys(s, all)
	clears, state := evictBudgetForTest(s, s.Batch(), maxSecondChances)
	assert.Equal(t, clearExhausted, state)
	assert.Equal(t, maxSecondChances, clears)
	assert.Len(t, s.Keys(), size, "nothing dropped at the bound")

	s = fullStore(t, size)
	markKeys(s, all)
	clears, state = evictBudgetForTest(s, s.Batch(), maxSecondChances+1)
	assert.Equal(t, evicted, state)
	assert.Equal(t, maxSecondChances, clears)
	assert.NotContains(t, s.Keys(), all[maxSecondChances])
	assert.Contains(t, s.Keys(), all[0])
	assert.True(t, visited(s, all[maxSecondChances+1]), "scan stops before this bit")
}

// The scan wraps past the keep run to the tail instead of dropping a
// keep node, and reports the clears it spent.
func TestLRUStoreEvictBudgetWrapsPastKeepRun(t *testing.T) {
	s := fullStore(t, 4)
	markKeys(s, []BlockHash{1, 2, 4})
	keep := s.Batch()
	s.Add(5, &PodCache{}, keep) // capacity path clears 1 and 2, evicts 3
	clears, state := evictBudgetForTest(s, keep, 8)
	assert.Equal(t, evicted, state)
	assert.Equal(t, 1, clears, "key 4 cleared, key 5 skipped, key 1 evicted")
	assert.Equal(t, []BlockHash{2, 4, 5}, s.Keys())
}

// BenchmarkEvictBudgetClearScan prices one worst-case clear scan: a
// fully visited store spending its whole budget without a drop.
func BenchmarkEvictBudgetClearScan(b *testing.B) {
	s, err := newLRUStore(maxSecondChances+2, nil)
	if err != nil {
		b.Fatal(err)
	}
	for i := range maxSecondChances + 2 {
		s.Add(BlockHash(i+1), &PodCache{}, s.Batch())
	}
	keys := s.Keys()
	keep := s.Batch()
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		markKeys(s, keys)
		s.mu.Lock()
		s.hand = nil
		b.StartTimer()
		_, state := s.evictBudgetLocked(keep, maxSecondChances)
		s.mu.Unlock()
		if state != clearExhausted {
			b.Fatalf("state %v, want clearExhausted", state)
		}
	}
}

// One budget loop drops at most maxBudgetDrops nodes even when every key
// is unvisited and the store stays over budget, so a single Add cannot
// hold the write lock for O(resident) drops. The next call pays the next
// slice of the debt.
func TestLRUStoreEvictToBudgetBoundsDropsPerCall(t *testing.T) {
	size := 3 * maxBudgetDrops
	s := fullStore(t, size)
	keep := s.Batch()
	over := func(keys int) bool { return keys > 0 }
	s.evictToBudget(keep, over)
	assert.Len(t, s.Keys(), size-maxBudgetDrops)
	s.evictToBudget(keep, over)
	assert.Len(t, s.Keys(), size-2*maxBudgetDrops)
}
