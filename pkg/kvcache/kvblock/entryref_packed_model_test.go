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
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// packedEntryModel is a measurement model for a possible packed form of
// EntryRef. It is test-only: production storage still holds []EntryRef in
// PodCache, and nothing here changes index behaviour. The model drops the
// two string headers (pod identifier and device tier are already interned
// to ordinals) and narrows the remaining fields, so a resident entry would
// occupy 12 bytes instead of EntryRef's 56 on 64-bit platforms. Whether
// that saving is worth a storage change depends on how many entries a
// deployment actually holds, which this file does not measure; it only
// pins the model's size, its field encoding, and the allocation cost of
// building per-key slices the way PodCache.addAll builds them (nil start,
// one append per entry).
type packedEntryModel struct {
	podOrd   uint32
	tierOrd  uint16
	flags    uint16 // speculative / hasGroup bits, see below
	groupIdx int32
}

const (
	packedFlagSpeculative uint16 = 1 << iota
	packedFlagHasGroup
)

// packEntryRefModel encodes ref into the model. It reports false when a
// field does not fit the narrowed width; a real packed store would need a
// defined policy for that case (reject, spill, or widen), which is out of
// scope for the model.
func packEntryRefModel(ref EntryRef) (packedEntryModel, bool) {
	if ref.TierOrdinal > 0xffff || ref.GroupIdx > 0x7fffffff || ref.GroupIdx < -0x80000000 {
		return packedEntryModel{}, false
	}
	packed := packedEntryModel{
		podOrd:   ref.PodOrdinal,
		tierOrd:  uint16(ref.TierOrdinal),
		groupIdx: int32(ref.GroupIdx),
	}
	if ref.Speculative {
		packed.flags |= packedFlagSpeculative
	}
	if ref.HasGroup {
		packed.flags |= packedFlagHasGroup
	}
	return packed, true
}

func (p packedEntryModel) speculative() bool { return p.flags&packedFlagSpeculative != 0 }
func (p packedEntryModel) hasGroup() bool    { return p.flags&packedFlagHasGroup != 0 }

func TestPackedEntryModelSize(t *testing.T) {
	assert.Equal(t, uintptr(12), unsafe.Sizeof(packedEntryModel{}))
	assert.Equal(t, uintptr(4), unsafe.Alignof(packedEntryModel{}))
	// The saving this model prices: EntryRef carries two string headers
	// plus 8-byte alignment; the model carries neither.
	assert.Greater(t, unsafe.Sizeof(EntryRef{}), unsafe.Sizeof(packedEntryModel{}))
	t.Logf("EntryRef=%dB packedEntryModel=%dB saving=%dB/slot",
		unsafe.Sizeof(EntryRef{}), unsafe.Sizeof(packedEntryModel{}),
		unsafe.Sizeof(EntryRef{})-unsafe.Sizeof(packedEntryModel{}))
}

func TestPackEntryRefModelRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		ref  EntryRef
		ok   bool
	}{
		{name: "zero", ref: EntryRef{}, ok: true},
		{name: "typical", ref: EntryRef{
			PodEntry:    PodEntry{PodIdentifier: "10.0.0.1:8000", DeviceTier: "gpu", Speculative: true, HasGroup: true, GroupIdx: 3},
			PodOrdinal:  42,
			TierOrdinal: 1,
		}, ok: true},
		{name: "tier_at_cap", ref: EntryRef{PodOrdinal: 0xffffffff, TierOrdinal: 0xffff}, ok: true},
		{name: "tier_over_cap", ref: EntryRef{TierOrdinal: 0x10000}, ok: false},
		{name: "group_at_bounds", ref: EntryRef{
			PodEntry: PodEntry{HasGroup: true, GroupIdx: -0x80000000},
		}, ok: true},
		{name: "group_over_bound", ref: EntryRef{
			PodEntry: PodEntry{HasGroup: true, GroupIdx: 0x80000000},
		}, ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			packed, ok := packEntryRefModel(tc.ref)
			require.Equal(t, tc.ok, ok)
			if !ok {
				return
			}
			assert.Equal(t, tc.ref.PodOrdinal, packed.podOrd)
			assert.Equal(t, uint16(tc.ref.TierOrdinal), packed.tierOrd)
			assert.Equal(t, tc.ref.Speculative, packed.speculative())
			assert.Equal(t, tc.ref.HasGroup, packed.hasGroup())
			assert.Equal(t, int32(tc.ref.GroupIdx), packed.groupIdx)
		})
	}
}

// The benchmarks build per-key entry slices exactly as PodCache.addAll
// does: nil slice, single-element appends, no pre-sizing. They compare the
// backing-array cost of the current EntryRef slice against the packed
// model for the same key/entry shape. Allocation counts are identical by
// construction (one backing array per key either way); bytes per
// operation is the quantity that differs.
const (
	packedModelKeys       = 1024
	packedModelEntriesKey = 10
)

var packedModelSink any

func BenchmarkEntryRefPerKeySlices(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		outer := make([][]EntryRef, packedModelKeys)
		for k := range outer {
			var entries []EntryRef
			for e := range packedModelEntriesKey {
				entries = append(entries, EntryRef{
					PodEntry:    PodEntry{PodIdentifier: "10.0.0.1:8000", DeviceTier: "gpu"},
					PodOrdinal:  uint32(e),
					TierOrdinal: 1,
				})
			}
			outer[k] = entries
		}
		packedModelSink = outer
	}
}

func BenchmarkPackedEntryModelPerKeySlices(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		outer := make([][]packedEntryModel, packedModelKeys)
		for k := range outer {
			var entries []packedEntryModel
			for e := range packedModelEntriesKey {
				entries = append(entries, packedEntryModel{
					podOrd: uint32(e), tierOrd: 1,
				})
			}
			outer[k] = entries
		}
		packedModelSink = outer
	}
}
