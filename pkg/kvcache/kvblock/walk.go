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
	"sync"
	"sync/atomic"
)

// EntryRef is one indexed entry with the ordinals the index assigned to its
// pod identifier and device tier. Two entries share a PodOrdinal exactly
// when they share a PodIdentifier, and a TierOrdinal exactly when they share
// a DeviceTier. An ordinal is assigned on the first Add of its name and
// belongs to that name for the index lifetime: Evict and Clear never reclaim
// or reassign one, and an Add whose new names would exceed the index's caps
// fails before writing anything. Live entries hold a sparse subset of the
// assigned range, so consumers key request-local tables by ordinals and
// never size state by them.
type EntryRef struct {
	PodEntry
	PodOrdinal  uint32
	TierOrdinal uint32
}

// KeyWalker is an optional Index capability: visit requestKeys in input
// order without materializing a result map per key.
//
// The walk contract:
//
//   - visit runs once per position of requestKeys, in order, until it
//     returns false, the keys run out, or ctx is cancelled. A key listed
//     twice is visited at both positions, each visit reading the index anew.
//   - found reports whether the index held a generation of the key when the
//     position was looked up. A miss is visited with found=false and no
//     entries; the walk continues.
//   - entries is every unfiltered record in that generation, in an order the
//     consumer must not rely on. It is borrowed: read-only and valid only
//     until visit returns, after which the index may reorder or overwrite its
//     backing array. Consumers copy what they keep.
//   - visit must not call back into the index; the generation's lock is held
//     for the duration of the call. If visit panics, the lock is released
//     and the panic propagates to the caller.
//   - A visit sees an internally consistent generation, exclusive of writers
//     and other visits using that generation. Capacity eviction may detach it
//     and a later Add may install a new generation of the same key while
//     visit runs. There is no snapshot across positions: a concurrent Add,
//     Evict, or Clear may be visible at some positions and not at others.
//   - Cancellation is polled at the first position, every 256th position
//     after it, and once more when the walk ends, so a cancelled ctx always
//     yields ctx.Err(); visits may run between the cancellation and the
//     next poll.
//   - Each key found is marked visited as the walk reaches it, before
//     its visit, so a walk that stops early or is cancelled marks only the
//     keys it reached.
//     The mark lands on the generation found, so it is lost if that
//     generation is evicted meanwhile.
//     Eviction passes over a visited key once and clears its mark, so a
//     prefix that is read between evictions stays resident under capacity
//     pressure.
//     Recency is approximate: the mark does not record when or in which
//     position order the keys were read.
//     Lookup marks keys the same way.
type KeyWalker interface {
	WalkKeys(ctx context.Context, requestKeys []BlockHash,
		visit func(pos int, found bool, entries []EntryRef) bool) error
}

// Walk batches start small and double, so a walk that stops early peeks at
// most walkBatchMin keys or about twice the keys it visits, whichever is more.
const (
	walkBatchMin = 8
	walkBatchMax = 256
)

// WalkKeys implements KeyWalker. Keys are peeked in batches under one
// acquisition of the LRU's shared lock, and each key's entries are visited
// under that key's own lock after the shared lock is released, since evicting
// a key holds the store's lock across the key's own: the eviction callback
// drains the key's cache under the key's lock.
// Each key found is marked on the node the batch returned, without taking
// the shared lock again.
func (m *InMemoryIndex) WalkKeys(ctx context.Context, requestKeys []BlockHash,
	visit func(pos int, found bool, entries []EntryRef) bool,
) error {
	var buf [walkBatchMax]peeked
	var scratch []EntryRef
	batch := walkBatchMin
	for start := 0; start < len(requestKeys); {
		end := min(start+batch, len(requestKeys))
		for i, p := range m.data.PeekInto(requestKeys[start:end], buf[:]) {
			pos := start + i
			if pos&cancellationCheckMask == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			if p.pc == nil {
				if !visit(pos, false, nil) {
					return ctx.Err()
				}
				continue
			}
			p.node.markVisited()
			if !p.pc.visitEntries(pos, visit, m.pods, m.tiers, &scratch) {
				return ctx.Err()
			}
		}
		start = end
		batch = min(2*batch, walkBatchMax)
	}
	return ctx.Err()
}

