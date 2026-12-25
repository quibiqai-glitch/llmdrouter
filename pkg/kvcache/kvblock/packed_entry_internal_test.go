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
	"context"
	"testing"
	"time"
	"unsafe"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// The resident record stays 12 bytes and pointer-free; EntryRef, the
// reconstructed read form, is larger on 64-bit platforms.
func TestPackedEntrySize(t *testing.T) {
	assert.Equal(t, uintptr(12), unsafe.Sizeof(packedEntry{}))
	assert.Equal(t, uintptr(4), unsafe.Alignof(packedEntry{}))
	assert.Greater(t, unsafe.Sizeof(EntryRef{}), unsafe.Sizeof(packedEntry{}))
}

// Entries round-trip through packed storage: Lookup and WalkKeys return the
// exact PodEntry values Added, including flags and group index, and Evict
// and Clear remove exactly the entries they name.
func TestPackedEntryRoundTrip(t *testing.T) {
	ctx := log.IntoContext(context.Background(), logr.Discard())
	index, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 1 << 10, PodCacheSize: 8})
	require.NoError(t, err)

	entries := []PodEntry{
		{PodIdentifier: "10.0.0.1:8000", DeviceTier: "gpu", Speculative: true, HasGroup: true, GroupIdx: 3},
		{PodIdentifier: "10.0.0.2:8000", DeviceTier: "cpu"},
		{PodIdentifier: "10.0.0.1:8000", DeviceTier: "gpu", HasGroup: true, GroupIdx: -0x80000000},
	}
	require.NoError(t, index.Add(ctx, nil, []BlockHash{7}, entries))

	got, err := index.Lookup(ctx, []BlockHash{7}, sets.New[string]())
	require.NoError(t, err)
	assert.ElementsMatch(t, entries, got[7])

	filtered, err := index.Lookup(ctx, []BlockHash{7}, sets.New("10.0.0.2:8000"))
	require.NoError(t, err)
	assert.Equal(t, []PodEntry{entries[1]}, filtered[7])

	var walked []EntryRef
	require.NoError(t, index.WalkKeys(ctx, []BlockHash{7}, func(_ int, found bool, refs []EntryRef) bool {
		assert.True(t, found)
		walked = append(walked, refs...)
		return true
	}))
	require.Len(t, walked, len(entries))
	for _, ref := range walked {
		assert.Equal(t, index.pods.ids[ref.PodIdentifier], ref.PodOrdinal)
		assert.Equal(t, index.tiers.ids[ref.DeviceTier], ref.TierOrdinal)
	}

	// Evicting a pod the index never held interns nothing and removes nothing.
	podsBefore := len(index.pods.ids)
	require.NoError(t, index.Evict(ctx, RequestKey, []BlockHash{7},
		[]PodEntry{{PodIdentifier: "10.9.9.9:8000", DeviceTier: "gpu"}}))
	assert.Equal(t, podsBefore, len(index.pods.ids))

	require.NoError(t, index.Evict(ctx, RequestKey, []BlockHash{7}, []PodEntry{entries[0]}))
	got, err = index.Lookup(ctx, []BlockHash{7}, sets.New[string]())
	require.NoError(t, err)
	assert.ElementsMatch(t, entries[1:], got[7])

	require.NoError(t, index.Clear(ctx, "10.0.0.1:8000"))
	got, err = index.Lookup(ctx, []BlockHash{7}, sets.New[string]())
	require.NoError(t, err)
	assert.Equal(t, []PodEntry{entries[1]}, got[7])
}

// An Add carrying a group index wider than the packed record rejects the
// whole batch before interning, consuming no ordinal.
func TestAddRejectsGroupIndexOutOfRange(t *testing.T) {
	ctx := log.IntoContext(context.Background(), logr.Discard())
	index, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 1 << 10, PodCacheSize: 8})
	require.NoError(t, err)

	err = index.Add(ctx, nil, []BlockHash{9}, []PodEntry{
		{PodIdentifier: "pod-a", DeviceTier: "gpu", HasGroup: true, GroupIdx: 0x80000000},
	})
	require.Error(t, err)
	assert.Empty(t, index.pods.ids)
	assert.Empty(t, index.tiers.ids)
	_, found := index.data.Peek(9)
	assert.False(t, found)
}

// A reader that reaches a key while a concurrent Add of a never-seen pod is
// storing its entry must still resolve that pod's name: the name snapshot
// has to be taken under the key's lock, after the entry it covers is
// visible, not before blocking on the lock. The interleaving is forced by
// holding the key's lock while the reader blocks on it, then publishing and
// storing the new pod's entry exactly as Add does (intern, then append
// under the lock) before releasing it.
func TestPackedEntryReaderSeesConcurrentlyInternedPod(t *testing.T) {
	ctx := log.IntoContext(context.Background(), logr.Discard())
	index, err := NewInMemoryIndex(&InMemoryIndexConfig{Size: 1 << 10, PodCacheSize: 8})
	require.NoError(t, err)
	require.NoError(t, index.Add(ctx, nil, []BlockHash{7}, []PodEntry{
		{PodIdentifier: "pod-a", DeviceTier: "gpu"},
	}))
	pc, found := index.data.Peek(7)
	require.True(t, found)

	// Lookup path.
	pc.mu.Lock()
	lookupDone := make(chan []PodEntry, 1)
	go func() {
		got, err := index.Lookup(ctx, []BlockHash{7}, sets.New[string]())
		assert.NoError(t, err)
		lookupDone <- got[7]
	}()
	// Let the reader reach the key and block on its lock.
	time.Sleep(50 * time.Millisecond)
	recs, err := index.internRecords([]PodEntry{{PodIdentifier: "pod-b", DeviceTier: "gpu"}})
	require.NoError(t, err)
	pc.entries = append(pc.entries, recs...)
	pc.mu.Unlock()

	got := <-lookupDone
	assert.ElementsMatch(t, []PodEntry{
		{PodIdentifier: "pod-a", DeviceTier: "gpu"},
		{PodIdentifier: "pod-b", DeviceTier: "gpu"},
	}, got)

	// WalkKeys path, same interleaving with another new pod.
	pc.mu.Lock()
	walkDone := make(chan []EntryRef, 1)
	go func() {
		var walked []EntryRef
		err := index.WalkKeys(ctx, []BlockHash{7}, func(_ int, found bool, refs []EntryRef) bool {
			assert.True(t, found)
			walked = append(walked, refs...)
			return true
		})
		assert.NoError(t, err)
		walkDone <- walked
	}()
	time.Sleep(50 * time.Millisecond)
	recs, err = index.internRecords([]PodEntry{{PodIdentifier: "pod-c", DeviceTier: "cpu"}})
	require.NoError(t, err)
	pc.entries = append(pc.entries, recs...)
	pc.mu.Unlock()

	walked := <-walkDone
	names := make([]string, 0, len(walked))
	for _, ref := range walked {
		names = append(names, ref.PodIdentifier+"/"+ref.DeviceTier)
	}
	assert.ElementsMatch(t, []string{"pod-a/gpu", "pod-b/gpu", "pod-c/cpu"}, names)
}