// packedEntry is the resident form of an EntryRef: pod and tier as interned
// ordinals, the speculative/has-group flags, and the group index narrowed to
// int32. It is 12 bytes and pointer-free, against EntryRef's 56 bytes with
// two string headers, so resident per-key slices carry no string headers
// duplicating the ordinals and the GC does not scan them. EntryRef values
// are reconstructed from the interners' name tables on read.
type packedEntry struct {
	podOrd   uint32
	tierOrd  uint16
	flags    uint16
	groupIdx int32
}

const (
	packedFlagSpeculative uint16 = 1 << iota
	packedFlagHasGroup
)

func (p packedEntry) speculative() bool { return p.flags&packedFlagSpeculative != 0 }

// entryRef reconstructs the EntryRef p was packed from. podNames and
// tierNames must be snapshots taken under the owning cache's lock:
// internRecords publishes a name before Add stores any entry carrying its
// ordinal under that lock, so a snapshot loaded once the lock is held
// covers every entry visible under it. Loading before taking the lock
// races a concurrent Add of a new pod, whose entry can land before the
// lock is granted while its ordinal is beyond the earlier snapshot.
func (p packedEntry) entryRef(podNames, tierNames []string) EntryRef {
	return EntryRef{
		PodEntry: PodEntry{
			PodIdentifier: podNames[p.podOrd],
			DeviceTier:    tierNames[p.tierOrd],
			Speculative:   p.speculative(),
			HasGroup:      p.flags&packedFlagHasGroup != 0,
			GroupIdx:      GroupID(p.groupIdx),
		},
		PodOrdinal:  p.podOrd,
		TierOrdinal: uint32(p.tierOrd),
	}
}

// visitEntries materialises the cache's packed entries into scratch (reused
// across the positions of one walk, so a walk allocates at most one backing
// array, grown to the widest key it visits) and lends the result to visit
// under the cache lock, as the walk contract requires.
func (pc *PodCache) visitEntries(pos int, visit func(int, bool, []EntryRef) bool, pods, tiers *interner, scratch *[]EntryRef) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	podNames, tierNames := pods.namesSnapshot(), tiers.namesSnapshot()
	entries := (*scratch)[:0]
	for _, p := range pc.entries {
		entries = append(entries, p.entryRef(podNames, tierNames))
	}
	*scratch = entries
	return visit(pos, true, entries)
}

// interner assigns dense uint32 ordinals to strings, stable for its lifetime
// and never reused, up to a fixed number of distinct strings. Callers hold mu
// across a whole batch so a batch is assigned all or nothing.
type interner struct {
	mu    sync.Mutex
	ids   map[string]uint32
	limit int
	// names is the reverse table: names[id] is the string interned as id.
	// It only grows, under mu, and published holds the latest header for
	// lock-free readers reconstructing entries. A published header's
	// elements are never rewritten: appends write at or beyond its length
	// or into a fresh backing array.
	names     []string
	published atomic.Pointer[[]string]
}

func newInterner(limit int) *interner {
	return &interner{ids: make(map[string]uint32), limit: limit}
}

// fitsLocked reports whether the names not yet interned fit under the
// limit. Called with mu held.
func (in *interner) fitsLocked(names func(yield func(string))) bool {
	pending := 0
	seen := map[string]struct{}{}
	names(func(s string) {
		if _, ok := in.ids[s]; ok {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		pending++
	})
	return len(in.ids)+pending <= in.limit
}

// internLocked returns the ordinal for s, assigning the next free one on
// first use. Called with mu held, after fitsLocked.
func (in *interner) internLocked(s string) uint32 {
	if id, ok := in.ids[s]; ok {
		return id
	}
	id := uint32(len(in.ids)) //#nosec G115 -- fitsLocked caps len(in.ids) at the interner limit, at most 1<<20
	in.ids[s] = id
	in.names = append(in.names, s)
	names := in.names
	in.published.Store(&names)
	return id
}

// lookup returns the ordinal for s without interning it, for eviction paths
// that must not consume an ordinal for a name the index never held.
func (in *interner) lookup(s string) (uint32, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	id, ok := in.ids[s]
	return id, ok
}

// namesSnapshot returns the reverse table as of the last interned name.
func (in *interner) namesSnapshot() []string {
	if names := in.published.Load(); names != nil {
		return *names
	}
	return nil
}
